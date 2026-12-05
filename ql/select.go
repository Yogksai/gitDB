package ql

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Yogksai/gitDB/table"
)

// SELECT целиком
//
//	FROM + JOIN   вложенные циклы, на каждую строку внешней таблицы ищем строки внутренней
//	WHERE         фильтр на каждой строке, индекс выбирает planScan
//	GROUP BY      хэш мапа по значениям группы, на каждую группу свои счетчики агрегатов
//	HAVING        фильтр по группам
//	ORDER BY      сортировка в памяти
//	LIMIT/OFFSET  в самом конце, без сортировки и группировки читаем только сколько надо

// одна таблица из FROM
// у каждой таблицы свой кусок в env строки, начинается с offset
//   - при JOIN в куске сначала alias.col для всех колонок, потом голые имена которые есть только у нее
//   - у одиночной таблицы только голые имена, users.name eval сам превратит в name
type source struct {
	alias  string
	tdef   *table.TableDef
	on     QLNode
	offset int
	width  int
	joined bool
	bare   []int   // какие колонки таблицы еще и голым именем
	asOf   *QLAsOf // только чтобы explain написал какую версию читаем
	// виртуальная таблица (virtual.go), строки уже посчитаны, индексов нет
	virtual bool
	call    string // gitdb_diff('books', 2, 5), для explain
	rows    []table.Record
}

func (src *source) appendBlock(row []table.Value, rec table.Record) []table.Value {
	if src.joined {
		row = append(row, rec.Vals...)
	}
	for _, i := range src.bare {
		row = append(row, rec.Vals[i])
	}
	return row
}

// колонки таблицы по порядку, для select *
func (src *source) values(env table.Record) []table.Value {
	return env.Vals[src.offset : src.offset+len(src.tdef.Cols)]
}

type selectQuery struct {
	req     *QLSelect
	tx      *table.DBTX
	sources []*source
	envCols []string     // имена всего env, один слайс на все строки
	stats   *selectStats // только при EXPLAIN ANALYZE
}

func newSelectQuery(req *QLSelect, tx *table.DBTX) (*selectQuery, error) {
	query := &selectQuery{req: req, tx: tx}
	for _, from := range req.From {
		var tdef *table.TableDef
		var rows []table.Record
		var err error
		if isVirtual(from) {
			tdef, rows, err = virtualTable(tx, from)
		} else {
			tdef, err = mustTable(tx, from.Table)
		}
		if err != nil {
			return nil, err
		}
		if query.source(from.Alias) != nil {
			return nil, fmt.Errorf("table name %q specified more than once", from.Alias)
		}
		query.sources = append(query.sources, &source{
			alias: from.Alias, tdef: tdef, on: from.On, asOf: from.AsOf,
			virtual: isVirtual(from), rows: rows,
		})
		if from.Call {
			query.sources[len(query.sources)-1].call = callText(from)
		}
	}
	owners := map[string]int{} // у скольких таблиц есть такая колонка
	for _, src := range query.sources {
		for _, col := range src.tdef.Cols {
			owners[col]++
		}
	}
	joined := len(query.sources) > 1
	for _, src := range query.sources {
		src.offset = len(query.envCols)
		src.joined = joined
		if joined {
			for _, col := range src.tdef.Cols {
				query.envCols = append(query.envCols, src.alias+"."+col)
			}
		}
		for i, col := range src.tdef.Cols {
			if owners[col] == 1 {
				query.envCols = append(query.envCols, col)
				src.bare = append(src.bare, i)
			}
		}
		src.width = len(query.envCols) - src.offset
	}
	return query, nil
}

func (query *selectQuery) source(alias string) *source {
	for _, src := range query.sources {
		if src.alias == alias {
			return src
		}
	}
	return nil
}

// fn на каждую строку которая прошла ON и WHERE, false значит хватит
func (query *selectQuery) forEachRow(fn func(env table.Record) (bool, error)) error {
	if query.stats != nil {
		fn = query.stats.timeRows(fn)
	}
	if len(query.sources) == 0 {
		// select без from, одна пустая строка
		ok, err := matches(table.Record{}, query.req.Where)
		if err != nil || !ok {
			return err
		}
		_, err = fn(table.Record{})
		return err
	}
	_, err := query.loop(0, nil, fn)
	return err
}

// вложенный цикл по таблицам, level это какая таблица сейчас, row это уже найденные куски внешних
// индекс для внутренней таблицы выбирается заново на каждую внешнюю строку, потому что значения другие
func (query *selectQuery) loop(level int, row []table.Value, fn func(env table.Record) (bool, error)) (bool, error) {
	src := query.sources[level]
	last := level == len(query.sources)-1
	var st *levelStats
	if query.stats != nil {
		st = &query.stats.levels[level]
		st.loops++
		start := time.Now()
		defer func() { st.dur += time.Since(start) }()
	}
	// одна строка этой таблицы, false значит хватит (LIMIT)
	visit := func(rec table.Record) (bool, error) {
		if st != nil {
			st.read++
		}
		next := make([]table.Value, 0, len(row)+src.width)
		next = src.appendBlock(append(next, row...), rec)
		env := table.Record{Cols: query.envCols[:len(next)], Vals: next}
		ok, err := matches(env, src.on)
		if err != nil || !ok {
			return err == nil, err
		}
		if !last {
			if st != nil {
				st.kept++
			}
			return query.loop(level+1, next, fn)
		}
		if ok, err = matches(env, query.req.Where); err != nil || !ok {
			return err == nil, err
		}
		if st != nil {
			st.kept++
		}
		return fn(env)
	}

	if src.virtual {
		for _, rec := range src.rows {
			if more, err := visit(rec); err != nil || !more {
				return more, err
			}
		}
		return true, nil
	}
	outer := table.Record{Cols: query.envCols[:len(row)], Vals: row}
	sc := planScan(src.tdef, src.alias, andNodes(src.on, query.req.Where), outer)
	if err := query.tx.Scan(src.tdef.Name, &sc); err != nil {
		return false, err
	}
	for ; sc.Valid(); sc.Next() {
		var rec table.Record
		if err := sc.Deref(&rec); err != nil {
			return false, err
		}
		if more, err := visit(rec); err != nil || !more {
			return more, err
		}
	}
	return true, nil
}

// Проверка имен колонок до выполнения
// без нее eval на JOIN мог бы найти не ту колонку (orders.name без такой колонки отрезался бы до name от users)
// и ошибки были бы только если есть хоть одна строка

func (query *selectQuery) checkColumns() error {
	var check func(node QLNode, scope int) error
	check = func(node QLNode, scope int) error {
		switch node.Type {
		case QL_SYM:
			return query.checkName(string(node.Str), scope)
		case QL_STAR:
			if len(node.Str) > 0 && query.source(string(node.Str)) == nil {
				return fmt.Errorf("missing FROM-clause entry for table %q", node.Str)
			}
		}
		for _, kid := range node.Kids {
			if err := check(kid, scope); err != nil {
				return err
			}
		}
		return nil
	}
	// в ON видно только таблицы слева и саму себя
	for i, src := range query.sources {
		if err := check(src.on, i+1); err != nil {
			return err
		}
	}
	all := len(query.sources)
	exprs := slices.Concat(query.req.Output, query.req.GroupBy, []QLNode{query.req.Where, query.req.Having})
	for _, expr := range exprs {
		if err := check(expr, all); err != nil {
			return err
		}
	}
	for _, item := range query.req.OrderBy {
		if isOutputRef(item.Expr, query.req.Names) {
			continue
		}
		if err := check(item.Expr, all); err != nil {
			return err
		}
	}
	return nil
}

func (query *selectQuery) checkName(name string, scope int) error {
	if dot := strings.IndexByte(name, '.'); dot >= 0 {
		alias, col := name[:dot], name[dot+1:]
		idx := slices.IndexFunc(query.sources, func(src *source) bool { return src.alias == alias })
		switch {
		case idx < 0:
			return fmt.Errorf("missing FROM-clause entry for table %q", alias)
		case idx >= scope:
			return fmt.Errorf("invalid reference to FROM-clause entry for table %q", alias)
		case !slices.Contains(query.sources[idx].tdef.Cols, col):
			return fmt.Errorf("column %s.%s does not exist", alias, col)
		}
		return nil
	}
	visible, total := 0, 0
	for i, src := range query.sources {
		if slices.Contains(src.tdef.Cols, name) {
			total++
			if i < scope {
				visible++
			}
		}
	}
	if total > 1 {
		return fmt.Errorf("column reference %q is ambiguous", name)
	}
	if visible == 0 {
		return fmt.Errorf("column %q does not exist", name)
	}
	return nil
}

// ORDER BY 2 или ORDER BY имя_из_select, такое считается по готовой строке результата
func isOutputRef(expr QLNode, names []string) bool {
	return expr.Type == QL_I64 || (expr.Type == QL_SYM && slices.Contains(names, string(expr.Str)))
}

// полное имя alias.col для голых имен, чтобы u.name и name в GROUP BY считались одним и тем же
func (query *selectQuery) canonical(node QLNode) QLNode {
	if node.Type == QL_SYM && !strings.Contains(string(node.Str), ".") {
		for _, src := range query.sources {
			if slices.Contains(src.tdef.Cols, string(node.Str)) {
				node.Str = []byte(src.alias + "." + string(node.Str))
				return node
			}
		}
		return node
	}
	if len(node.Kids) > 0 {
		kids := make([]QLNode, len(node.Kids))
		for i, kid := range node.Kids {
			kids[i] = query.canonical(kid)
		}
		node.Kids = kids
	}
	return node
}

// SELECT

type selectedRow struct {
	input  table.Record  // строка (или группа), по ней считается ORDER BY
	output []table.Value // то что отдаем
}

func execSelect(req *QLSelect, tx *table.DBTX) (*QLResult, error) {
	query, err := prepareSelect(req, tx)
	if err != nil {
		return nil, err
	}
	return query.run()
}

func prepareSelect(req *QLSelect, tx *table.DBTX) (*selectQuery, error) {
	query, err := newSelectQuery(req, tx)
	if err != nil {
		return nil, err
	}
	if err := query.resolveGroupBy(); err != nil {
		return nil, err
	}
	if err := query.checkColumns(); err != nil {
		return nil, err
	}
	return query, nil
}

func (query *selectQuery) run() (*QLResult, error) {
	req := query.req
	var names []string
	var err error
	var rows []selectedRow
	orderBy := req.OrderBy
	if query.grouped() {
		names, rows, orderBy, err = query.execGrouped()
	} else {
		names, rows, err = query.execPlain()
	}
	if err != nil {
		return nil, err
	}

	if orderBy != nil {
		start := time.Now()
		if err := sortRows(orderBy, names, rows); err != nil {
			return nil, err
		}
		if query.stats != nil {
			query.stats.sortDur = time.Since(start)
		}
	}
	res := &QLResult{Names: names}
	start := min(req.Offset, int64(len(rows)))
	end := start + min(req.Limit, int64(len(rows))-start)
	for _, row := range rows[start:end] {
		res.Rows = append(res.Rows, row.output)
	}
	res.Count = len(res.Rows)
	res.Tag = fmt.Sprintf("SELECT %d", res.Count)
	return res, nil
}

func (query *selectQuery) execPlain() ([]string, []selectedRow, error) {
	req := query.req
	names := query.outputNames()
	var rows []selectedRow
	err := query.forEachRow(func(env table.Record) (bool, error) {
		vals, err := query.output(env)
		if err != nil {
			return false, err
		}
		rows = append(rows, selectedRow{env, vals})
		if req.OrderBy != nil {
			return true, nil // сортировать надо все
		}
		// без ORDER BY можно остановиться как только набрали OFFSET + LIMIT
		return int64(len(rows))-req.Offset < req.Limit, nil
	})
	return names, rows, err
}

// * разворачивается во все колонки всех таблиц, u.* в колонки одной
func (query *selectQuery) output(env table.Record) ([]table.Value, error) {
	var vals []table.Value
	for _, expr := range query.req.Output {
		if expr.Type == QL_STAR {
			if len(query.sources) == 0 {
				return nil, errors.New("SELECT * with no tables specified is not valid")
			}
			for _, src := range query.starSources(expr) {
				vals = append(vals, src.values(env)...)
			}
			continue
		}
		out, err := evalAll(env, []QLNode{expr})
		if err != nil {
			return nil, err
		}
		vals = append(vals, out[0])
	}
	return vals, nil
}

func (query *selectQuery) outputNames() []string {
	var names []string
	for i, expr := range query.req.Output {
		if expr.Type != QL_STAR {
			names = append(names, query.req.Names[i])
			continue
		}
		for _, src := range query.starSources(expr) {
			names = append(names, src.tdef.Cols...)
		}
	}
	return names
}

func (query *selectQuery) starSources(star QLNode) []*source {
	if len(star.Str) > 0 {
		return []*source{query.source(string(star.Str))}
	}
	return query.sources
}

// GROUP BY и агрегаты
//
// агрегат в выражениях заменяем на служебную колонку \x00agg0, \x00agg1 ...
// дальше выражения считаются обычным eval по env группы = первая строка группы + эти колонки
// так HAVING count(*) > 1 и ORDER BY sum(x) работают без отдельного кода

var aggregateNames = []string{"count", "sum", "min", "max", "avg"}

type aggregate struct {
	name string
	arg  QLNode // у count(*) пусто
}

type accumulator struct {
	count int64
	sum   int64
	best  table.Value // для min и max
}

type group struct {
	env  table.Record
	accs []accumulator
}

func (query *selectQuery) grouped() bool {
	if query.req.GroupBy != nil {
		return true
	}
	exprs := slices.Concat(query.req.Output, []QLNode{query.req.Having})
	for _, item := range query.req.OrderBy {
		exprs = append(exprs, item.Expr)
	}
	return slices.ContainsFunc(exprs, hasAggregate)
}

func hasAggregate(node QLNode) bool {
	if node.Type == QL_CALL && slices.Contains(aggregateNames, string(node.Str)) {
		return true
	}
	return slices.ContainsFunc(node.Kids, hasAggregate)
}

// GROUP BY 1 и GROUP BY имя_из_select, как в postgres
func (query *selectQuery) resolveGroupBy() error {
	req := query.req
	for i, key := range req.GroupBy {
		var target QLNode
		switch {
		case key.Type == QL_I64:
			if key.I64 < 1 || int(key.I64) > len(req.Output) {
				return fmt.Errorf("GROUP BY position %d is not in select list", key.I64)
			}
			target = req.Output[key.I64-1]
		case key.Type == QL_SYM && query.checkName(string(key.Str), len(query.sources)) != nil:
			idx := slices.Index(req.Names, string(key.Str))
			if idx < 0 {
				continue // пусть ругается checkColumns
			}
			target = req.Output[idx]
		default:
			continue
		}
		if target.Type == QL_STAR || hasAggregate(target) {
			return errors.New("aggregate functions are not allowed in GROUP BY")
		}
		req.GroupBy[i] = target
	}
	for _, key := range req.GroupBy {
		if hasAggregate(key) {
			return errors.New("aggregate functions are not allowed in GROUP BY")
		}
	}
	return nil
}

type grouping struct {
	keys []QLNode
	aggs []aggregate
}

func aggColumn(i int) string {
	return fmt.Sprintf("\x00agg%d", i)
}

// агрегат -> служебная колонка, одинаковые агрегаты считаем один раз
func (grp *grouping) rewrite(node QLNode) (QLNode, error) {
	if node.Type == QL_CALL && slices.Contains(aggregateNames, string(node.Str)) {
		name := string(node.Str)
		if len(node.Kids) != 1 {
			return node, fmt.Errorf("function %s() takes exactly one argument", name)
		}
		arg := node.Kids[0]
		if arg.Type == QL_STAR {
			if name != "count" {
				return node, fmt.Errorf("%s(*) is not valid, only count(*)", name)
			}
			arg = QLNode{}
		} else if hasAggregate(arg) {
			return node, errors.New("aggregate function calls cannot be nested")
		}
		idx := slices.IndexFunc(grp.aggs, func(agg aggregate) bool { return agg.name == name && nodesEqual(agg.arg, arg) })
		if idx < 0 {
			grp.aggs = append(grp.aggs, aggregate{name, arg})
			idx = len(grp.aggs) - 1
		}
		return QLNode{Value: table.Value{Type: QL_SYM, Str: []byte(aggColumn(idx))}}, nil
	}
	if len(node.Kids) > 0 {
		kids := make([]QLNode, len(node.Kids))
		for i, kid := range node.Kids {
			var err error
			if kids[i], err = grp.rewrite(kid); err != nil {
				return node, err
			}
		}
		node.Kids = kids
	}
	return node, nil
}

// после rewrite в выражении могут остаться только ключи группы, агрегаты и константы
// иначе непонятно из какой строки группы брать значение
func (grp *grouping) checkGrouped(node QLNode) error {
	if slices.ContainsFunc(grp.keys, func(key QLNode) bool { return nodesEqual(key, node) }) {
		return nil
	}
	switch node.Type {
	case QL_SYM:
		if strings.HasPrefix(string(node.Str), "\x00agg") {
			return nil
		}
		return fmt.Errorf("column %q must appear in the GROUP BY clause or be used in an aggregate function", node.Str)
	case QL_STAR:
		return errors.New("SELECT * with GROUP BY is not supported, list the columns")
	}
	for _, kid := range node.Kids {
		if err := grp.checkGrouped(kid); err != nil {
			return err
		}
	}
	return nil
}

func nodesEqual(a, b QLNode) bool {
	return a.Type == b.Type && a.I64 == b.I64 && bytes.Equal(a.Str, b.Str) &&
		slices.EqualFunc(a.Kids, b.Kids, nodesEqual)
}

func (query *selectQuery) execGrouped() ([]string, []selectedRow, []QLOrder, error) {
	req := query.req
	grp := &grouping{}
	for _, key := range req.GroupBy {
		grp.keys = append(grp.keys, query.canonical(key))
	}
	prepare := func(expr QLNode) (QLNode, error) {
		out, err := grp.rewrite(query.canonical(expr))
		if err != nil {
			return out, err
		}
		return out, grp.checkGrouped(out)
	}
	output := make([]QLNode, len(req.Output))
	for i, expr := range req.Output {
		var err error
		if output[i], err = prepare(expr); err != nil {
			return nil, nil, nil, err
		}
	}
	having, err := prepare(req.Having)
	if err != nil {
		return nil, nil, nil, err
	}
	var orderBy []QLOrder
	for _, item := range req.OrderBy {
		if !isOutputRef(item.Expr, req.Names) {
			if item.Expr, err = prepare(item.Expr); err != nil {
				return nil, nil, nil, err
			}
		}
		orderBy = append(orderBy, item)
	}

	// раскладываем строки по группам, порядок групп как встретились
	groups := map[string]*group{}
	var order []*group
	err = query.forEachRow(func(env table.Record) (bool, error) {
		keyVals, err := evalAll(env, grp.keys)
		if err != nil {
			return false, err
		}
		key := groupKey(keyVals)
		g := groups[key]
		if g == nil {
			// env переиспользуется между строками только по Cols, Vals всегда свои, можно хранить
			g = &group{env: env, accs: make([]accumulator, len(grp.aggs))}
			groups[key] = g
			order = append(order, g)
		}
		for i, agg := range grp.aggs {
			if err := g.accs[i].add(agg, env); err != nil {
				return false, err
			}
		}
		return true, nil
	})
	if err != nil {
		return nil, nil, nil, err
	}
	// без GROUP BY одна группа всегда, даже на пустой таблице (select count(*) это 0, а не пусто)
	if req.GroupBy == nil && len(order) == 0 {
		order = append(order, &group{accs: make([]accumulator, len(grp.aggs))})
	}

	start := time.Now()
	var rows []selectedRow
	for _, g := range order {
		env := table.Record{Cols: slices.Clone(g.env.Cols), Vals: slices.Clone(g.env.Vals)}
		for i, agg := range grp.aggs {
			val, err := g.accs[i].result(agg.name)
			if err != nil {
				return nil, nil, nil, err
			}
			env.Cols = append(env.Cols, aggColumn(i))
			env.Vals = append(env.Vals, val)
		}
		ok, err := matches(env, having)
		if err != nil {
			return nil, nil, nil, err
		}
		if !ok {
			continue
		}
		vals, err := evalAll(env, output)
		if err != nil {
			return nil, nil, nil, err
		}
		rows = append(rows, selectedRow{env, vals})
	}
	if query.stats != nil {
		query.stats.groups, query.stats.groupsKept = len(order), len(rows)
		query.stats.groupDur = time.Since(start)
	}
	return req.Names, rows, orderBy, nil
}

// значения группы в одну строку для ключа мапы, с длинами, чтобы ('ab','c') и ('a','bc') не склеились
func groupKey(vals []table.Value) string {
	var key []byte
	for _, val := range vals {
		key = append(key, byte(val.Type))
		if val.Type == table.TYPE_INT64 {
			key = binary.BigEndian.AppendUint64(key, uint64(val.I64))
		} else {
			key = binary.AppendUvarint(key, uint64(len(val.Str)))
			key = append(key, val.Str...)
		}
	}
	return string(key)
}

func (acc *accumulator) add(agg aggregate, env table.Record) error {
	acc.count++
	if agg.name == "count" {
		if agg.arg.Type != QL_UNINIT {
			// аргумент все равно считаем, чтобы count(1 / 0) упал как в postgres
			if _, err := evalAll(env, []QLNode{agg.arg}); err != nil {
				return err
			}
		}
		return nil
	}
	out, err := evalAll(env, []QLNode{agg.arg})
	if err != nil {
		return err
	}
	val := out[0]
	switch agg.name {
	case "sum", "avg":
		if val.Type != table.TYPE_INT64 {
			return fmt.Errorf("function %s(text) does not exist", agg.name)
		}
		if (val.I64 > 0 && acc.sum > math.MaxInt64-val.I64) || (val.I64 < 0 && acc.sum < math.MinInt64-val.I64) {
			return errors.New("bigint out of range")
		}
		acc.sum += val.I64
	case "min", "max":
		if acc.count > 1 && val.Type != acc.best.Type {
			return fmt.Errorf("%s() got values of different types", agg.name)
		}
		better := compareValues(val, acc.best) < 0
		if agg.name == "max" {
			better = compareValues(val, acc.best) > 0
		}
		if acc.count == 1 || better {
			acc.best = val
		}
	}
	return nil
}

// NULL у нас нет, поэтому на пустой группе (бывает только без GROUP BY)
//   - count 0, sum 0 (postgres дал бы NULL, но 0 это то что обычно и хотят)
//   - min, max, avg ошибка, честного ответа без NULL нет
func (acc *accumulator) result(name string) (table.Value, error) {
	integer := func(n int64) table.Value { return table.Value{Type: table.TYPE_INT64, I64: n} }
	switch name {
	case "count":
		return integer(acc.count), nil
	case "sum":
		return integer(acc.sum), nil
	}
	if acc.count == 0 {
		return table.Value{}, fmt.Errorf("%s() over zero rows is NULL, and NULL is not supported", name)
	}
	if name == "avg" {
		return integer(acc.sum / acc.count), nil // целое деление, дробных чисел у нас нет
	}
	return acc.best, nil
}

// ORDER BY как в postgres
//   - имя колонки результата (alias)
//   - номер колонки результата, ORDER BY 2
//   - иначе любое выражение по строке таблицы
func sortRows(orderBy []QLOrder, names []string, rows []selectedRow) error {
	keys := make([][]table.Value, len(rows))
	for i, row := range rows {
		for _, item := range orderBy {
			val, err := orderKey(item.Expr, names, row)
			if err != nil {
				return err
			}
			keys[i] = append(keys[i], val)
		}
	}
	var sortErr error
	order := make([]int, len(rows))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		for k, item := range orderBy {
			left, right := keys[order[a]][k], keys[order[b]][k]
			if left.Type != right.Type {
				sortErr = errors.New("ORDER BY values have different types")
				return false
			}
			result := compareValues(left, right)
			if item.Desc {
				result = -result
			}
			if result != 0 {
				return result < 0
			}
		}
		return false
	})
	if sortErr != nil {
		return sortErr
	}
	sorted := make([]selectedRow, len(rows))
	for i, idx := range order {
		sorted[i] = rows[idx]
	}
	copy(rows, sorted)
	return nil
}

func orderKey(expr QLNode, names []string, row selectedRow) (table.Value, error) {
	if expr.Type == QL_I64 {
		if expr.I64 < 1 || int(expr.I64) > len(row.output) {
			return table.Value{}, fmt.Errorf("ORDER BY position %d is not in select list", expr.I64)
		}
		return row.output[expr.I64-1], nil
	}
	if expr.Type == QL_SYM {
		if idx := slices.Index(names, string(expr.Str)); idx >= 0 {
			return row.output[idx], nil
		}
	}
	out, err := evalAll(row.input, []QLNode{expr})
	if err != nil {
		return table.Value{}, err
	}
	return out[0], nil
}

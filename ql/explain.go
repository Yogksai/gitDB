package ql

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Yogksai/gitDB/table"
)

// EXPLAIN и EXPLAIN ANALYZE
// синтаксис как в postgres, а вывод свой, потому что постгресовый читать больно
//   - шаги пронумерованы в порядке выполнения, а не деревом которое читают снизу вверх
//   - строки итогом за весь запрос, а не средним на проход как rows=60 loops=7847702
//   - время у шага только свое, без вложенных, плюс процент и полоска
//   - внизу подсказки, какой индекс бы помог
//
// время меряем на входе и выходе из таблицы, а не на каждой строке, иначе на сотнях миллионов
// строк сам замер жрал бы больше запроса
// работу над готовыми строками (агрегаты, output) меряем на каждой 64-й и умножаем

type levelStats struct {
	loops int64 // сколько раз заходили в таблицу, у первой 1, у внутренней по разу на внешнюю строку
	read  int64 // строк прочитали из дерева
	kept  int64 // из них прошли фильтр
	dur   time.Duration
}

type selectStats struct {
	levels     []levelStats
	calls      int64 // строки которые дошли до output или group by
	sampled    int64
	sampledDur time.Duration
	groups     int
	groupsKept int
	groupDur   time.Duration
	sortDur    time.Duration
}

const SAMPLE_EVERY = 64

func (stats *selectStats) timeRows(fn func(table.Record) (bool, error)) func(table.Record) (bool, error) {
	return func(env table.Record) (bool, error) {
		stats.calls++
		if stats.calls%SAMPLE_EVERY != 1 {
			return fn(env)
		}
		start := time.Now()
		more, err := fn(env)
		stats.sampledDur += time.Since(start)
		stats.sampled++
		return more, err
	}
}

func (stats *selectStats) rowsDur() time.Duration {
	if stats.sampled == 0 {
		return 0
	}
	return time.Duration(float64(stats.sampledDur) * float64(stats.calls) / float64(stats.sampled))
}

func execExplain(req *QLExplain, tx *table.DBTX) (*QLResult, error) {
	out := &planWriter{}
	switch stmt := req.Stmt.(type) {
	case *QLSelect:
		query, err := prepareSelect(stmt, tx)
		if err != nil {
			return nil, err
		}
		if req.Analyze {
			query.stats = &selectStats{levels: make([]levelStats, len(query.sources))}
			start := time.Now()
			res, err := query.run()
			if err != nil {
				return nil, err
			}
			out.analyzed, out.total, out.returned = true, time.Since(start), res.Count
		}
		query.explain(out)
	case *QLUpdate, *QLDelete:
		if req.Analyze {
			return nil, errors.New("EXPLAIN ANALYZE only works with SELECT, on UPDATE and DELETE it would really change the data")
		}
		if err := explainWrite(tx, stmt, out); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("EXPLAIN only works with SELECT, UPDATE and DELETE")
	}
	return out.result(), nil
}

// SELECT

// планы таблиц без настоящих значений
// вместо строк внешних таблиц подставляем болванки нужного типа, тогда planScan выбирает ровно то же
// что выберет при выполнении, b.id = a.id + 1 все так же считается известным для b
func (query *selectQuery) sketchPlans() ([]scanPlan, []table.Record) {
	var plans []scanPlan
	var outers []table.Record
	var row []table.Value
	for _, src := range query.sources {
		outer := table.Record{Cols: query.envCols[:len(row)], Vals: row}
		where := andNodes(src.on, query.req.Where)
		if src.virtual { // индексов нет, проверяем все
			parts := splitAnd(where)
			plans = append(plans, scanPlan{index: -1, parts: parts, covered: make([]bool, len(parts))})
		} else {
			plans = append(plans, choosePlan(src.tdef, src.alias, where, outer))
		}
		outers = append(outers, outer)
		row = src.appendBlock(slices.Clone(row), placeholderRow(src.tdef))
	}
	return plans, outers
}

// единица а не ноль, чтобы a.x / b.y не падал на делении
func placeholderRow(tdef *table.TableDef) table.Record {
	rec := table.Record{Cols: tdef.Cols}
	for _, typ := range tdef.Types {
		rec.Vals = append(rec.Vals, table.Value{Type: typ, I64: 1})
	}
	return rec
}

func (query *selectQuery) explain(out *planWriter) {
	req, stats := query.req, query.stats
	if len(query.sources) == 0 {
		out.step("compute one row, there is no FROM")
	}

	// кусок WHERE который ушел в индекс хоть на одной таблице отсеивать нечего
	plans, outers := query.sketchPlans()
	whereParts := splitAnd(req.Where)
	whereCovered := make([]bool, len(whereParts))
	onCount := make([]int, len(query.sources))
	for i, src := range query.sources {
		onCount[i] = len(splitAnd(src.on))
		for j := range whereParts {
			whereCovered[j] = whereCovered[j] || plans[i].covered[onCount[i]+j]
		}
	}
	checked := func(level, part int) bool {
		if part < onCount[level] {
			return !plans[level].covered[part]
		}
		return !whereCovered[part-onCount[level]]
	}

	last := len(query.sources) - 1
	for i, src := range query.sources {
		plan := plans[i]
		title := "read " + src.tdef.Name
		if src.call != "" {
			title = "read " + src.call
		}
		switch {
		case src.asOf == nil:
		case src.asOf.Hash != "":
			title += fmt.Sprintf(" as of '%s'", src.asOf.Hash)
		default:
			title += fmt.Sprintf(" as of %d", src.asOf.Commit)
		}
		if src.alias != src.tdef.Name {
			title += " as " + src.alias
		}
		if i > 0 {
			title = "for each " + query.aliases(i) + ": " + title
		}
		out.step(title)
		if src.virtual {
			out.detail(fmt.Sprintf("computed in memory, %s", plural(int64(len(src.rows)), "row")))
		} else {
			out.detail(plan.describe(src.tdef))
		}
		// ON проверяется на своей таблице, WHERE только когда собрали строку из всех таблиц
		var filter []QLNode
		for j, part := range plan.parts {
			if (j < onCount[i] || i == last) && checked(i, j) {
				filter = append(filter, part)
			}
		}

		if stats != nil {
			st := stats.levels[i]
			text := plural(st.read, "row")
			if i > 0 {
				text = fmt.Sprintf("%s, %s (%s per %s)",
					plural(st.loops, "lookup"), plural(st.read, "row"), perLoop(st.read, st.loops), query.aliases(i))
			}
			self := st.dur
			if i < last {
				self -= stats.levels[i+1].dur
			} else {
				self -= stats.rowsDur()
			}
			out.timed(text, max(self, 0))
			out.read += st.read
		}
		if len(filter) > 0 {
			if note := plan.unusedIndexes(src.tdef); note != "" && !src.virtual {
				out.detail(note)
			}
			out.detail("keep if " + joinAnd(filter))
			if stats != nil {
				st := stats.levels[i]
				out.detail(fmt.Sprintf("%s -> %s (%s kept)", countText(st.read), plural(st.kept, "row"), percentText(st.kept, st.read)))
			}
		}
		if !src.virtual {
			planHints(out, src.tdef, src.alias, plan, outers[i], func(part int) bool { return checked(i, part) })
		}
	}

	switch {
	case query.grouped():
		aggs := query.aggregateTexts()
		title := "compute " + strings.Join(aggs, ", ")
		if req.GroupBy != nil {
			title = "group by " + joinList(req.GroupBy)
			if len(aggs) > 0 {
				title += ", compute " + strings.Join(aggs, ", ")
			}
		}
		out.step(title)
		if stats != nil {
			out.timed(plural(int64(stats.groups), "group"), stats.rowsDur()+stats.groupDur)
		}
		if req.Having.Type != QL_UNINIT {
			out.detail("keep groups if " + sqlText(req.Having))
			if stats != nil {
				out.detail(fmt.Sprintf("%s -> %s", countText(int64(stats.groups)), plural(int64(stats.groupsKept), "group")))
			}
		}
	case len(query.sources) > 0:
		out.step("output " + joinList(req.Output))
		if stats != nil {
			out.timed(plural(stats.calls, "row"), stats.rowsDur())
		}
	}

	if req.OrderBy != nil {
		var items []string
		for _, item := range req.OrderBy {
			text := sqlText(item.Expr)
			if item.Desc {
				text += " desc"
			}
			items = append(items, text)
		}
		out.step("sort by " + strings.Join(items, ", "))
		if stats != nil {
			out.timed("in memory", stats.sortDur)
		}
	}
	if req.Limit != math.MaxInt64 || req.Offset > 0 {
		var parts []string
		if req.Limit != math.MaxInt64 {
			parts = append(parts, fmt.Sprintf("limit %d", req.Limit))
		}
		if req.Offset > 0 {
			parts = append(parts, fmt.Sprintf("offset %d", req.Offset))
		}
		out.step(strings.Join(parts, " "))
		if req.OrderBy == nil && !query.grouped() && len(query.sources) > 0 {
			out.detail("stops reading as soon as it has enough rows")
		}
	}
}

// a или a, b для заголовка шага, это все таблицы до level
func (query *selectQuery) aliases(level int) string {
	var names []string
	for _, src := range query.sources[:level] {
		names = append(names, src.alias)
	}
	return strings.Join(names, ", ")
}

func (query *selectQuery) aggregateTexts() []string {
	var texts []string
	var walk func(node QLNode)
	walk = func(node QLNode) {
		if node.Type == QL_CALL && slices.Contains(aggregateNames, string(node.Str)) {
			if text := sqlText(node); !slices.Contains(texts, text) {
				texts = append(texts, text)
			}
			return
		}
		for _, kid := range node.Kids {
			walk(kid)
		}
	}
	for _, expr := range query.req.Output {
		walk(expr)
	}
	walk(query.req.Having)
	for _, item := range query.req.OrderBy {
		walk(item.Expr)
	}
	return texts
}

// UPDATE и DELETE, только план, без ANALYZE

func explainWrite(tx *table.DBTX, stmt any, out *planWriter) error {
	var name, action string
	var where QLNode
	switch req := stmt.(type) {
	case *QLUpdate:
		name, where = req.Table, req.Where
		var sets []string
		for i, col := range req.Names {
			sets = append(sets, col+" = "+sqlText(req.Values[i]))
		}
		action = "update matching rows: set " + strings.Join(sets, ", ")
	case *QLDelete:
		name, where, action = req.Table, req.Where, "delete matching rows"
	}
	tdef, err := mustTable(tx, name)
	if err != nil {
		return err
	}
	plan := choosePlan(tdef, tdef.Name, where, table.Record{})
	out.step("read " + tdef.Name)
	out.detail(plan.describe(tdef))
	var filter []QLNode
	for j, part := range plan.parts {
		if !plan.covered[j] {
			filter = append(filter, part)
		}
	}
	if len(filter) > 0 {
		if note := plan.unusedIndexes(tdef); note != "" {
			out.detail(note)
		}
		out.detail("keep if " + joinAnd(filter))
	}
	out.step(action)
	planHints(out, tdef, tdef.Name, plan, table.Record{}, func(part int) bool { return !plan.covered[part] })
	return nil
}

// как читаем таблицу, словами

func (plan scanPlan) describe(tdef *table.TableDef) string {
	if plan.index < 0 {
		return "whole table"
	}
	used := len(plan.eq)
	if plan.lower != nil || plan.upper != nil {
		used++
	}
	index := tdef.Indexes[plan.index]
	index = index[:max(len(indexColumns(tdef, plan.index)), used)]
	name := "primary key"
	if plan.index > 0 {
		name = "index (" + strings.Join(index, ", ") + ")"
	}
	var conds []string
	for _, cond := range plan.eq {
		conds = append(conds, cond.col+" = "+sqlText(cond.expr))
	}
	if text := plan.rangeText(); text != "" {
		conds = append(conds, text)
	}
	kind := "range on "
	if used == len(plan.eq) && used >= len(index) {
		kind = "lookup by "
	}
	return kind + name + ": " + strings.Join(conds, ", ")
}

// timestamp in (a.timestamp, a.timestamp + 3600], круглая скобка не включая, квадратная включая
func (plan scanPlan) rangeText() string {
	lower, upper := plan.lower, plan.upper
	switch {
	case lower != nil && lower.expr.Type == QL_LIKE:
		return sqlText(lower.expr)
	case lower != nil && upper != nil:
		open, close := "(", ")"
		if lower.op == QL_CMP_GE {
			open = "["
		}
		if upper.op == QL_CMP_LE {
			close = "]"
		}
		return fmt.Sprintf("%s in %s%s, %s%s", lower.col, open, sqlText(lower.expr), sqlText(upper.expr), close)
	case lower != nil:
		return lower.col + " " + opNames[lower.op] + " " + sqlText(lower.expr)
	case upper != nil:
		return upper.col + " " + opNames[upper.op] + " " + sqlText(upper.expr)
	}
	return ""
}

func (plan scanPlan) unusedIndexes(tdef *table.TableDef) string {
	if plan.index >= 0 || len(tdef.Indexes) < 2 {
		return ""
	}
	var names []string
	for i := 1; i < len(tdef.Indexes); i++ {
		names = append(names, "index ("+strings.Join(indexColumns(tdef, i), ", ")+")")
	}
	return "not used: " + strings.Join(names, ", ") + ", nothing narrows their first column"
}

// ко вторичному индексу в конец дописан pk (см table.go), людям его показывать незачем
// если только план по нему не идет, тогда describe его оставит
func indexColumns(tdef *table.TableDef, i int) []string {
	index := tdef.Indexes[i]
	if i == 0 {
		return index
	}
	end := len(index)
	for end > 1 && slices.Contains(tdef.Indexes[0], index[end-1]) {
		end--
	}
	return index[:end]
}

// Подсказки
//   - колонка = известное значение, а индекса который начинается с этой колонки нет
//     если таблицу и так читаем диапазоном по другой колонке, советуем составной (колонка, диапазон)
//   - LIKE '%...' и ILIKE индекс не возьмут вообще, просто говорим почему

func planHints(out *planWriter, tdef *table.TableDef, alias string, plan scanPlan, outer table.Record, checked func(part int) bool) {
	var rangeCol string
	if plan.lower != nil {
		rangeCol = plan.lower.col
	} else if plan.upper != nil {
		rangeCol = plan.upper.col
	}
	for j, part := range plan.parts {
		if !checked(j) {
			continue
		}
		likeHint(out, part)
		if part.Type == QL_LIKE {
			continue
		}
		for _, cond := range indexConditions(tdef, alias, part, outer) {
			if cond.op != QL_CMP_EQ {
				continue
			}
			if slices.ContainsFunc(tdef.Indexes, func(index []string) bool { return index[0] == cond.col }) {
				continue
			}
			cols := []string{cond.col}
			if rangeCol != "" && rangeCol != cond.col {
				cols = append(cols, rangeCol)
			}
			out.hint(fmt.Sprintf("%s is checked row by row, no index of %s starts with %s\nCREATE INDEX ON %s (%s);",
				sqlText(part), tdef.Name, cond.col, tdef.Name, strings.Join(cols, ", ")))
		}
	}
}

func likeHint(out *planWriter, part QLNode) {
	if part.Type != QL_LIKE && part.Type != QL_ILIKE {
		return
	}
	if part.Kids[0].Type != QL_SYM {
		return
	}
	if part.Type == QL_ILIKE {
		out.hint(sqlText(part) + " can't use an index, ILIKE ignores case and the index doesn't")
		return
	}
	pattern := part.Kids[1]
	if pattern.Type == QL_STR && len(pattern.Str) > 0 && (pattern.Str[0] == '%' || pattern.Str[0] == '_') {
		out.hint(sqlText(part) + " can't use an index, the pattern starts with a wildcard")
	}
}

// Вывод

type planLine struct {
	text  string
	timed bool
	dur   time.Duration
}

type planWriter struct {
	lines    []planLine
	hints    []string
	steps    int
	analyzed bool
	total    time.Duration
	read     int64
	returned int
}

func (out *planWriter) step(title string) {
	out.steps++
	out.lines = append(out.lines, planLine{text: fmt.Sprintf("%d. %s", out.steps, title)})
}

func (out *planWriter) detail(text string) {
	out.lines = append(out.lines, planLine{text: "   " + text})
}

func (out *planWriter) timed(text string, dur time.Duration) {
	out.lines = append(out.lines, planLine{text: "   " + text, timed: true, dur: dur})
}

func (out *planWriter) hint(text string) {
	if !slices.Contains(out.hints, text) {
		out.hints = append(out.hints, text)
	}
}

const BAR_WIDTH = 20

func (out *planWriter) result() *QLResult {
	width := 0
	for _, line := range out.lines {
		if line.timed {
			width = max(width, utf8.RuneCountInString(line.text))
		}
	}
	var texts []string
	for _, line := range out.lines {
		if !line.timed {
			texts = append(texts, line.text)
			continue
		}
		share := 0.0
		if out.total > 0 {
			share = min(float64(line.dur)/float64(out.total), 1)
		}
		blocks := int(share*BAR_WIDTH + 0.5)
		if blocks == 0 && share >= 0.01 {
			blocks = 1
		}
		pad := strings.Repeat(" ", width-utf8.RuneCountInString(line.text))
		text := fmt.Sprintf("%s%s  %7s  %3d%%  %s", line.text, pad, durationText(line.dur), int(share*100+0.5), strings.Repeat("█", blocks))
		texts = append(texts, strings.TrimRight(text, " "))
	}
	if out.analyzed {
		texts = append(texts, fmt.Sprintf("total %s, read %s rows, returned %s", durationText(out.total), countText(out.read), plural(int64(out.returned), "row")))
	}
	for _, hint := range out.hints {
		texts = append(texts, "")
		for i, line := range strings.Split(hint, "\n") {
			prefix := "hint: "
			if i > 0 {
				prefix = "      "
			}
			texts = append(texts, prefix+line)
		}
	}

	res := &QLResult{Names: []string{"QUERY PLAN"}, Tag: "EXPLAIN"}
	for _, text := range texts {
		res.Rows = append(res.Rows, []table.Value{{Type: table.TYPE_BYTES, Str: []byte(text)}})
	}
	res.Count = len(res.Rows)
	return res
}

// 7847702 -> 7.8M, 470862120 -> 471M
func countText(n int64) string {
	if n < 1000 {
		return strconv.FormatInt(n, 10)
	}
	value, unit := float64(n), ""
	for _, next := range []string{"K", "M", "B"} {
		if value < 1000 {
			break
		}
		value, unit = value/1000, next
	}
	if value < 10 {
		return strconv.FormatFloat(value, 'f', 1, 64) + unit
	}
	return strconv.FormatFloat(value, 'f', 0, 64) + unit
}

func perLoop(rows, loops int64) string {
	if loops == 0 {
		return "0"
	}
	avg := float64(rows) / float64(loops)
	if avg < 9.95 {
		return "~" + strconv.FormatFloat(avg, 'f', 1, 64)
	}
	return "~" + countText(int64(avg+0.5))
}

func percentText(part, whole int64) string {
	if whole == 0 {
		return "0%"
	}
	pct := float64(part) * 100 / float64(whole)
	switch {
	case pct == 0:
		return "0%"
	case pct < 0.01:
		return "<0.01%"
	case pct < 1:
		return strconv.FormatFloat(pct, 'f', 2, 64) + "%"
	case pct < 10:
		return strconv.FormatFloat(pct, 'f', 1, 64) + "%"
	}
	return strconv.FormatFloat(pct, 'f', 0, 64) + "%"
}

func durationText(d time.Duration) string {
	switch {
	case d < time.Millisecond:
		return fmt.Sprintf("%dµs", d.Microseconds())
	case d < 10*time.Millisecond:
		return fmt.Sprintf("%.1fms", float64(d)/float64(time.Millisecond))
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	return fmt.Sprintf("%dm %02ds", int(d.Minutes()), int(d.Seconds())%60)
}

func plural(n int64, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return countText(n) + " " + word + "s"
}

// Выражение обратно в sql, для людей
// скобки только где без них поменялся бы смысл

var precedence = map[uint32]int{
	QL_OR: 1, QL_AND: 2, QL_NOT: 3,
	QL_CMP_GE: 4, QL_CMP_GT: 4, QL_CMP_LT: 4, QL_CMP_LE: 4, QL_CMP_EQ: 4, QL_CMP_NE: 4, QL_LIKE: 4, QL_ILIKE: 4,
	QL_ADD: 5, QL_SUB: 5, QL_CONCAT: 5,
	QL_MUL: 6, QL_DIV: 6, QL_MOD: 6,
	QL_NEG: 7,
}

func sqlText(node QLNode) string {
	switch node.Type {
	case QL_UNINIT:
		return ""
	case QL_SYM:
		return string(node.Str)
	case QL_I64:
		return strconv.FormatInt(node.I64, 10)
	case QL_STR:
		return "'" + strings.ReplaceAll(string(node.Str), "'", "''") + "'"
	case QL_STAR:
		if len(node.Str) > 0 {
			return string(node.Str) + ".*"
		}
		return "*"
	case QL_CALL:
		return string(node.Str) + "(" + joinList(node.Kids) + ")"
	case QL_TUP:
		return "(" + joinList(node.Kids) + ")"
	case QL_NOT:
		return "NOT " + sqlKid(node.Kids[0], precedence[QL_NOT], false)
	case QL_NEG:
		return "-" + sqlKid(node.Kids[0], precedence[QL_NEG], false)
	}
	op := opNames[node.Type]
	switch node.Type {
	case QL_AND, QL_OR, QL_LIKE, QL_ILIKE:
		op = strings.ToUpper(op)
	case QL_CMP_NE:
		op = "<>"
	}
	prec := precedence[node.Type]
	return sqlKid(node.Kids[0], prec, false) + " " + op + " " + sqlKid(node.Kids[1], prec, true)
}

// a - (b - c) без скобок стало бы (a - b) - c, поэтому справа скобки и на равном приоритете
func sqlKid(kid QLNode, parent int, right bool) string {
	text := sqlText(kid)
	if prec, isOp := precedence[kid.Type]; isOp && (prec < parent || (right && prec == parent)) {
		return "(" + text + ")"
	}
	return text
}

func joinList(nodes []QLNode) string {
	var texts []string
	for _, node := range nodes {
		texts = append(texts, sqlText(node))
	}
	return strings.Join(texts, ", ")
}

func joinAnd(nodes []QLNode) string {
	if len(nodes) == 1 {
		return sqlText(nodes[0])
	}
	var texts []string
	for _, node := range nodes {
		texts = append(texts, sqlKid(node, precedence[QL_AND], false))
	}
	return strings.Join(texts, " AND ")
}

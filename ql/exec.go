package ql

import (
	"errors"
	"fmt"
	"slices"
	"sort"

	"GitDB/table"
)

type QLResult struct {
	Tag   string          // как в psql, SELECT 2, INSERT 0 3, UPDATE 1, CREATE TABLE
	Names []string        // select, имена колонок
	Rows  [][]table.Value // select, строки
	Count int             // сколько строк вернули или задели
}

// строки таблицы по WHERE, индекс выбирает planScan, а WHERE проверяем целиком на каждой строке
// fn вернул false значит хватит, дальше не читаем (для LIMIT)
func scanWhere(tx *table.DBTX, tdef *table.TableDef, where QLNode, fn func(table.Record) (bool, error)) error {
	sc := planScan(tdef, where)
	if err := tx.Scan(tdef.Name, &sc); err != nil {
		return err
	}
	for ; sc.Valid(); sc.Next() {
		var rec table.Record
		if err := sc.Deref(&rec); err != nil {
			return err
		}
		ok, err := matches(rec, where)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		more, err := fn(rec)
		if err != nil || !more {
			return err
		}
	}
	return nil
}

func matches(rec table.Record, where QLNode) (bool, error) {
	if where.Type == QL_UNINIT {
		return true, nil
	}
	ctx := evalContext{env: rec}
	eval(&ctx, where)
	if ctx.err != nil {
		return false, ctx.err
	}
	if ctx.out.Type != table.TYPE_INT64 {
		return false, errors.New("argument of WHERE must be a boolean")
	}
	return ctx.out.I64 != 0, nil
}

func mustTable(tx *table.DBTX, name string) (*table.TableDef, error) {
	tdef := table.GetTableDef(tx, name)
	if tdef == nil {
		return nil, fmt.Errorf("relation %q does not exist", name)
	}
	return tdef, nil
}

// SELECT

type selectedRow struct {
	input  table.Record  // строка таблицы, по ней считается ORDER BY
	output []table.Value // то что отдаем
}

func execSelect(req *QLSelect, tx *table.DBTX) (*QLResult, error) {
	res := &QLResult{}
	var rows []selectedRow
	add := func(input table.Record) (bool, error) {
		names, vals, err := selectOutput(req, input)
		if err != nil {
			return false, err
		}
		res.Names = names
		rows = append(rows, selectedRow{input, vals})
		if req.OrderBy != nil {
			return true, nil // сортировать надо все
		}
		// без ORDER BY можно остановиться как только набрали OFFSET + LIMIT
		return int64(len(rows))-req.Offset < req.Limit, nil
	}

	if req.Table == "" {
		// select без from, одна пустая строка
		if ok, err := matches(table.Record{}, req.Where); err != nil {
			return nil, err
		} else if ok {
			if _, err := add(table.Record{}); err != nil {
				return nil, err
			}
		}
	} else {
		tdef, err := mustTable(tx, req.Table)
		if err != nil {
			return nil, err
		}
		if err := scanWhere(tx, tdef, req.Where, add); err != nil {
			return nil, err
		}
		if res.Names == nil {
			res.Names = expandNames(req, tdef) // пустой результат, но заголовок все равно нужен
		}
	}

	if req.OrderBy != nil {
		if err := sortRows(req, res.Names, rows); err != nil {
			return nil, err
		}
	}
	start := min(req.Offset, int64(len(rows)))
	end := start + min(req.Limit, int64(len(rows))-start)
	for _, row := range rows[start:end] {
		res.Rows = append(res.Rows, row.output)
	}
	res.Count = len(res.Rows)
	res.Tag = fmt.Sprintf("SELECT %d", res.Count)
	return res, nil
}

// * разворачивается во все колонки, остальное считается по строке
func selectOutput(req *QLSelect, input table.Record) ([]string, []table.Value, error) {
	var names []string
	var vals []table.Value
	for i, expr := range req.Output {
		if expr.Type == QL_STAR {
			if req.Table == "" {
				return nil, nil, errors.New("SELECT * with no tables specified is not valid")
			}
			names = append(names, input.Cols...)
			vals = append(vals, input.Vals...)
			continue
		}
		out, err := evalAll(input, []QLNode{expr})
		if err != nil {
			return nil, nil, err
		}
		names = append(names, req.Names[i])
		vals = append(vals, out[0])
	}
	return names, vals, nil
}

func expandNames(req *QLSelect, tdef *table.TableDef) []string {
	var names []string
	for i, expr := range req.Output {
		if expr.Type == QL_STAR {
			names = append(names, tdef.Cols...)
		} else {
			names = append(names, req.Names[i])
		}
	}
	return names
}

// ORDER BY как в postgres
//   - имя колонки результата (alias)
//   - номер колонки результата, ORDER BY 2
//   - иначе любое выражение по строке таблицы
func sortRows(req *QLSelect, names []string, rows []selectedRow) error {
	keys := make([][]table.Value, len(rows))
	for i, row := range rows {
		for _, item := range req.OrderBy {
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
		for k, item := range req.OrderBy {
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

// INSERT

func execInsert(req *QLInsert, tx *table.DBTX) (*QLResult, error) {
	tdef, err := mustTable(tx, req.Table)
	if err != nil {
		return nil, err
	}
	names := req.Names
	if names == nil {
		names = tdef.Cols
	}
	pk := tdef.Indexes[0]
	// конфликт у нас бывает только по pk, другие уникальные индексы не умеем
	if req.ConflictCols != nil && !sameColumns(req.ConflictCols, pk) {
		return nil, errors.New("there is no unique constraint matching the ON CONFLICT specification")
	}
	for _, name := range req.SetNames {
		if slices.Contains(pk, name) {
			return nil, fmt.Errorf("cannot update primary key column %q", name)
		}
	}

	count := 0
	for _, row := range req.Values {
		if len(row) != len(names) {
			return nil, errors.New("INSERT has more expressions than target columns")
		}
		vals, err := evalAll(table.Record{}, row)
		if err != nil {
			return nil, err
		}
		rec := table.Record{Cols: names, Vals: vals}
		inserted, err := tx.Insert(req.Table, rec)
		if err != nil {
			return nil, err
		}
		if inserted {
			count++
			continue
		}
		switch req.OnConflict {
		case CONFLICT_ERROR:
			return nil, fmt.Errorf("duplicate key value violates unique constraint %q", req.Table+"_pkey")
		case CONFLICT_NOTHING:
			continue
		case CONFLICT_UPDATE:
			if err := upsertRow(req, tx, tdef, rec); err != nil {
				return nil, err
			}
			count++
		}
	}
	return &QLResult{Tag: fmt.Sprintf("INSERT 0 %d", count), Count: count}, nil
}

func sameColumns(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// ON CONFLICT DO UPDATE, в SET видно старую строку как есть и новую как excluded.col
func upsertRow(req *QLInsert, tx *table.DBTX, tdef *table.TableDef, rec table.Record) error {
	existing := table.Record{}
	for _, col := range tdef.Indexes[0] {
		existing.Cols = append(existing.Cols, col)
		existing.Vals = append(existing.Vals, *rec.Get(col))
	}
	ok, err := tx.Get(req.Table, &existing)
	if err != nil {
		return err
	}
	assert(ok) // Insert только что сказал что строка есть
	env := table.Record{Cols: slices.Clone(existing.Cols), Vals: slices.Clone(existing.Vals)}
	for i, col := range rec.Cols {
		env.Cols = append(env.Cols, "excluded."+col)
		env.Vals = append(env.Vals, rec.Vals[i])
	}
	vals, err := evalAll(env, req.SetValues)
	if err != nil {
		return err
	}
	return setColumns(tx, req.Table, existing, req.SetNames, vals)
}

// поменять колонки names в строке row и записать
func setColumns(tx *table.DBTX, tableName string, row table.Record, names []string, vals []table.Value) error {
	newRow := table.Record{Cols: row.Cols, Vals: slices.Clone(row.Vals)}
	for i, name := range names {
		idx := slices.Index(newRow.Cols, name)
		if idx < 0 {
			return fmt.Errorf("column %q does not exist", name)
		}
		newRow.Vals[idx] = vals[i]
	}
	_, err := tx.Update(tableName, newRow)
	return err
}

// UPDATE и DELETE
// сначала собираем строки, потом меняем, а то наступим на свои же изменения
// UPDATE t SET age = age + 1 WHERE age > 10 по индексу age крутился бы до охуения

func collectWhere(tx *table.DBTX, tdef *table.TableDef, where QLNode) ([]table.Record, error) {
	var rows []table.Record
	err := scanWhere(tx, tdef, where, func(rec table.Record) (bool, error) {
		rows = append(rows, rec)
		return true, nil
	})
	return rows, err
}

func execUpdate(req *QLUpdate, tx *table.DBTX) (*QLResult, error) {
	tdef, err := mustTable(tx, req.Table)
	if err != nil {
		return nil, err
	}
	for _, name := range req.Names {
		if slices.Contains(tdef.Indexes[0], name) {
			return nil, fmt.Errorf("cannot update primary key column %q", name)
		}
	}
	rows, err := collectWhere(tx, tdef, req.Where)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		vals, err := evalAll(row, req.Values)
		if err != nil {
			return nil, err
		}
		if err := setColumns(tx, req.Table, row, req.Names, vals); err != nil {
			return nil, err
		}
	}
	// как в postgres считаем все найденные строки, даже если значение не поменялось
	return &QLResult{Tag: fmt.Sprintf("UPDATE %d", len(rows)), Count: len(rows)}, nil
}

func execDelete(req *QLDelete, tx *table.DBTX) (*QLResult, error) {
	tdef, err := mustTable(tx, req.Table)
	if err != nil {
		return nil, err
	}
	rows, err := collectWhere(tx, tdef, req.Where)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		pk := table.Record{Cols: row.Cols[:tdef.PKeys()], Vals: row.Vals[:tdef.PKeys()]}
		if _, err := tx.Delete(req.Table, pk); err != nil {
			return nil, err
		}
	}
	return &QLResult{Tag: fmt.Sprintf("DELETE %d", len(rows)), Count: len(rows)}, nil
}

// выполнить один оператор внутри открытой транзакции
func execStmt(tx *table.DBTX, stmt any) (*QLResult, error) {
	switch req := stmt.(type) {
	case *QLSelect:
		return execSelect(req, tx)
	case *QLInsert:
		return execInsert(req, tx)
	case *QLUpdate:
		return execUpdate(req, tx)
	case *QLDelete:
		return execDelete(req, tx)
	case *QLCreateTable:
		if err := tx.TableNew(&req.Def); err != nil {
			return nil, err
		}
		return &QLResult{Tag: "CREATE TABLE"}, nil
	case *QLCreateIndex:
		if err := tx.IndexNew(req.Table, req.Cols, false); err != nil {
			return nil, err
		}
		return &QLResult{Tag: "CREATE INDEX"}, nil
	case *QLBegin, *QLCommit, *QLRollback:
		return nil, errors.New("BEGIN/COMMIT/ROLLBACK only work in a Session")
	}
	panic("unreachable")
}

func ExecTX(tx *table.DBTX, sql string) (*QLResult, error) {
	stmt, err := ParseStmt(sql)
	if err != nil {
		return nil, err
	}
	return execStmt(tx, stmt)
}

// один запрос = одна транзакция, ошибка посередине откатывает все
// (insert на 10 строк где 7-я кривая не оставит первые 6)
func Exec(db *table.DB, sql string) (*QLResult, error) {
	stmt, err := ParseStmt(sql)
	if err != nil {
		return nil, err
	}
	return execAutocommit(db, stmt)
}

// запрос в своей транзакции
// если внутри что то паникнуло, транзакцию все равно закрываем, иначе она вечно висит в ongoing
// и free list больше не отдает страницы, панику кидаем дальше, пусть наверху решают
func execAutocommit(db *table.DB, stmt any) (res *QLResult, err error) {
	var tx table.DBTX
	db.Begin(&tx)
	done := false
	defer func() {
		if !done {
			db.Abort(&tx)
		}
	}()
	res, err = execStmt(&tx, stmt)
	done = true
	if err != nil {
		db.Abort(&tx)
		return nil, err
	}
	if err := db.Commit(&tx); err != nil {
		return nil, err
	}
	return res, nil
}

// Session это одно подключение, как в psql
// без BEGIN каждый запрос сам себе транзакция,
// после BEGIN все до COMMIT/ROLLBACK идет в одну
// если внутри что то упало, транзакция сломана и дальше только ROLLBACK (как в postgres)
type Session struct {
	db     *table.DB
	tx     *table.DBTX
	failed bool
}

func NewSession(db *table.DB) *Session {
	return &Session{db: db}
}

func (s *Session) InTransaction() bool {
	return s.tx != nil
}

func (s *Session) Exec(sql string) (*QLResult, error) {
	stmt, err := ParseStmt(sql)
	if err != nil {
		if s.tx != nil {
			s.failed = true
		}
		return nil, err
	}
	switch stmt.(type) {
	case *QLBegin:
		if s.tx != nil {
			return nil, errors.New("there is already a transaction in progress")
		}
		s.tx = &table.DBTX{}
		s.failed = false
		s.db.Begin(s.tx)
		return &QLResult{Tag: "BEGIN"}, nil
	case *QLCommit:
		if s.tx == nil {
			return nil, errors.New("there is no transaction in progress")
		}
		tx, failed := s.tx, s.failed
		s.tx = nil
		if failed {
			s.db.Abort(tx)
			return &QLResult{Tag: "ROLLBACK"}, nil
		}
		if err := s.db.Commit(tx); err != nil {
			return nil, err
		}
		return &QLResult{Tag: "COMMIT"}, nil
	case *QLRollback:
		if s.tx == nil {
			return nil, errors.New("there is no transaction in progress")
		}
		s.db.Abort(s.tx)
		s.tx = nil
		return &QLResult{Tag: "ROLLBACK"}, nil
	}

	if s.tx == nil {
		return execAutocommit(s.db, stmt)
	}
	if s.failed {
		return nil, errors.New("current transaction is aborted, commands ignored until end of transaction block")
	}
	// паника посреди BEGIN ... тоже не должна оставить висящую транзакцию
	defer func() {
		if r := recover(); r != nil {
			s.db.Abort(s.tx)
			s.tx = nil
			panic(r)
		}
	}()
	res, err := execStmt(s.tx, stmt)
	if err != nil {
		s.failed = true
		return nil, err
	}
	return res, nil
}

// закрыть сессию, незакоммиченное откатывается
func (s *Session) Close() {
	if s.tx != nil {
		s.db.Abort(s.tx)
		s.tx = nil
	}
}

func assert(cond bool) {
	if !cond {
		panic("assertion failure")
	}
}

package ql

import (
	"errors"
	"fmt"
	"slices"

	"github.com/Yogksai/gitDB/btree"
	"github.com/Yogksai/gitDB/table"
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
	sc := planScan(tdef, tdef.Name, where, table.Record{})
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
	// ON CONFLICT (cols) должно совпасть с pk или с каким то UNIQUE
	if req.ConflictCols != nil && conflictIndex(tdef, req.ConflictCols) < 0 {
		return nil, errors.New("there is no unique or exclusion constraint matching the ON CONFLICT specification")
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
		var uniqueErr *table.UniqueError
		switch {
		case inserted:
			count++
			continue
		case err == nil: // дубль pk
			uniqueErr = &table.UniqueError{Table: req.Table, Cols: pk}
		case !errors.As(err, &uniqueErr):
			return nil, err // внешний ключ, тип и прочее, ON CONFLICT это не лечит
		}
		// конфликт по uniqueErr.Cols, ON CONFLICT (x) ловит только конфликт по x
		if req.OnConflict == CONFLICT_ERROR || (req.ConflictCols != nil && !sameColumns(req.ConflictCols, uniqueErr.Cols)) {
			if err == nil {
				return nil, fmt.Errorf("duplicate key value violates unique constraint %q", req.Table+"_pkey")
			}
			return nil, err
		}
		if req.OnConflict == CONFLICT_NOTHING {
			continue
		}
		if err := upsertRow(req, tx, tdef, rec, uniqueErr.Cols); err != nil {
			return nil, err
		}
		count++
	}
	return &QLResult{Tag: fmt.Sprintf("INSERT 0 %d", count), Count: count}, nil
}

func sameColumns(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// какой индекс уникален ровно по этим колонкам, -1 если никакой
func conflictIndex(tdef *table.TableDef, cols []string) int {
	for i, index := range tdef.Indexes {
		uniqueLen := tdef.UniqueLen(i)
		if uniqueLen > 0 && sameColumns(index[:uniqueLen], cols) {
			return i
		}
	}
	return -1
}

// ON CONFLICT DO UPDATE, в SET видно старую строку как есть и новую как excluded.col
// старую строку ищем по колонкам на которых случился конфликт (pk или unique)
func upsertRow(req *QLInsert, tx *table.DBTX, tdef *table.TableDef, rec table.Record, cols []string) error {
	key := table.Record{}
	for _, col := range tdef.Indexes[conflictIndex(tdef, cols)][:len(cols)] {
		key.Cols = append(key.Cols, col)
		key.Vals = append(key.Vals, *rec.Get(col))
	}
	sc := table.Scanner{Cmp1: btree.CMP_GE, Key1: key, Cmp2: btree.CMP_LE, Key2: key}
	if err := tx.Scan(req.Table, &sc); err != nil {
		return err
	}
	assert(sc.Valid()) // Insert только что сказал что строка есть
	var existing table.Record
	if err := sc.Deref(&existing); err != nil {
		return err
	}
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

// DROP TABLE a, b падает целиком если хоть одной нет, IF EXISTS таких просто пропускает
// порядок важен, сначала дети потом родители, как в postgres без CASCADE
func execDropTable(req *QLDropTable, tx *table.DBTX) (*QLResult, error) {
	for _, name := range req.Tables {
		if table.GetTableDef(tx, name) == nil {
			if req.IfExists {
				continue
			}
			return nil, fmt.Errorf("table %q does not exist", name)
		}
		if err := tx.TableDrop(name); err != nil {
			return nil, err
		}
	}
	return &QLResult{Tag: "DROP TABLE"}, nil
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
		if err := tx.IndexNew(req.Table, req.Cols, req.Unique); err != nil {
			return nil, err
		}
		return &QLResult{Tag: "CREATE INDEX"}, nil
	case *QLDropTable:
		return execDropTable(req, tx)
	case *QLExplain:
		return execExplain(req, tx)
	case *QLVacuum:
		return nil, errors.New("VACUUM cannot run inside a transaction block")
	case *QLSet:
		return nil, errors.New("SET cannot run inside a transaction block, the setting is saved in the database")
	case *QLShow:
		return nil, errors.New("SHOW needs the database, not a transaction")
	case *QLCreateBranch, *QLDropBranch, *QLMergeBranch:
		return nil, errors.New("CREATE/DROP/MERGE BRANCH cannot run inside a transaction block")
	case *QLCall:
		return nil, fmt.Errorf("CALL %s cannot run inside a transaction block, COMMIT or ROLLBACK first", req.Name)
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
	if hasAsOf(stmt) {
		return nil, errors.New("AS OF needs its own read-only transaction, use Exec or Session")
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
	if res, handled, err := execOutsideTX(db, stmt); handled {
		return res, err
	}
	return execAutocommit(db, stmt, sql)
}

// то что живет вне обычной транзакции, false значит это обычный запрос
func execOutsideTX(db *table.DB, stmt any) (*QLResult, bool, error) {
	switch req := stmt.(type) {
	case *QLVacuum:
		res, err := execVacuum(db)
		return res, true, err
	case *QLSet:
		res, err := execSet(db, req)
		return res, true, err
	case *QLCreateBranch:
		return &QLResult{Tag: "CREATE BRANCH"}, true, db.CreateBranch(req.Name)
	case *QLMergeBranch:
		res, err := db.Merge(req.Name)
		if err != nil {
			return nil, true, err
		}
		return &QLResult{Tag: "MERGE " + res.String()}, true, nil
	case *QLDropBranch:
		if req.IfExists && !db.HasBranch(req.Name) {
			return &QLResult{Tag: "DROP BRANCH"}, true, nil
		}
		return &QLResult{Tag: "DROP BRANCH"}, true, db.DropBranch(req.Name)
	case *QLCall:
		res, err := execCall(db, req)
		return res, true, err
	}
	return execReadOnly(db, stmt)
}

// SHOW и AS OF открытую транзакцию сессии не трогают, работают и внутри BEGIN
func execReadOnly(db *table.DB, stmt any) (*QLResult, bool, error) {
	if req, ok := stmt.(*QLShow); ok {
		res, err := execShow(db, req)
		return res, true, err
	}
	commit, ok, err := asOfCommit(db, stmt)
	if err != nil || !ok {
		return nil, ok || err != nil, err
	}
	res, err := execAsOf(db, commit, stmt)
	return res, true, err
}

// AS OF

var errDifferentAsOf = errors.New("different AS OF in one query are not supported yet, every table must read the same commit")

func hasAsOf(stmt any) bool {
	if explain, ok := stmt.(*QLExplain); ok {
		stmt = explain.Stmt
	}
	sel, ok := stmt.(*QLSelect)
	return ok && slices.ContainsFunc(sel.From, func(item QLFrom) bool { return item.AsOf != nil })
}

// коммит на весь запрос, false если AS OF нет
// разные версии в одном запросе пока нельзя, нужны два снимка сразу (будет в diff)
// таблица без AS OF рядом с таблицей с AS OF это тоже разные версии (текущая и старая)
func asOfCommit(db *table.DB, stmt any) (int64, bool, error) {
	if !hasAsOf(stmt) {
		return 0, false, nil
	}
	if explain, ok := stmt.(*QLExplain); ok {
		stmt = explain.Stmt
	}
	commit := int64(-1)
	for _, item := range stmt.(*QLSelect).From {
		if isVirtual(item) {
			continue // считается из базы, от версии не зависит
		}
		if item.AsOf == nil {
			return 0, false, errDifferentAsOf
		}
		id := item.AsOf.Commit
		if item.AsOf.Hash != "" {
			var err error
			if id, err = db.ResolveCommit(item.AsOf.Hash); err != nil {
				return 0, false, err
			}
		}
		if commit >= 0 && id != commit {
			return 0, false, errDifferentAsOf
		}
		commit = id
	}
	return commit, true, nil
}

// запрос на снимке, транзакция только на чтение, коммитить нечего
func execAsOf(db *table.DB, commit int64, stmt any) (*QLResult, error) {
	var tx table.DBTX
	if err := db.BeginAt(&tx, commit); err != nil {
		return nil, err
	}
	defer db.Abort(&tx)
	return execStmt(&tx, stmt)
}

// SET и SHOW: окно снимков и текущая ветка
// SET gitdb.branch = 'test' это checkout, ветка одна на всю базу, переключает всех кто к ней подключен

const KEEP_SETTING = "gitdb.keep_commits"
const BRANCH_SETTING = "gitdb.branch"
const MODE_SETTING = "gitdb.commit_mode"

func checkSetting(name string) error {
	if name != KEEP_SETTING && name != BRANCH_SETTING && name != MODE_SETTING {
		return fmt.Errorf("unrecognized configuration parameter %q", name)
	}
	return nil
}

func execSet(db *table.DB, req *QLSet) (*QLResult, error) {
	if err := checkSetting(req.Name); err != nil {
		return nil, err
	}
	if req.Name == BRANCH_SETTING {
		if err := db.Checkout(req.Value); err != nil {
			return nil, err
		}
		return &QLResult{Tag: "SET"}, nil
	}
	if req.Name == MODE_SETTING {
		return &QLResult{Tag: "SET"}, db.SetCommitMode(req.Value)
	}
	keep, err := table.ParseKeep(req.Value)
	if err != nil {
		return nil, err
	}
	if err := db.SetKeepCommits(keep); err != nil {
		return nil, err
	}
	return &QLResult{Tag: "SET"}, nil
}

func execShow(db *table.DB, req *QLShow) (*QLResult, error) {
	if err := checkSetting(req.Name); err != nil {
		return nil, err
	}
	value := db.CurrentBranch()
	if req.Name == MODE_SETTING {
		value = db.CommitMode()
	}
	if req.Name == KEEP_SETTING {
		keep, err := db.KeepCommits()
		if err != nil {
			return nil, err
		}
		value = table.FormatKeep(keep)
	}
	row := []table.Value{{Type: table.TYPE_BYTES, Str: []byte(value)}}
	return &QLResult{Tag: "SHOW", Names: []string{req.Name}, Rows: [][]table.Value{row}, Count: 1}, nil
}

// VACUUM живет вне транзакций, своя же открытая транзакция ему бы и помешала
func execVacuum(db *table.DB) (*QLResult, error) {
	stats, err := db.Vacuum()
	if err != nil {
		return nil, err
	}
	size := func(pages uint64) string {
		return fmt.Sprintf("%.1f MB", float64(pages*btree.BTREE_PAGE_SIZE)/1e6) // как ls и finder, не мебибайты
	}
	return &QLResult{Tag: fmt.Sprintf("VACUUM %s -> %s", size(stats.PagesBefore), size(stats.PagesAfter))}, nil
}

// запрос в своей транзакции
// если внутри что то паникнуло, транзакцию все равно закрываем, иначе она вечно висит в ongoing
// и free list больше не отдает страницы, панику кидаем дальше, пусть наверху решают
// sql идет в сообщение коммита в gitdb_log
func execAutocommit(db *table.DB, stmt any, sql string) (res *QLResult, err error) {
	var tx table.DBTX
	db.Begin(&tx)
	tx.AddMessage(sql)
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
		if res, handled, err := execOutsideTX(s.db, stmt); handled {
			return res, err
		}
		return execAutocommit(s.db, stmt, sql)
	}
	if s.failed {
		return nil, errors.New("current transaction is aborted, commands ignored until end of transaction block")
	}
	if res, handled, err := execReadOnly(s.db, stmt); handled {
		if err != nil {
			s.failed = true // как любая ошибка внутри BEGIN
		}
		return res, err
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
	// сообщение коммита это все запросы блока, select там только мусор
	if _, isSelect := stmt.(*QLSelect); !isSelect {
		s.tx.AddMessage(sql)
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

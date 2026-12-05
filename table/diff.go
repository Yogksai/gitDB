package table

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Yogksai/gitDB/btree"
	"github.com/Yogksai/gitDB/kv"
)

// Diff таблицы между двумя версиями
//
// версия это коммит (id или hash) или ветка (ее голова)
// сравниваем только строки по primary key, индексы это производное от строк
// сам обход в btree/diff.go: одинаковые номера страниц у двух версий значат одинаковое поддерево,
// их не читаем, так diff стоит столько сколько изменений, а не сколько строк в таблице
//
// NULL у нас нет, поэтому поменянная строка это две строки, before и after,
// а не одна с колонками from_x / to_x как в dolt (у добавленной from_x было бы нечем заполнить)

// Ref откуда читать: коммит, hash или ветка
type Ref struct {
	Commit int64
	Name   string // ветка или hash
}

func (ref Ref) String() string {
	if ref.Name != "" {
		return fmt.Sprintf("'%s'", ref.Name)
	}
	return fmt.Sprint(ref.Commit)
}

// HEAD последний коммит текущей ветки, как в git
const REF_HEAD = "HEAD"

// транзакция только на чтение на этой версии
// строка это HEAD, потом ветка (точное имя), потом начало hash
func (db *DB) beginRef(tx *DBTX, ref Ref) error {
	if ref.Name == "" {
		return db.BeginAt(tx, ref.Commit)
	}
	if strings.EqualFold(ref.Name, REF_HEAD) {
		head, err := db.HeadCommit()
		if err != nil {
			return err
		}
		if head == 0 {
			return errors.New("HEAD: the current branch has no commits yet")
		}
		return db.BeginAt(tx, head)
	}
	if db.HasBranch(ref.Name) {
		return db.BeginBranch(tx, ref.Name)
	}
	id, err := db.ResolveCommit(ref.Name)
	if err != nil {
		return fmt.Errorf("%q is not a branch, and %w", ref.Name, err)
	}
	return db.BeginAt(tx, id)
}

const (
	DIFF_ADDED   = "added"
	DIFF_REMOVED = "removed"
	DIFF_BEFORE  = "before" // поменянная строка, как была
	DIFF_AFTER   = "after"  // и как стала
)

type DiffRow struct {
	Kind string
	Vals []Value // по колонкам таблицы
}

// DiffTable строки таблицы которые отличаются между from и to, по порядку pk
// все строки diff лежат в памяти, на diff в миллион строк это много (см TRADEOFFS)
func (db *DB) DiffTable(name string, from, to Ref) (*TableDef, []DiffRow, error) {
	var txFrom, txTo DBTX
	if err := db.beginRef(&txFrom, from); err != nil {
		return nil, nil, err
	}
	defer db.Abort(&txFrom)
	if err := db.beginRef(&txTo, to); err != nil {
		return nil, nil, err
	}
	defer db.Abort(&txTo)
	diff, err := diffTX(&txFrom, &txTo, name, -1)
	if err != nil {
		return nil, nil, err
	}
	if diff.Def == nil {
		return nil, nil, fmt.Errorf("table %q exists in neither %s nor %s", name, from, to)
	}
	if diff.Err != "" {
		return nil, nil, fmt.Errorf("table %q %s between %s and %s, diff is not supported", name, diff.Err, from, to)
	}
	return diff.Def, diff.Rows, nil
}

const (
	TABLE_ADDED   = "added"
	TABLE_REMOVED = "removed"
	TABLE_CHANGED = "changed"
)

// TableDiff что стало с одной таблицей между двумя версиями
type TableDiff struct {
	Name   string
	Status string    // added, removed, changed
	Def    *TableDef // колонки, у удаленной из старой версии
	Rows   []DiffRow // по порядку pk, не больше limit
	Total  int       // сколько строк diff всего, может быть больше len(Rows)
	Err    string    // колонки поменялись, строки не сравнить
	// сколько ключей добавили, удалили, поменяли (поменянный это пара before/after)
	Added, Removed, Changed int
	IndexChanges            []string // create index (year), drop index (при откате), строк от этого не меняется
}

// diff одной таблицы, from nil значит пустая база (до первого коммита)
// limit сколько строк держать в памяти, -1 все; дальше только считаем, обход все равно дешевый
func diffTX(txFrom, txTo *DBTX, name string, limit int) (TableDiff, error) {
	diff := TableDiff{Name: name, Status: TABLE_CHANGED}
	var tdefFrom *TableDef
	if txFrom != nil {
		tdefFrom = GetTableDef(txFrom, name)
	}
	tdefTo := GetTableDef(txTo, name)
	diff.Def = tdefTo
	switch {
	case tdefFrom == nil && tdefTo == nil:
		return diff, nil
	case tdefFrom == nil:
		diff.Status = TABLE_ADDED
	case tdefTo == nil:
		diff.Status, diff.Def = TABLE_REMOVED, tdefFrom
	case !slices.Equal(tdefFrom.Cols, tdefTo.Cols) || !slices.Equal(tdefFrom.Types, tdefTo.Types):
		diff.Err = "has different columns"
		return diff, nil
	default:
		diff.IndexChanges = indexChanges(tdefFrom, tdefTo)
	}
	tdef := diff.Def
	if isSystemTable(tdef) && tdef != TDEF_COMMIT {
		return diff, fmt.Errorf("cannot diff system table %s", name)
	}

	// таблицы нет на одной стороне, там пустой диапазон: префикс которого нет ни у одного ключа
	prefix := func(tdef *TableDef) []byte {
		if tdef == nil {
			return []byte{0xff, 0xff, 0xff, 0xff, 0xff}
		}
		return encodeKey(nil, tdef.Prefixes[0], nil)
	}
	decode := func(key, val []byte) []Value {
		vals := make([]Value, len(tdef.Cols))
		for i := range vals {
			vals[i].Type = tdef.Types[i]
		}
		decodeKey(key, vals[:tdef.PKeys()])
		rest := decodeValues(val, vals[tdef.PKeys():])
		assert(len(rest) == 0)
		return vals
	}
	add := func(kind string, key, val []byte) {
		diff.Total++
		if limit < 0 || len(diff.Rows) < limit {
			diff.Rows = append(diff.Rows, DiffRow{kind, decode(key, val)})
		}
	}
	from := &txTo.kv // пустой базы нет, берем то же дерево с префиксом которого нет
	if txFrom != nil {
		from = &txFrom.kv
	}
	_, err := kv.DiffTX(from, &txTo.kv, prefix(tdefFrom), prefix(tdefTo), func(key, oldVal, newVal []byte) error {
		switch {
		case oldVal == nil:
			diff.Added++
			add(DIFF_ADDED, key, newVal)
		case newVal == nil:
			diff.Removed++
			add(DIFF_REMOVED, key, oldVal)
		default:
			diff.Changed++
			add(DIFF_BEFORE, key, oldVal)
			add(DIFF_AFTER, key, newVal)
		}
		return nil
	})
	return diff, err
}

// пользовательские таблицы версии по имени
func tableNames(tx *DBTX) ([]string, error) {
	var names []string
	sc := Scanner{Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE}
	if err := dbScan(tx, TDEF_TABLE, &sc); err != nil {
		return nil, err
	}
	for ; sc.Valid(); sc.Next() {
		var rec Record
		if err := sc.Deref(&rec); err != nil {
			return nil, err
		}
		names = append(names, string(rec.Get("name").Str))
	}
	return names, nil
}

// CommitDiff что поменял коммит: каждая пользовательская таблица, которую он тронул,
// сравнивается с родителем. до каждой таблицы diff дешевый, одинаковые страницы не читаются
// нужны снимки и коммита и родителя (окно keep_commits)
func (db *DB) CommitDiff(id int64, limit int) (Record, []TableDiff, error) {
	var txTo DBTX
	if err := db.BeginAt(&txTo, id); err != nil {
		return Record{}, nil, err
	}
	defer db.Abort(&txTo)
	commit := (&Record{}).AddInt64("id", id)
	if ok, err := dbGet(&txTo, TDEF_COMMIT, commit); err != nil || !ok {
		return Record{}, nil, fmt.Errorf("commit %d is not in gitdb_log of its own version: %v", id, err)
	}
	var txFrom *DBTX
	if parent := commit.Get("parent").I64; parent > 0 {
		txFrom = &DBTX{}
		if err := db.BeginAt(txFrom, parent); err != nil {
			return *commit, nil, fmt.Errorf("parent commit %d: %w", parent, err)
		}
		defer db.Abort(txFrom)
	}

	tables, err := diffAll(txFrom, &txTo, limit, false)
	return *commit, tables, err
}

// CommitLog журнал ветки с конца, не больше limit
func (db *DB) CommitLog(branch string, limit int) ([]Record, error) {
	var tx DBTX
	if err := db.BeginBranch(&tx, branch); err != nil {
		return nil, err
	}
	defer db.Abort(&tx)
	sc := Scanner{Cmp1: btree.CMP_LE, Cmp2: btree.CMP_GE} // с конца
	if err := dbScan(&tx, TDEF_COMMIT, &sc); err != nil {
		return nil, err
	}
	var log []Record
	for ; sc.Valid() && len(log) < limit; sc.Next() {
		var rec Record
		if err := sc.Deref(&rec); err != nil {
			return nil, err
		}
		log = append(log, rec)
	}
	return log, nil
}

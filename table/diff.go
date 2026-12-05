package table

import (
	"fmt"
	"slices"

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

// транзакция только на чтение на этой версии
// строка это сначала ветка (точное имя), потом начало hash
func (db *DB) beginRef(tx *DBTX, ref Ref) error {
	if ref.Name == "" {
		return db.BeginAt(tx, ref.Commit)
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
// все строки diff лежат в памяти, на diff в миллион строк это много (см PROBLEMS)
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

	tdefFrom, tdefTo := GetTableDef(&txFrom, name), GetTableDef(&txTo, name)
	tdef := tdefTo
	switch {
	case tdefFrom == nil && tdefTo == nil:
		return nil, nil, fmt.Errorf("table %q exists in neither %s nor %s", name, from, to)
	case tdefTo == nil:
		tdef = tdefFrom
	case tdefFrom != nil && (!slices.Equal(tdefFrom.Cols, tdefTo.Cols) || !slices.Equal(tdefFrom.Types, tdefTo.Types)):
		return nil, nil, fmt.Errorf("table %q has different columns in %s and %s, diff is not supported", name, from, to)
	}
	if isSystemTable(tdef) && tdef != TDEF_COMMIT {
		return nil, nil, fmt.Errorf("cannot diff system table %s", name)
	}

	// таблицы нет на одной стороне, там пустой диапазон: префикс которого нет ни у одного ключа
	prefix := func(tdef *TableDef) []byte {
		if tdef == nil {
			return []byte{0xff, 0xff, 0xff, 0xff, 0xff}
		}
		return encodeKey(nil, tdef.Prefixes[0], nil)
	}
	var rows []DiffRow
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
	_, err := kv.DiffTX(&txFrom.kv, &txTo.kv, prefix(tdefFrom), prefix(tdefTo), func(key, oldVal, newVal []byte) error {
		switch {
		case oldVal == nil:
			rows = append(rows, DiffRow{DIFF_ADDED, decode(key, newVal)})
		case newVal == nil:
			rows = append(rows, DiffRow{DIFF_REMOVED, decode(key, oldVal)})
		default:
			rows = append(rows, DiffRow{DIFF_BEFORE, decode(key, oldVal)}, DiffRow{DIFF_AFTER, decode(key, newVal)})
		}
		return nil
	})
	return tdef, rows, err
}

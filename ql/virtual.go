package ql

import (
	"fmt"
	"slices"
	"strings"

	"github.com/Yogksai/gitDB/table"
)

// Виртуальные таблицы, строки считает сама база, а не читаем из дерева
//
//	SELECT * FROM gitdb_branches                    ветки
//	SELECT * FROM gitdb_diff('books', 2, 5)         что поменялось в books между коммитами 2 и 5
//	SELECT * FROM gitdb_diff('books', 'main', 'test')  или между головами веток, или по hash
//	SELECT * FROM gitdb_diff('books', 2)            от 2 до рабочей копии текущей ветки
//	SELECT * FROM gitdb_diff('books', 'HEAD')       что не закоммичено в books, HEAD это последний коммит
//	SELECT * FROM gitdb_status                      что не закоммичено, по таблицам
//
// строки считаются целиком в память один раз, дальше select обходит их как обычную таблицу,
// так что WHERE, ORDER BY, LIMIT, JOIN работают как всегда. индексов нет, WHERE проверяется на каждой

const (
	VIRTUAL_BRANCHES = "gitdb_branches"
	VIRTUAL_DIFF     = "gitdb_diff"
	VIRTUAL_STATUS   = "gitdb_status"
	DIFF_TYPE_COL    = "diff_type"
)

func isVirtual(from QLFrom) bool {
	return from.Call || from.Table == VIRTUAL_BRANCHES || from.Table == VIRTUAL_STATUS
}

func virtualTable(tx *table.DBTX, from QLFrom) (*table.TableDef, []table.Record, error) {
	switch {
	case from.Table == VIRTUAL_BRANCHES && !from.Call:
		return branchesTable(tx.DB())
	case from.Table == VIRTUAL_STATUS && !from.Call:
		return statusTable(tx.DB())
	case from.Table == VIRTUAL_DIFF && from.Call:
		return diffTable(tx.DB(), from.Args)
	case from.Call:
		return nil, nil, fmt.Errorf("unknown table function %s(), there is only %s('table', from, to)", from.Table, VIRTUAL_DIFF)
	}
	panic("unreachable")
}

func callText(from QLFrom) string {
	var args []string
	for _, arg := range from.Args {
		if arg.Type == table.TYPE_INT64 {
			args = append(args, fmt.Sprint(arg.I64))
		} else {
			args = append(args, fmt.Sprintf("'%s'", arg.Str))
		}
	}
	return from.Table + "(" + strings.Join(args, ", ") + ")"
}

func str(s string) table.Value {
	return table.Value{Type: table.TYPE_BYTES, Str: []byte(s)}
}

func i64(n int64) table.Value {
	return table.Value{Type: table.TYPE_INT64, I64: n}
}

var TDEF_BRANCHES = &table.TableDef{
	Name:  VIRTUAL_BRANCHES,
	Cols:  []string{"name", "current", "head", "fork"},
	Types: []uint32{table.TYPE_BYTES, table.TYPE_INT64, table.TYPE_INT64, table.TYPE_INT64},
}

// current 1 у текущей, head последний коммит ветки, fork точка ответвления (0 у исходной)
func branchesTable(db *table.DB) (*table.TableDef, []table.Record, error) {
	list, err := db.Branches()
	if err != nil {
		return nil, nil, err
	}
	var rows []table.Record
	for _, branch := range list {
		current := int64(0)
		if branch.Current {
			current = 1
		}
		rows = append(rows, table.Record{
			Cols: TDEF_BRANCHES.Cols,
			Vals: []table.Value{str(branch.Name), i64(current), i64(branch.Head), i64(branch.Fork)},
		})
	}
	return TDEF_BRANCHES, rows, nil
}

var TDEF_STATUS = &table.TableDef{
	Name:  VIRTUAL_STATUS,
	Cols:  []string{"table_name", "status", "rows_added", "rows_changed", "rows_removed", "schema"},
	Types: []uint32{table.TYPE_BYTES, table.TYPE_BYTES, table.TYPE_INT64, table.TYPE_INT64, table.TYPE_INT64, table.TYPE_BYTES},
}

// status: added (таблицу создали), removed (удалили), changed; schema: новые индексы
func statusTable(db *table.DB) (*table.TableDef, []table.Record, error) {
	diffs, err := db.Status(0)
	if err != nil {
		return nil, nil, err
	}
	var rows []table.Record
	for _, diff := range diffs {
		rows = append(rows, table.Record{Cols: TDEF_STATUS.Cols, Vals: []table.Value{
			str(diff.Name), str(diff.Status), i64(int64(diff.Added)), i64(int64(diff.Changed)), i64(int64(diff.Removed)),
			str(strings.Join(diff.IndexChanges, ", ")),
		}})
	}
	return TDEF_STATUS, rows, nil
}

func diffRef(arg table.Value) table.Ref {
	if arg.Type == table.TYPE_INT64 {
		return table.Ref{Commit: arg.I64}
	}
	return table.Ref{Name: string(arg.Str)}
}

// колонки: diff_type, потом все колонки таблицы
func diffTable(db *table.DB, args []table.Value) (*table.TableDef, []table.Record, error) {
	usage := fmt.Errorf("usage: %s('table', from, to), from and to are a commit id, a hash or a branch", VIRTUAL_DIFF)
	if len(args) < 2 || len(args) > 3 || args[0].Type != table.TYPE_BYTES {
		return nil, nil, usage
	}
	from := diffRef(args[1])
	to := table.Ref{Name: db.CurrentBranch()}
	if len(args) == 3 {
		to = diffRef(args[2])
	}
	src, diff, err := db.DiffTable(string(args[0].Str), from, to)
	if err != nil {
		return nil, nil, err
	}
	if slices.Contains(src.Cols, DIFF_TYPE_COL) {
		return nil, nil, fmt.Errorf("table %s has its own column %s, diff cannot add it", src.Name, DIFF_TYPE_COL)
	}
	tdef := &table.TableDef{
		Name:  VIRTUAL_DIFF,
		Cols:  append([]string{DIFF_TYPE_COL}, src.Cols...),
		Types: append([]uint32{table.TYPE_BYTES}, src.Types...),
	}
	rows := make([]table.Record, 0, len(diff))
	for _, row := range diff {
		rows = append(rows, table.Record{Cols: tdef.Cols, Vals: append([]table.Value{str(row.Kind)}, row.Vals...)})
	}
	return tdef, rows, nil
}

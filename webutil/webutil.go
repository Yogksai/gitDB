// функции которые нужны только вебу, чтобы не тащить это в table и ql
//   - список таблиц со схемами
//   - страница строк таблицы, только чтение
//   - значения в json так, чтобы браузер их не покорежил
package webutil

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Yogksai/gitDB/btree"
	"github.com/Yogksai/gitDB/table"
)

type Column struct {
	Name       string `json:"name"`
	Type       string `json:"type"` // как в postgres, bigint или text
	PrimaryKey bool   `json:"primary_key"`
}

type Index struct {
	Columns []string `json:"columns"`
	Unique  bool     `json:"unique"`
}

type ForeignKey struct {
	Columns    []string `json:"columns"`
	Table      string   `json:"table"`
	RefColumns []string `json:"ref_columns"`
}

type TableInfo struct {
	Name        string       `json:"name"`
	Columns     []Column     `json:"columns"`
	Indexes     []Index      `json:"indexes"` // только вторичные, pk видно по колонкам
	ForeignKeys []ForeignKey `json:"foreign_keys"`
}

func tableInfo(tdef *table.TableDef) TableInfo {
	info := TableInfo{Name: tdef.Name, Indexes: []Index{}, ForeignKeys: []ForeignKey{}}
	for i, col := range tdef.Cols {
		typeName := "text"
		if tdef.Types[i] == table.TYPE_INT64 {
			typeName = "bigint"
		}
		info.Columns = append(info.Columns, Column{col, typeName, i < tdef.PKeys()})
	}
	// к вторичному индексу в конец приклеен pk (см tableDefCheck), юзеру это не надо
	for i, index := range tdef.Indexes[1:] {
		if uniqueLen := tdef.UniqueLen(i + 1); uniqueLen > 0 {
			info.Indexes = append(info.Indexes, Index{index[:uniqueLen], true})
		} else {
			info.Indexes = append(info.Indexes, Index{trimPkey(index, tdef.Indexes[0]), false})
		}
	}
	for _, fk := range tdef.ForeignKeys {
		info.ForeignKeys = append(info.ForeignKeys, ForeignKey{fk.Cols, fk.Table, fk.RefCols})
	}
	return info
}

func trimPkey(index, pkey []string) []string {
	end := len(index)
	for end > 1 && slices.Contains(pkey, index[end-1]) {
		end--
	}
	return index[:end]
}

// ListTables все таблицы по алфавиту
// схемы лежат в служебной таблице @table, ключ это имя, так что скан уже отсортирован
func ListTables(db *table.DB) ([]TableInfo, error) {
	var tx table.DBTX
	db.Begin(&tx)
	defer db.Abort(&tx) // только читаем, коммитить нечего

	tables := []TableInfo{}
	sc := table.Scanner{Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE}
	if err := tx.Scan("@table", &sc); err != nil {
		return nil, err
	}
	for ; sc.Valid(); sc.Next() {
		var rec table.Record
		if err := sc.Deref(&rec); err != nil {
			return nil, err
		}
		tdef := &table.TableDef{}
		if err := json.Unmarshal(rec.Get("def").Str, tdef); err != nil {
			return nil, fmt.Errorf("broken schema of %q: %w", rec.Get("name").Str, err)
		}
		tables = append(tables, tableInfo(tdef))
	}
	return tables, nil
}

type Page struct {
	Table   TableInfo       `json:"table"`
	Offset  int             `json:"offset"`
	Rows    [][]table.Value `json:"-"`
	HasMore bool            `json:"has_more"`
}

// TableRows строки с offset по pk, максимум limit штук
// читаем limit+1, чтобы знать есть ли следующая страница
// offset просто пропускает строки, на огромных таблицах медленно, но для просмотра сойдет
func TableRows(db *table.DB, name string, offset, limit int) (*Page, error) {
	var tx table.DBTX
	db.Begin(&tx)
	defer db.Abort(&tx)

	tdef := table.GetTableDef(&tx, name)
	if tdef == nil || strings.HasPrefix(name, "@") { // служебные таблицы не показываем
		return nil, ErrNoTable
	}
	page := &Page{Table: tableInfo(tdef), Offset: offset}
	sc := table.Scanner{Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE}
	if err := tx.Scan(name, &sc); err != nil {
		return nil, err
	}
	for skipped := 0; sc.Valid() && skipped < offset; skipped++ {
		sc.Next()
	}
	for ; sc.Valid(); sc.Next() {
		if len(page.Rows) == limit {
			page.HasMore = true
			break
		}
		var rec table.Record
		if err := sc.Deref(&rec); err != nil {
			return nil, err
		}
		page.Rows = append(page.Rows, rec.Vals)
	}
	return page, nil
}

var ErrNoTable = errors.New("table does not exist")

// Cell одно значение для json
// числа строкой, js после 2^53 начинает врать (9007199254740993 превращается в ...992)
// строки которые не utf-8 отдаем hex, иначе json заменит байты на мусор
type Cell struct {
	Type  string `json:"type"` // int, text или hex
	Value string `json:"value"`
}

func EncodeCell(val table.Value) Cell {
	switch {
	case val.Type == table.TYPE_INT64:
		return Cell{"int", fmt.Sprint(val.I64)}
	case utf8.Valid(val.Str):
		return Cell{"text", string(val.Str)}
	default:
		return Cell{"hex", hex.EncodeToString(val.Str)}
	}
}

// EncodeRows не больше limit строк, второе значение true если что то обрезали
func EncodeRows(rows [][]table.Value, limit int) ([][]Cell, bool) {
	out := [][]Cell{}
	for _, row := range rows[:min(len(rows), limit)] {
		cells := make([]Cell, len(row))
		for i, val := range row {
			cells[i] = EncodeCell(val)
		}
		out = append(out, cells)
	}
	return out, len(rows) > limit
}

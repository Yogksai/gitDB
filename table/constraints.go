package table

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Yogksai/gitDB/btree"
)

// UNIQUE и FOREIGN KEY
// формат на диске не меняется, это просто проверки перед записью и пара новых полей в схеме
//
// UNIQUE, индекс остается обычным (колонки + pk), перед вставкой ищем в нем ключи
// с теми же значениями колонок, нашли чужой значит дубль
// FOREIGN KEY, перед вставкой ищем родителя по pk, перед удалением родителя ищем детей по индексу
//
// все проверки ДО записи, иначе ON CONFLICT DO NOTHING пропустит ошибку, а половина строки уже записана
// чтения внутри проверок попадают в tx.reads, так что две параллельные вставки одного значения
// поймает обычная проверка конфликтов транзакций

type ForeignKey struct {
	Cols    []string // колонки в этой таблице
	Table   string   // родитель
	RefCols []string // всегда pk родителя
}

// имена как в postgres, чтобы ошибки выглядели знакомо
func uniqueName(table string, cols []string) string {
	return table + "_" + strings.Join(cols, "_") + "_key"
}

func (fk ForeignKey) name(table string) string {
	return table + "_" + strings.Join(fk.Cols, "_") + "_fkey"
}

type UniqueError struct {
	Table string
	Cols  []string
}

func (err *UniqueError) Error() string {
	return fmt.Sprintf("duplicate key value violates unique constraint %q", uniqueName(err.Table, err.Cols))
}

type ForeignKeyError struct {
	Table  string // где нарушили
	Key    string // имя ограничения
	Parent bool   // true если удаляли родителя, у которого есть дети
	Child  string // таблица детей, если Parent
}

func (err *ForeignKeyError) Error() string {
	if err.Parent {
		return fmt.Sprintf("update or delete on table %q violates foreign key constraint %q on table %q", err.Table, err.Key, err.Child)
	}
	return fmt.Sprintf("insert or update on table %q violates foreign key constraint %q", err.Table, err.Key)
}

// сколько первых колонок индекса i должны быть уникальны, 0 значит обычный индекс
func (tdef *TableDef) UniqueLen(i int) int {
	if i == 0 {
		return len(tdef.Indexes[0]) // pk и так уникален
	}
	if i < len(tdef.UniqueCols) {
		return tdef.UniqueCols[i]
	}
	return 0
}

// перед записью строки values, нет ли такого же значения у другой строки
func checkUnique(tx *DBTX, tdef *TableDef, values []Value) error {
	for i := 1; i < len(tdef.Indexes); i++ {
		if tdef.UniqueLen(i) == 0 {
			continue
		}
		if err := checkUniqueIndex(tx, tdef, i, values); err != nil {
			return err
		}
	}
	return nil
}

// один unique индекс, все ключи которые начинаются с тех же значений
func checkUniqueIndex(tx *DBTX, tdef *TableDef, i int, values []Value) error {
	cols := tdef.Indexes[i][:tdef.UniqueLen(i)]
	prefixVals := make([]Value, len(cols))
	for j, col := range cols {
		prefixVals[j] = values[slices.Index(tdef.Cols, col)]
	}
	start := encodeKeyPartial(nil, tdef.Prefixes[i], prefixVals, btree.CMP_GE)
	end := encodeKeyPartial(nil, tdef.Prefixes[i], prefixVals, btree.CMP_LE)
	own := indexKey(tdef, i, values) // своя же строка при update это не дубль
	for iter := tx.kv.Seek(start, btree.CMP_GE, end, btree.CMP_LE); iter.Valid(); iter.Next() {
		key, _ := iter.Deref()
		if !btree.CmpOK(key, btree.CMP_LE, end) {
			break
		}
		if !bytes.Equal(key, own) {
			return &UniqueError{tdef.Name, cols}
		}
	}
	return nil
}

// перед записью ребенка, родители на месте?
func checkParents(tx *DBTX, tdef *TableDef, values []Value) error {
	for _, fk := range tdef.ForeignKeys {
		parentVals := make([]Value, len(fk.Cols))
		for i, col := range fk.Cols {
			parentVals[i] = values[slices.Index(tdef.Cols, col)]
		}
		// ссылка на саму себя (employee.manager_id = свой же id) это ок, строка вот она
		if fk.Table == tdef.Name && slices.EqualFunc(parentVals, values[:tdef.PKeys()], valuesEqual) {
			continue
		}
		parent := GetTableDef(tx, fk.Table)
		assert(parent != nil) // родителя проверили при создании таблицы, удалять таблицы мы не умеем
		rec := Record{Cols: fk.RefCols, Vals: parentVals}
		ok, err := dbGet(tx, parent, &rec)
		if err != nil {
			return err
		}
		if !ok {
			return &ForeignKeyError{Table: tdef.Name, Key: fk.name(tdef.Name)}
		}
	}
	return nil
}

// перед удалением родителя с этим pk, детей нет?
// ищем детей по индексу, который создали вместе с внешним ключом (см addForeignKeyIndexes)
func checkChildren(tx *DBTX, tdef *TableDef, pkVals []Value) error {
	for _, childName := range tdef.ReferencedBy {
		child := GetTableDef(tx, childName)
		assert(child != nil)
		for _, fk := range child.ForeignKeys {
			if fk.Table != tdef.Name {
				continue
			}
			key := Record{Cols: fk.Cols, Vals: pkVals}
			sc := Scanner{Cmp1: btree.CMP_GE, Key1: key, Cmp2: btree.CMP_LE, Key2: key}
			if err := dbScan(tx, child, &sc); err != nil {
				return err
			}
			for ; sc.Valid(); sc.Next() {
				var row Record
				if err := sc.Deref(&row); err != nil {
					return err
				}
				// строка которая ссылается сама на себя и которую мы и удаляем, не считается
				if childName == tdef.Name && slices.EqualFunc(row.Vals[:child.PKeys()], pkVals, valuesEqual) {
					continue
				}
				return &ForeignKeyError{Table: tdef.Name, Key: fk.name(childName), Parent: true, Child: childName}
			}
		}
	}
	return nil
}

func valuesEqual(a, b Value) bool {
	return a.Type == b.Type && a.I64 == b.I64 && bytes.Equal(a.Str, b.Str)
}

// при создании таблицы, проверить внешние ключи
// RefCols пустые значит pk родителя, ссылаться можно только на pk целиком
func checkForeignKeys(tx *DBTX, tdef *TableDef) error {
	for i := range tdef.ForeignKeys {
		fk := &tdef.ForeignKeys[i]
		parent := tdef
		if fk.Table != tdef.Name {
			parent = GetTableDef(tx, fk.Table)
		}
		if parent == nil || strings.HasPrefix(fk.Table, "@") {
			return fmt.Errorf("relation %q does not exist", fk.Table)
		}
		if len(fk.RefCols) == 0 {
			fk.RefCols = slices.Clone(parent.Indexes[0])
		}
		if !slices.Equal(fk.RefCols, parent.Indexes[0]) {
			return fmt.Errorf("foreign key must reference the primary key of %q (%s)", parent.Name, strings.Join(parent.Indexes[0], ", "))
		}
		if len(fk.Cols) != len(fk.RefCols) {
			return errors.New("number of referencing and referenced columns for foreign key disagree")
		}
		for j, col := range fk.Cols {
			idx := slices.Index(tdef.Cols, col)
			if idx < 0 {
				return fmt.Errorf("column %q referenced in foreign key constraint does not exist", col)
			}
			if tdef.Types[idx] != parent.Types[slices.Index(parent.Cols, fk.RefCols[j])] {
				return fmt.Errorf("foreign key columns %q and %q are of incompatible types", col, fk.RefCols[j])
			}
		}
	}
	return nil
}

// под каждый внешний ключ нужен индекс по его колонкам, иначе удаление родителя это полный скан детей
// если какой то индекс (или pk) уже начинается с этих колонок, новый не нужен
func addForeignKeyIndexes(tdef *TableDef) {
	for _, fk := range tdef.ForeignKeys {
		covered := slices.ContainsFunc(tdef.Indexes, func(index []string) bool {
			return len(index) >= len(fk.Cols) && slices.Equal(index[:len(fk.Cols)], fk.Cols)
		})
		if !covered {
			tdef.Indexes = append(tdef.Indexes, slices.Clone(fk.Cols))
			if tdef.UniqueCols != nil {
				tdef.UniqueCols = append(tdef.UniqueCols, 0)
			}
		}
	}
}

// родителям дописать что на них теперь ссылаются
// схема родителя меняется в той же транзакции, откатится вместе с CREATE TABLE
func linkParents(tx *DBTX, tdef *TableDef) error {
	for _, fk := range tdef.ForeignKeys {
		if fk.Table == tdef.Name {
			if !slices.Contains(tdef.ReferencedBy, tdef.Name) {
				tdef.ReferencedBy = append(tdef.ReferencedBy, tdef.Name)
			}
			continue
		}
		old := GetTableDef(tx, fk.Table)
		if slices.Contains(old.ReferencedBy, tdef.Name) {
			continue
		}
		parent := *old // копия, кэш не портим
		parent.ReferencedBy = append(slices.Clone(old.ReferencedBy), tdef.Name)
		if err := saveTableDef(tx, &parent, btree.MODE_UPDATE_ONLY); err != nil {
			return err
		}
	}
	return nil
}

// проверка UniqueCols в схеме, зовется из tableDefCheck пока к индексам еще не приклеен pk
func checkUniqueCols(tdef *TableDef) error {
	if tdef.UniqueCols == nil {
		return nil
	}
	if len(tdef.UniqueCols) != len(tdef.Indexes) {
		return errors.New("bad unique definition")
	}
	for i, uniqueLen := range tdef.UniqueCols {
		if uniqueLen < 0 || uniqueLen > len(tdef.Indexes[i]) || (i == 0 && uniqueLen != 0) {
			return errors.New("bad unique definition")
		}
	}
	return nil
}

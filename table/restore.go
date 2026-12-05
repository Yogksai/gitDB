package table

import (
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/Yogksai/gitDB/btree"
	"github.com/Yogksai/gitDB/kv"
)

// Откат: данные всех таблиц как в коммите X (TRADEOFFS 14)
//
// подставить корень снимка нельзя: страницы, которые он делил с текущей версией и которые потом переписали,
// лежат во free list как свободные, когда окно уедет их раздадут (README_beyond_book раздел 18)
// поэтому откат это обычная транзакция, которая делает рабочую копию равной X:
//   - таблица есть только сейчас (создали после X): удаляем
//   - таблица есть только в X (удалили после X): создаем со схемой из X, новым префиксом, копируем строки
//   - схема поменялась (добавили индекс, DROP INDEX у нас нет): пересоздаем целиком, O(таблицы) только для нее
//   - иначе обратный diff "сейчас -> X": лишнюю строку удаляем, недостающую вставляем, поменянную назад
//   - в конце ReferencedBy у всех как в X (кто на кого ссылается)
//
// главная идея: итог равен X целиком, а в момент X все UNIQUE и FK выполнялись, значит проверять
// ограничения по строкам не нужно (tx.trusted), индексы обновляются как обычно. так снимаются сразу
// порядок из-за FK, UNIQUE на промежуточном шаге (обмен email a <-> b) и ссылка таблицы на саму себя
// честно это только для отката всех таблиц сразу, откат одной таблицы так делать нельзя
//
// параллельный писатель: транзакция отката читает "все" (ReadAll), любой чужой коммит после ее начала
// дает конфликт отката. а чужая транзакция, которая коммитит после отката, читала то, что откат поменял
// (родителя для FK, схему таблицы), и получает конфликт сама. так что запрещать открытые транзакции не нужно
//
// @meta (счетчик префиксов, мусор на снос) и gitdb_log не откатываем: префиксы не должны повторяться,
// а лог забыл бы поздние коммиты. сам откат в auto это новый коммит, в manual изменение рабочей копии

// Restore сделать данные как в from, nil это последний коммит ветки (выкинуть незакоммиченное)
// возвращает сколько строк и таблиц поменял, тем же текстом что в логе
func (db *DB) Restore(from *Ref) (string, error) {
	var tx DBTX
	db.Begin(&tx)
	tx.kv.ReadAll()
	summary, err := db.restoreTX(&tx, from)
	if err != nil {
		db.Abort(&tx)
		return "", err
	}
	if len(tx.changes) == 0 {
		db.Abort(&tx)
		return "", nil
	}
	if err := db.Commit(&tx); err != nil {
		return "", err
	}
	return summary, nil
}

func (db *DB) restoreTX(tx *DBTX, from *Ref) (string, error) {
	var target DBTX
	what := "the last commit"
	if from == nil {
		head, err := db.headCommit(tx, db.CurrentBranch())
		if err != nil {
			return "", err
		}
		if head == 0 {
			return "", errors.New("nothing to restore to, the branch has no commits yet")
		}
		if err := db.BeginAt(&target, head); err != nil {
			return "", err
		}
	} else {
		if err := db.beginRef(&target, *from); err != nil {
			return "", err
		}
		what = from.String()
	}
	defer db.Abort(&target)

	names, err := tableNames(tx)
	if err != nil {
		return "", err
	}
	old, err := tableNames(&target)
	if err != nil {
		return "", err
	}
	names = append(names, old...)
	slices.Sort(names)
	names = slices.Compact(names)

	tx.trusted = true
	for _, name := range names {
		was, now := GetTableDef(&target, name), GetTableDef(tx, name)
		switch {
		case was == nil:
			err = tx.dropTrusted(now)
		case now == nil:
			err = tx.recreate(&target, was)
		case !sameSchema(was, now):
			if err = tx.dropTrusted(now); err == nil {
				err = tx.recreate(&target, was)
			}
		default:
			err = tx.revertRows(&target, now, was)
		}
		if err != nil {
			return "", fmt.Errorf("restore table %s: %w", name, err)
		}
	}
	// кто на кого ссылается, как в X: таблицы теперь те же по именам
	for _, name := range old {
		was, now := GetTableDef(&target, name), GetTableDef(tx, name)
		if slices.Equal(was.ReferencedBy, now.ReferencedBy) {
			continue
		}
		fixed := *now
		fixed.ReferencedBy = slices.Clone(was.ReferencedBy)
		if err := saveTableDef(tx, &fixed, btree.MODE_UPDATE_ONLY); err != nil {
			return "", err
		}
	}
	tx.trusted = false
	tx.AddMessage("restore to " + what)
	return describeChanges(tx.changes), nil
}

// схема та же, если не считать префиксов (таблицу могли удалить и создать заново) и ReferencedBy
func sameSchema(a, b *TableDef) bool {
	x, y := *a, *b
	x.Prefixes, y.Prefixes = nil, nil
	x.ReferencedBy, y.ReferencedBy = nil, nil
	return reflect.DeepEqual(x, y)
}

// DROP TABLE без проверок: дети этой таблицы тоже уходят или ссылаются уже на другое (итог как в X)
// ReferencedBy родителей поправит конец restoreTX
func (tx *DBTX) dropTrusted(tdef *TableDef) error {
	if _, err := dbDelete(tx, TDEF_TABLE, *(&Record{}).AddStr("name", []byte(tdef.Name))); err != nil {
		return err
	}
	delete(tx.tables, tdef.Name)
	prefixes, err := droppedPrefixes(tx)
	if err != nil {
		return err
	}
	if err := saveDroppedPrefixes(tx, append(prefixes, tdef.Prefixes...)); err != nil {
		return err
	}
	tx.dropped = true
	tx.countDDL(tdef.Name, "drop table")
	return nil
}

// таблица со схемой из target, префиксы новые (старые уже в мусоре или заняты), строки копируем все
func (tx *DBTX) recreate(target *DBTX, was *TableDef) error {
	tdef := *was
	tdef.Prefixes = nil
	prefix, err := allocPrefixes(tx, len(was.Indexes))
	if err != nil {
		return err
	}
	for i := range was.Indexes {
		tdef.Prefixes = append(tdef.Prefixes, prefix+uint32(i))
	}
	if err := saveTableDef(tx, &tdef, btree.MODE_INSERT_ONLY); err != nil {
		return err
	}
	tx.countDDL(tdef.Name, "create table")
	sc := Scanner{Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE}
	if err := dbScan(target, was, &sc); err != nil {
		return err
	}
	for ; sc.Valid(); sc.Next() {
		var rec Record
		if err := sc.Deref(&rec); err != nil {
			return err
		}
		if _, err := dbUpdate(tx, &tdef, rec, btree.MODE_INSERT_ONLY); err != nil {
			return err
		}
	}
	return nil
}

// строки now сделать как в was, по обратному diff: обход сравнивает деревья на начало транзакций,
// а пишем в pending, поэтому писать прямо по ходу обхода можно
func (tx *DBTX) revertRows(target *DBTX, now, was *TableDef) error {
	row := func(key, val []byte) Record {
		vals := make([]Value, len(now.Cols))
		for i := range vals {
			vals[i].Type = now.Types[i]
		}
		decodeKey(key, vals[:now.PKeys()])
		if val != nil {
			rest := decodeValues(val, vals[now.PKeys():])
			assert(len(rest) == 0)
		} else {
			vals = vals[:now.PKeys()]
		}
		return Record{Cols: now.Cols[:len(vals)], Vals: vals}
	}
	prefixNow := encodeKey(nil, now.Prefixes[0], nil)
	prefixWas := encodeKey(nil, was.Prefixes[0], nil)
	_, err := kv.DiffTX(&tx.kv, &target.kv, prefixNow, prefixWas, func(key, nowVal, wasVal []byte) error {
		var err error
		switch {
		case wasVal == nil: // появилась после X
			_, err = dbDelete(tx, now, row(key, nil))
		case nowVal == nil: // удалили после X
			_, err = dbUpdate(tx, now, row(key, wasVal), btree.MODE_INSERT_ONLY)
		default:
			_, err = dbUpdate(tx, now, row(key, wasVal), btree.MODE_UPDATE_ONLY)
		}
		return err
	})
	return err
}

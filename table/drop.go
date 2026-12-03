package table

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"

	"github.com/Yogksai/gitDB/btree"
	"github.com/Yogksai/gitDB/kv"
)

// DROP TABLE в две части, как в нормальных базах
//
//  1. TableDrop, внутри обычной транзакции, все маленькое
//     - если на таблицу ссылается другая, отказ как в postgres (CASCADE нет)
//     - вычеркиваем себя из ReferencedBy родителей
//     - убираем схему из @table, с этого момента таблицы нет
//     - ее префиксы дописываем в @meta dropped_prefixes, это список на снос
//  2. после коммита purgeDropped сносит ключи по префиксам пачками, каждая пачка своя транзакция
//
// зачем так сложно: удалить миллион ключей одной транзакцией это миллион записей в pending в памяти,
// процесс тупо убивает по памяти. а так таблица исчезает сразу и целиком, а мусор вывозится частями
// свет вырубили посреди сноса, не страшно, ключи без схемы никто не видит, а префиксы заново
// не выдаются, при следующем Open снос продолжится
// файл не уменьшится, освободившиеся страницы уйдут в free list и переиспользуются

func (tx *DBTX) TableDrop(name string) error {
	if strings.HasPrefix(name, "@") {
		return fmt.Errorf("cannot drop internal table %s", name)
	}
	tdef := GetTableDef(tx, name)
	if tdef == nil {
		return fmt.Errorf("table not found: %s", name)
	}
	for _, child := range tdef.ReferencedBy {
		if child != name {
			return fmt.Errorf("cannot drop table %s because table %s references it", name, child)
		}
	}

	for _, fk := range tdef.ForeignKeys {
		if fk.Table == name {
			continue
		}
		old := GetTableDef(tx, fk.Table)
		parent := *old // копия, кэш не портим
		parent.ReferencedBy = slices.DeleteFunc(slices.Clone(old.ReferencedBy), func(child string) bool { return child == name })
		if len(parent.ReferencedBy) == 0 {
			parent.ReferencedBy = nil
		}
		if err := saveTableDef(tx, &parent, btree.MODE_UPDATE_ONLY); err != nil {
			return err
		}
	}
	if _, err := dbDelete(tx, TDEF_TABLE, *(&Record{}).AddStr("name", []byte(name))); err != nil {
		return err
	}
	delete(tx.tables, name)

	prefixes, err := droppedPrefixes(tx)
	if err != nil {
		return err
	}
	if err := saveDroppedPrefixes(tx, append(prefixes, tdef.Prefixes...)); err != nil {
		return err
	}
	tx.dropped = true
	return nil
}

func (db *DB) TableDrop(name string) error {
	_, err := db.update(func(tx *DBTX) (bool, error) { return true, tx.TableDrop(name) })
	return err
}

const DROPPED_KEY = "dropped_prefixes"

// в @meta просто uint32 подряд
func droppedPrefixes(tx *DBTX) ([]uint32, error) {
	rec := (&Record{}).AddStr("key", []byte(DROPPED_KEY))
	ok, err := dbGet(tx, TDEF_META, rec)
	if err != nil || !ok {
		return nil, err
	}
	data := rec.Get("val").Str
	var prefixes []uint32
	for i := 0; i+4 <= len(data); i += 4 {
		prefixes = append(prefixes, binary.LittleEndian.Uint32(data[i:]))
	}
	return prefixes, nil
}

func saveDroppedPrefixes(tx *DBTX, prefixes []uint32) error {
	rec := (&Record{}).AddStr("key", []byte(DROPPED_KEY))
	if len(prefixes) == 0 {
		_, err := dbDelete(tx, TDEF_META, *rec)
		return err
	}
	var data []byte
	for _, prefix := range prefixes {
		data = binary.LittleEndian.AppendUint32(data, prefix)
	}
	rec.AddStr("val", data)
	_, err := dbUpdate(tx, TDEF_META, *rec, btree.MODE_UPSERT)
	return err
}

// сколько ключей сносить за одну транзакцию, как BATCH в \copy
var purgeBatch = 10000

// вывозим мусор пока список на снос не опустеет
func (db *DB) purgeDropped() error {
	for {
		var tx DBTX
		db.Begin(&tx)
		done, err := tx.purgeStep()
		if err != nil {
			db.Abort(&tx)
			return err
		}
		if err := db.Commit(&tx); err != nil {
			return err
		}
		if done {
			return nil
		}
	}
}

// одна пачка с первого префикса в списке, префикс пустой, вычеркиваем
func (tx *DBTX) purgeStep() (bool, error) {
	prefixes, err := droppedPrefixes(tx)
	if err != nil || len(prefixes) == 0 {
		return true, err
	}
	if deletePrefix(tx, prefixes[0], purgeBatch) < purgeBatch {
		return false, saveDroppedPrefixes(tx, prefixes[1:])
	}
	return false, nil
}

// сначала собираем ключи, потом удаляем, менять дерево под живым итератором не стоит
// конец берем как начало следующего префикса, а не prefix + 0xff, ключ может и сам начинаться с 0xff
func deletePrefix(tx *DBTX, prefix uint32, limit int) int {
	start := encodeKey(nil, prefix, nil)
	end := encodeKey(nil, prefix+1, nil)
	var keys [][]byte
	for iter := tx.kv.Seek(start, btree.CMP_GE, end, btree.CMP_LT); iter.Valid() && len(keys) < limit; iter.Next() {
		key, _ := iter.Deref()
		if bytes.Compare(key, end) >= 0 {
			break
		}
		keys = append(keys, slices.Clone(key))
	}
	for _, key := range keys {
		tx.kv.Del(&btree.DeleteReq{Key: key})
	}
	return len(keys)
}

// VACUUM, перед ним довозим мусор от DROP TABLE, иначе недоудаленные ключи переедут в новый файл
func (db *DB) Vacuum() (kv.VacuumStats, error) {
	if err := db.purgeDropped(); err != nil {
		return kv.VacuumStats{}, err
	}
	return db.kv.Vacuum()
}

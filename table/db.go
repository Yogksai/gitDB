package table

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"GitDB/btree"
	"GitDB/kv"
)

type DB struct {
	Path   string
	kv     kv.KV
	tables map[string]*TableDef // кэш схем, чтобы каждый раз не лезть в @table
}

func (db *DB) Open() error {
	db.kv.Path = db.Path
	db.tables = map[string]*TableDef{}
	return db.kv.Open()
}

func (db *DB) Close() error {
	return db.kv.Close()
}

// достает строку по primary key, остальные колонки дописывает в rec
func dbGet(db *DB, tdef *TableDef, rec *Record) (bool, error) {
	values, err := checkRecord(tdef, *rec, tdef.PKeys)
	if err != nil {
		return false, err
	}
	key := encodeKey(nil, tdef.Prefix, values[:tdef.PKeys])
	val, ok := db.kv.Get(key)
	if !ok {
		return false, nil
	}
	for i := tdef.PKeys; i < len(tdef.Cols); i++ {
		values[i].Type = tdef.Types[i]
	}
	rest := decodeValues(val, values[tdef.PKeys:])
	assert(len(rest) == 0)
	rec.Cols = tdef.Cols
	rec.Vals = values
	return true, nil
}

// раскладывает колонки rec по порядку схемы
// first это сколько первых колонок обязаны быть (pk для Get, все для Insert), остальных быть не должно
func checkRecord(tdef *TableDef, rec Record, first int) ([]Value, error) {
	if len(rec.Cols) != len(rec.Vals) {
		return nil, errors.New("bad record: columns and values mismatch")
	}
	values := make([]Value, len(tdef.Cols))
	for i, col := range rec.Cols {
		idx := slices.Index(tdef.Cols, col)
		if idx < 0 {
			return nil, fmt.Errorf("unknown column: %s", col)
		}
		if values[idx].Type != 0 {
			return nil, fmt.Errorf("duplicated column: %s", col)
		}
		if rec.Vals[i].Type != tdef.Types[idx] {
			return nil, fmt.Errorf("bad column type: %s", col)
		}
		values[idx] = rec.Vals[i]
	}
	for i := range values {
		has := values[i].Type != 0
		if i < first && !has {
			return nil, fmt.Errorf("missing column: %s", tdef.Cols[i])
		}
		if i >= first && has {
			return nil, fmt.Errorf("extra column: %s", tdef.Cols[i])
		}
	}
	return values, nil
}

var internalTables = map[string]*TableDef{
	"@meta":  TDEF_META,
	"@table": TDEF_TABLE,
}

func getTableDef(db *DB, name string) *TableDef {
	if tdef, ok := internalTables[name]; ok {
		return tdef
	}
	if tdef, ok := db.tables[name]; ok {
		return tdef
	}
	rec := (&Record{}).AddStr("name", []byte(name))
	ok, err := dbGet(db, TDEF_TABLE, rec)
	assert(err == nil)
	if !ok {
		return nil
	}
	tdef := &TableDef{}
	err = json.Unmarshal(rec.Get("def").Str, tdef)
	assert(err == nil)
	db.tables[name] = tdef
	return tdef
}

func (db *DB) Get(table string, rec *Record) (bool, error) {
	tdef := getTableDef(db, table)
	if tdef == nil {
		return false, fmt.Errorf("table not found: %s", table)
	}
	return dbGet(db, tdef, rec)
}

func (db *DB) Insert(table string, rec Record) (bool, error) {
	return db.Set(table, rec, btree.MODE_INSERT_ONLY)
}

func (db *DB) Update(table string, rec Record) (bool, error) {
	return db.Set(table, rec, btree.MODE_UPDATE_ONLY)
}

func (db *DB) Upsert(table string, rec Record) (bool, error) {
	return db.Set(table, rec, btree.MODE_UPSERT)
}

func (db *DB) Set(table string, rec Record, mode int) (bool, error) {
	tdef := getTableDef(db, table)
	if tdef == nil {
		return false, fmt.Errorf("table not found: %s", table)
	}
	return dbUpdate(db, tdef, rec, mode)
}

func (db *DB) Delete(table string, rec Record) (bool, error) {
	tdef := getTableDef(db, table)
	if tdef == nil {
		return false, fmt.Errorf("table not found: %s", table)
	}
	return dbDelete(db, tdef, rec)
}

func dbUpdate(db *DB, tdef *TableDef, rec Record, mode int) (bool, error) {
	values, err := checkRecord(tdef, rec, len(tdef.Cols))
	if err != nil {
		return false, err
	}
	key := encodeKey(nil, tdef.Prefix, values[:tdef.PKeys])
	val := encodeValues(nil, values[tdef.PKeys:])
	return db.kv.Update(key, val, mode)
}

func dbDelete(db *DB, tdef *TableDef, rec Record) (bool, error) {
	values, err := checkRecord(tdef, rec, tdef.PKeys)
	if err != nil {
		return false, err
	}
	key := encodeKey(nil, tdef.Prefix, values[:tdef.PKeys])
	return db.kv.Del(key)
}

// префиксы до 100 под служебные таблицы, пользовательские с 100
const TABLE_PREFIX_MIN = 100

func tableDefCheck(tdef *TableDef) error {
	bad := tdef.Name == "" || strings.HasPrefix(tdef.Name, "@") ||
		len(tdef.Cols) == 0 || len(tdef.Cols) != len(tdef.Types) ||
		tdef.PKeys < 1 || tdef.PKeys > len(tdef.Cols)
	if bad {
		return fmt.Errorf("bad table definition: %s", tdef.Name)
	}
	for i, col := range tdef.Cols {
		if col == "" || slices.Index(tdef.Cols, col) != i {
			return fmt.Errorf("bad column name: %q", col)
		}
		if tdef.Types[i] != TYPE_BYTES && tdef.Types[i] != TYPE_INT64 {
			return fmt.Errorf("bad column type: %s", col)
		}
	}
	return nil
}

// TableNew создает таблицу
//  1. проверить что такой нет
//  2. взять следующий префикс из @meta и подвинуть счетчик
//  3. положить схему json-ом в @table
func (db *DB) TableNew(tdef *TableDef) error {
	if err := tableDefCheck(tdef); err != nil {
		return err
	}
	table := (&Record{}).AddStr("name", []byte(tdef.Name))
	ok, err := dbGet(db, TDEF_TABLE, table)
	if err != nil {
		return err
	}
	if ok {
		return fmt.Errorf("table exists: %s", tdef.Name)
	}

	assert(tdef.Prefix == 0)
	tdef.Prefix = TABLE_PREFIX_MIN
	meta := (&Record{}).AddStr("key", []byte("next_prefix"))
	ok, err = dbGet(db, TDEF_META, meta)
	if err != nil {
		return err
	}
	if ok {
		tdef.Prefix = binary.LittleEndian.Uint32(meta.Get("val").Str)
		assert(tdef.Prefix > TABLE_PREFIX_MIN)
	} else {
		meta.AddStr("val", make([]byte, 4))
	}
	binary.LittleEndian.PutUint32(meta.Get("val").Str, tdef.Prefix+1)
	if _, err = dbUpdate(db, TDEF_META, *meta, btree.MODE_UPSERT); err != nil {
		return err
	}

	val, err := json.Marshal(tdef)
	assert(err == nil)
	table.AddStr("def", val)
	_, err = dbUpdate(db, TDEF_TABLE, *table, btree.MODE_INSERT_ONLY)
	return err
}

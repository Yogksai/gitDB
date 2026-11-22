package table

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"GitDB/btree"
	"GitDB/kv"
)

type DB struct {
	Path     string
	kv       kv.KV
	tables   map[string]*TableDef // кэш схем, чтобы каждый раз не лезть в @table
	tablesMu sync.Mutex           // транзакции теперь параллельные, а мапа нет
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
func dbGet(tx *DBTX, tdef *TableDef, rec *Record) (bool, error) {
	values, err := checkRecord(tdef, *rec, tdef.PKeys())
	if err != nil {
		return false, err
	}
	key := encodeKey(nil, tdef.Prefixes[0], values[:tdef.PKeys()])
	val, ok := tx.kv.Get(key)
	if !ok {
		return false, nil
	}
	for i := tdef.PKeys(); i < len(tdef.Cols); i++ {
		values[i].Type = tdef.Types[i]
	}
	rest := decodeValues(val, values[tdef.PKeys():])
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

func GetTableDef(tx *DBTX, name string) *TableDef {
	if tdef, ok := internalTables[name]; ok {
		return tdef
	}
	tx.db.tablesMu.Lock()
	tdef, ok := tx.db.tables[name]
	tx.db.tablesMu.Unlock()
	if ok {
		return tdef
	}
	rec := (&Record{}).AddStr("name", []byte(name))
	ok, err := dbGet(tx, TDEF_TABLE, rec)
	assert(err == nil)
	if !ok {
		return nil
	}
	tdef = &TableDef{}
	err = json.Unmarshal(rec.Get("def").Str, tdef)
	assert(err == nil)
	tx.db.tablesMu.Lock()
	tx.db.tables[name] = tdef
	tx.db.tablesMu.Unlock()
	return tdef
}

func (tx *DBTX) Get(table string, rec *Record) (bool, error) {
	tdef := GetTableDef(tx, table)
	if tdef == nil {
		return false, fmt.Errorf("table not found: %s", table)
	}
	return dbGet(tx, tdef, rec)
}

func (tx *DBTX) Insert(table string, rec Record) (bool, error) {
	return tx.Set(table, rec, btree.MODE_INSERT_ONLY)
}

func (tx *DBTX) Update(table string, rec Record) (bool, error) {
	return tx.Set(table, rec, btree.MODE_UPDATE_ONLY)
}

func (tx *DBTX) Upsert(table string, rec Record) (bool, error) {
	return tx.Set(table, rec, btree.MODE_UPSERT)
}

func (tx *DBTX) Set(table string, rec Record, mode int) (bool, error) {
	tdef := GetTableDef(tx, table)
	if tdef == nil {
		return false, fmt.Errorf("table not found: %s", table)
	}
	return dbUpdate(tx, tdef, rec, mode)
}

func (tx *DBTX) Delete(table string, rec Record) (bool, error) {
	tdef := GetTableDef(tx, table)
	if tdef == nil {
		return false, fmt.Errorf("table not found: %s", table)
	}
	return dbDelete(tx, tdef, rec)
}

// строку меняем, и индексы за ней
// если строка уже была, ее старые ключи индексов сносим, потом кладем новые
// все в одной транзакции, так что индекс с данными не разъедется
func dbUpdate(tx *DBTX, tdef *TableDef, rec Record, mode int) (bool, error) {
	values, err := checkRecord(tdef, rec, len(tdef.Cols))
	if err != nil {
		return false, err
	}
	key := encodeKey(nil, tdef.Prefixes[0], values[:tdef.PKeys()])
	val := encodeValues(nil, values[tdef.PKeys():])
	req := btree.UpdateReq{Key: key, Val: val, Mode: mode}
	if _, err = tx.kv.Update(&req); err != nil {
		return false, err
	}
	if req.Updated && !req.Added {
		old := decodeRow(tdef, values[:tdef.PKeys()], req.Old)
		if err := indexOp(tx, tdef, old, INDEX_DEL); err != nil {
			return false, err
		}
	}
	if req.Updated {
		if err := indexOp(tx, tdef, values, INDEX_ADD); err != nil {
			return false, err
		}
	}
	return req.Updated, nil
}

func dbDelete(tx *DBTX, tdef *TableDef, rec Record) (bool, error) {
	values, err := checkRecord(tdef, rec, tdef.PKeys())
	if err != nil {
		return false, err
	}
	req := btree.DeleteReq{Key: encodeKey(nil, tdef.Prefixes[0], values[:tdef.PKeys()])}
	if !tx.kv.Del(&req) {
		return false, nil
	}
	old := decodeRow(tdef, values[:tdef.PKeys()], req.Old)
	return true, indexOp(tx, tdef, old, INDEX_DEL)
}

// собирает всю строку из pk и закодированного значения
func decodeRow(tdef *TableDef, pk []Value, val []byte) []Value {
	values := make([]Value, len(tdef.Cols))
	copy(values, pk)
	for i := tdef.PKeys(); i < len(tdef.Cols); i++ {
		values[i].Type = tdef.Types[i]
	}
	rest := decodeValues(val, values[tdef.PKeys():])
	assert(len(rest) == 0)
	return values
}

const (
	INDEX_ADD = 1
	INDEX_DEL = 2
)

// для каждого вторичного индекса добавить или снести ключ этой строки
func indexOp(tx *DBTX, tdef *TableDef, values []Value, op int) error {
	for i := 1; i < len(tdef.Indexes); i++ {
		index := tdef.Indexes[i]
		indexVals := make([]Value, len(index))
		for j, col := range index {
			indexVals[j] = values[slices.Index(tdef.Cols, col)]
		}
		key := encodeKey(nil, tdef.Prefixes[i], indexVals)
		var err error
		switch op {
		case INDEX_ADD:
			_, err = tx.kv.Update(&btree.UpdateReq{Key: key, Val: nil, Mode: btree.MODE_UPSERT})
		case INDEX_DEL:
			tx.kv.Del(&btree.DeleteReq{Key: key})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// префиксы до 100 под служебные таблицы, пользовательские с 100
const TABLE_PREFIX_MIN = 100

// заодно дописывает pk в конец каждого вторичного индекса
func tableDefCheck(tdef *TableDef) error {
	bad := tdef.Name == "" || strings.HasPrefix(tdef.Name, "@") ||
		len(tdef.Cols) == 0 || len(tdef.Cols) != len(tdef.Types) ||
		len(tdef.Indexes) == 0 || len(tdef.Prefixes) != 0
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

	// pk обязан быть первыми колонками, так значение строки это просто хвост колонок
	pk := tdef.Indexes[0]
	if len(pk) == 0 || len(pk) > len(tdef.Cols) || !slices.Equal(pk, tdef.Cols[:len(pk)]) {
		return errors.New("the primary key must be the first columns")
	}
	for i, index := range tdef.Indexes {
		if len(index) == 0 {
			return errors.New("empty index")
		}
		for j, col := range index {
			if !slices.Contains(tdef.Cols, col) || slices.Index(index, col) != j {
				return fmt.Errorf("bad index column: %q", col)
			}
		}
		if i == 0 {
			continue
		}
		for _, col := range pk {
			if !slices.Contains(index, col) {
				index = append(index, col)
			}
		}
		tdef.Indexes[i] = index
	}
	return nil
}

// TableNew создает таблицу
//  1. проверить что такой нет
//  2. взять префиксы из @meta (по одному на индекс) и подвинуть счетчик
//  3. положить схему json-ом в @table
func (tx *DBTX) TableNew(tdef *TableDef) error {
	if err := tableDefCheck(tdef); err != nil {
		return err
	}
	table := (&Record{}).AddStr("name", []byte(tdef.Name))
	ok, err := dbGet(tx, TDEF_TABLE, table)
	if err != nil {
		return err
	}
	if ok {
		return fmt.Errorf("table exists: %s", tdef.Name)
	}

	prefix := uint32(TABLE_PREFIX_MIN)
	meta := (&Record{}).AddStr("key", []byte("next_prefix"))
	ok, err = dbGet(tx, TDEF_META, meta)
	if err != nil {
		return err
	}
	if ok {
		prefix = binary.LittleEndian.Uint32(meta.Get("val").Str)
		assert(prefix > TABLE_PREFIX_MIN)
	} else {
		meta.AddStr("val", make([]byte, 4))
	}
	for i := range tdef.Indexes {
		tdef.Prefixes = append(tdef.Prefixes, prefix+uint32(i))
	}
	next := prefix + uint32(len(tdef.Indexes))
	binary.LittleEndian.PutUint32(meta.Get("val").Str, next)
	if _, err = dbUpdate(tx, TDEF_META, *meta, btree.MODE_UPSERT); err != nil {
		return err
	}

	val, err := json.Marshal(tdef)
	assert(err == nil)
	table.AddStr("def", val)
	_, err = dbUpdate(tx, TDEF_TABLE, *table, btree.MODE_INSERT_ONLY)
	tx.tablesChanged = true
	return err
}

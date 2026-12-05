package table

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Yogksai/gitDB/btree"
	"github.com/Yogksai/gitDB/kv"
)

type DB struct {
	Path string
	// режим коммитов для новой базы, пусто это manual (workflow.go), у существующей лежит в ней самой
	NewCommitMode string
	kv            kv.KV
}

// если в прошлый раз DROP TABLE не довез мусор, довозим
func (db *DB) Open() error {
	db.kv.Path = db.Path
	if err := db.kv.Open(); err != nil {
		return err
	}
	// окно снимков до сноса мусора, снос тоже коммитит и по дороге режет снимки
	if err := db.loadKeep(); err != nil {
		db.kv.Close()
		return err
	}
	if err := db.loadCommitMode(); err != nil {
		db.kv.Close()
		return err
	}
	if err := db.purgeDropped(); err != nil {
		db.kv.Close()
		return err
	}
	return nil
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

// gitdb_log без @, его читают обычным SELECT, а менять нельзя (isSystemTable)
var internalTables = map[string]*TableDef{
	"@meta":     TDEF_META,
	"@table":    TDEF_TABLE,
	"gitdb_log": TDEF_COMMIT,
}

// кэш схем у каждой транзакции свой
// общий на всю базу врал бы, если параллельно кто то делает CREATE INDEX
func GetTableDef(tx *DBTX, name string) *TableDef {
	if tdef, ok := internalTables[name]; ok {
		return tdef
	}
	if tdef, ok := tx.tables[name]; ok {
		return tdef
	}
	rec := (&Record{}).AddStr("name", []byte(name))
	ok, err := dbGet(tx, TDEF_TABLE, rec)
	assert(err == nil)
	if !ok {
		return nil
	}
	tdef := &TableDef{}
	err = json.Unmarshal(rec.Get("def").Str, tdef)
	assert(err == nil)
	tx.tables[name] = tdef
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
	tdef, err := userTable(tx, table)
	if err != nil {
		return false, err
	}
	return dbUpdate(tx, tdef, rec, mode)
}

// из служебных можно удалять только строки gitdb_log, так чистят историю (DELETE FROM gitdb_log WHERE id < 500)
// добавлять и менять коммиты руками нельзя, иначе журнал врал бы
func (tx *DBTX) Delete(table string, rec Record) (bool, error) {
	tdef := GetTableDef(tx, table)
	if tdef != TDEF_COMMIT {
		var err error
		if tdef, err = userTable(tx, table); err != nil {
			return false, err
		}
	}
	return dbDelete(tx, tdef, rec)
}

// таблица которую можно менять, в служебные (@meta, gitdb_log) пишет только сама база
func userTable(tx *DBTX, table string) (*TableDef, error) {
	tdef := GetTableDef(tx, table)
	if tdef == nil {
		return nil, fmt.Errorf("table not found: %s", table)
	}
	if isSystemTable(tdef) {
		return nil, fmt.Errorf("cannot change system table %s", table)
	}
	return tdef, nil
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
	if tdef.hasConstraints() && !tx.trusted {
		if mode == btree.MODE_INSERT_ONLY {
			// строка с таким pk уже есть, вставки не будет, и проверять нечего
			// (а то вместо "duplicate key" вылезла бы ошибка внешнего ключа)
			if _, exists := tx.kv.Get(key); exists {
				return false, nil
			}
		}
		if err := checkUnique(tx, tdef, values); err != nil {
			return false, err
		}
		if err := checkParents(tx, tdef, values); err != nil {
			return false, err
		}
	}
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
	switch {
	case req.Added:
		tx.countRow(tdef, 1, 0, 0)
	case req.Updated:
		tx.countRow(tdef, 0, 1, 0)
	}
	return req.Updated, nil
}

func dbDelete(tx *DBTX, tdef *TableDef, rec Record) (bool, error) {
	values, err := checkRecord(tdef, rec, tdef.PKeys())
	if err != nil {
		return false, err
	}
	if !tx.trusted {
		if err := checkChildren(tx, tdef, values[:tdef.PKeys()]); err != nil {
			return false, err
		}
	}
	req := btree.DeleteReq{Key: encodeKey(nil, tdef.Prefixes[0], values[:tdef.PKeys()])}
	if !tx.kv.Del(&req) {
		return false, nil
	}
	old := decodeRow(tdef, values[:tdef.PKeys()], req.Old)
	if err := indexOp(tx, tdef, old, INDEX_DEL); err != nil {
		return false, err
	}
	tx.countRow(tdef, 0, 0, 1)
	return true, nil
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
		switch op {
		case INDEX_ADD:
			if err := indexAdd(tx, tdef, i, values); err != nil {
				return err
			}
		case INDEX_DEL:
			tx.kv.Del(&btree.DeleteReq{Key: indexKey(tdef, i, values)})
		}
	}
	return nil
}

// ключ строки в индексе номер i
func indexKey(tdef *TableDef, i int, values []Value) []byte {
	index := tdef.Indexes[i]
	indexVals := make([]Value, len(index))
	for j, col := range index {
		indexVals[j] = values[slices.Index(tdef.Cols, col)]
	}
	return encodeKey(nil, tdef.Prefixes[i], indexVals)
}

func indexAdd(tx *DBTX, tdef *TableDef, i int, values []Value) error {
	key := indexKey(tdef, i, values)
	_, err := tx.kv.Update(&btree.UpdateReq{Key: key, Val: nil, Mode: btree.MODE_UPSERT})
	return err
}

// префиксы до 100 под служебные таблицы, пользовательские с 100
const TABLE_PREFIX_MIN = 100

// заодно дописывает pk в конец каждого вторичного индекса
func tableDefCheck(tdef *TableDef) error {
	if strings.HasPrefix(tdef.Name, "gitdb_") {
		return fmt.Errorf("table name %s is reserved, gitdb_ is for system tables", tdef.Name)
	}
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

	if err := checkUniqueCols(tdef); err != nil {
		return err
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
	if err := checkForeignKeys(tx, tdef); err != nil {
		return err
	}
	addForeignKeyIndexes(tdef)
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

	prefix, err := allocPrefixes(tx, len(tdef.Indexes))
	if err != nil {
		return err
	}
	for i := range tdef.Indexes {
		tdef.Prefixes = append(tdef.Prefixes, prefix+uint32(i))
	}
	if err := linkParents(tx, tdef); err != nil {
		return err
	}
	if err := saveTableDef(tx, tdef, btree.MODE_INSERT_ONLY); err != nil {
		return err
	}
	tx.countDDL(tdef.Name, "create table")
	return nil
}

// взять count префиксов подряд из счетчика в @meta
func allocPrefixes(tx *DBTX, count int) (uint32, error) {
	prefix := uint32(TABLE_PREFIX_MIN)
	meta := (&Record{}).AddStr("key", []byte("next_prefix"))
	ok, err := dbGet(tx, TDEF_META, meta)
	if err != nil {
		return 0, err
	}
	if ok {
		prefix = binary.LittleEndian.Uint32(meta.Get("val").Str)
		assert(prefix >= TABLE_PREFIX_MIN)
	} else {
		meta.AddStr("val", make([]byte, 4))
	}
	binary.LittleEndian.PutUint32(meta.Get("val").Str, prefix+uint32(count))
	if _, err = dbUpdate(tx, TDEF_META, *meta, btree.MODE_UPSERT); err != nil {
		return 0, err
	}
	return prefix, nil
}

func saveTableDef(tx *DBTX, tdef *TableDef, mode int) error {
	val, err := json.Marshal(tdef)
	assert(err == nil)
	rec := (&Record{}).AddStr("name", []byte(tdef.Name)).AddStr("def", val)
	if _, err = dbUpdate(tx, TDEF_TABLE, *rec, mode); err != nil {
		return err
	}
	tx.tables[tdef.Name] = tdef
	return nil
}

// сколько строк читаем за раз при CREATE INDEX
var indexBatch = 10000

// уже лежащие строки в новый индекс, пачками
// раньше сначала собирали все строки таблицы в память, на 6M строк lineitem это гигабайты
// писать в транзакцию пока по ней идет итератор нельзя (см kv/tx.go), поэтому так:
// читаем пачку, бросаем итератор, пишем ключи, следующую пачку ищем заново после последнего pk
// unique проверяем по самому индексу, как при обычной вставке, а не мапой всех значений
func indexBackfill(tx *DBTX, tdef *TableDef, i int) error {
	sc := Scanner{Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE}
	for {
		if err := dbScan(tx, tdef, &sc); err != nil {
			return err
		}
		var rows [][]Value
		for ; sc.Valid() && len(rows) < indexBatch; sc.Next() {
			var rec Record
			if err := sc.Deref(&rec); err != nil {
				return err
			}
			rows = append(rows, rec.Vals)
		}
		for _, row := range rows {
			if tdef.UniqueLen(i) > 0 {
				if err := checkUniqueIndex(tx, tdef, i, row); err != nil {
					cols := tdef.Indexes[i][:tdef.UniqueLen(i)]
					return fmt.Errorf("could not create unique index, key (%s) is duplicated", strings.Join(cols, ", "))
				}
			}
			if err := indexAdd(tx, tdef, i, row); err != nil {
				return err
			}
		}
		if len(rows) < indexBatch {
			return nil
		}
		last := rows[len(rows)-1]
		sc = Scanner{
			Cmp1: btree.CMP_GT, Key1: Record{Cols: tdef.Indexes[0], Vals: last[:tdef.PKeys()]},
			Cmp2: btree.CMP_LE,
		}
	}
}

// IndexNew добавляет вторичный индекс в уже существующую таблицу
// строки которые уже лежат в таблице надо проиндексировать, иначе индекс будет врать
// unique значит все колонки cols вместе не повторяются
func (tx *DBTX) IndexNew(table string, cols []string, unique bool) error {
	old, err := userTable(tx, table)
	if err != nil {
		return err
	}
	index := slices.Clone(cols)
	if len(index) == 0 {
		return errors.New("empty index")
	}
	for i, col := range index {
		if !slices.Contains(old.Cols, col) || slices.Index(index, col) != i {
			return fmt.Errorf("bad index column: %q", col)
		}
	}
	for _, col := range old.Indexes[0] {
		if !slices.Contains(index, col) {
			index = append(index, col)
		}
	}
	for i, existing := range old.Indexes {
		if slices.Equal(existing, index) && (old.UniqueLen(i) > 0) == unique {
			return fmt.Errorf("index already exists: %v", cols)
		}
	}

	prefix, err := allocPrefixes(tx, 1)
	if err != nil {
		return err
	}
	tdef := *old // копия, кэш старой схемы не портим
	tdef.Indexes = append(slices.Clone(old.Indexes), index)
	tdef.Prefixes = append(slices.Clone(old.Prefixes), prefix)
	if unique || old.UniqueCols != nil {
		tdef.UniqueCols = slices.Clone(old.UniqueCols)
		if tdef.UniqueCols == nil {
			tdef.UniqueCols = make([]int, len(old.Indexes))
		}
		uniqueLen := 0
		if unique {
			uniqueLen = len(cols)
		}
		tdef.UniqueCols = append(tdef.UniqueCols, uniqueLen)
	}
	if err := indexBackfill(tx, &tdef, len(tdef.Indexes)-1); err != nil {
		return err
	}
	if err := saveTableDef(tx, &tdef, btree.MODE_UPDATE_ONLY); err != nil {
		return err
	}
	kind := "create index"
	if unique {
		kind = "create unique index"
	}
	tx.countDDL(table, fmt.Sprintf("%s (%s)", kind, strings.Join(cols, ", ")))
	return nil
}

package table

import (
	"GitDB/btree"
	"GitDB/kv"
)

// DBTX транзакция на уровне таблиц, просто обертка над KVTX
// строка и все ее индексы меняются внутри одной транзакции, так что либо все либо ничего
type DBTX struct {
	kv kv.KVTX
	db *DB
	// если в транзакции создали таблицу, ее схема уже в кэше db.tables
	// при откате кэш надо почистить, а то будет таблица которой нет
	tablesChanged bool
}

func (db *DB) Begin(tx *DBTX) {
	tx.db = db
	tx.tablesChanged = false
	db.kv.Begin(&tx.kv)
}

func (db *DB) Commit(tx *DBTX) error {
	err := db.kv.Commit(&tx.kv)
	if err != nil && tx.tablesChanged {
		db.clearTableCache()
	}
	return err
}

func (db *DB) Abort(tx *DBTX) {
	db.kv.Abort(&tx.kv)
	if tx.tablesChanged {
		db.clearTableCache()
	}
}

func (db *DB) clearTableCache() {
	db.tablesMu.Lock()
	clear(db.tables)
	db.tablesMu.Unlock()
}

// простые операции без явной транзакции, каждая в своей

func (db *DB) Get(table string, rec *Record) (bool, error) {
	var tx DBTX
	db.Begin(&tx)
	defer db.Abort(&tx) // только читаем, коммитить нечего
	return tx.Get(table, rec)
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
	return db.update(func(tx *DBTX) (bool, error) { return tx.Set(table, rec, mode) })
}

func (db *DB) Delete(table string, rec Record) (bool, error) {
	return db.update(func(tx *DBTX) (bool, error) { return tx.Delete(table, rec) })
}

func (db *DB) TableNew(tdef *TableDef) error {
	_, err := db.update(func(tx *DBTX) (bool, error) { return true, tx.TableNew(tdef) })
	return err
}

// ошибка или ничего не поменялось, откатываем, иначе коммит
func (db *DB) update(fn func(tx *DBTX) (bool, error)) (bool, error) {
	var tx DBTX
	db.Begin(&tx)
	changed, err := fn(&tx)
	if err != nil || !changed {
		db.Abort(&tx)
		return false, err
	}
	if err := db.Commit(&tx); err != nil {
		return false, err
	}
	return true, nil
}

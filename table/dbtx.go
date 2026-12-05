package table

import (
	"github.com/Yogksai/gitDB/btree"
	"github.com/Yogksai/gitDB/kv"
)

// DBTX транзакция на уровне таблиц, просто обертка над KVTX
// строка и все ее индексы меняются внутри одной транзакции, так что либо все либо ничего
type DBTX struct {
	kv       kv.KVTX
	db       *DB
	tables   map[string]*TableDef // схемы которые эта транзакция уже читала
	dropped  bool                 // был DROP TABLE, после коммита вывезти мусор (см drop.go)
	changes  []*tableChanges      // что поменяли в каких таблицах, уйдет в gitdb_log (см commits.go)
	message  string               // сообщение коммита, обычно сами запросы
	explicit bool                 // ручной коммит (gitdb_commit), хук ставим в любом режиме
	commitID int64                // id коммита в логе, ставит хук
	trusted  bool                 // откат: итог равен корректному коммиту, UNIQUE и FK не проверяем (restore.go)
}

// tx могут переиспользовать (csv импорт пачками), так что все поля с нуля,
// иначе изменения прошлой пачки посчитались бы в новом коммите еще раз
// DB чья транзакция, виртуальным таблицам в ql нужна сама база (ветки, diff)
func (tx *DBTX) DB() *DB {
	return tx.db
}

func (db *DB) Begin(tx *DBTX) {
	*tx = DBTX{db: db, tables: map[string]*TableDef{}}
	db.kv.Begin(&tx.kv)
}

// после DROP TABLE сносим ключи сразу, ошибка сноса уже не ошибка коммита,
// таблицы нет, а мусор довезет следующий Open
// строка в gitdb_log едет в том же kv коммите что и данные (см commits.go)
func (db *DB) Commit(tx *DBTX) error {
	db.prepareCommit(tx)
	if err := db.kv.Commit(&tx.kv); err != nil {
		return err
	}
	if tx.dropped {
		db.purgeDropped()
	}
	return nil
}

func (db *DB) Abort(tx *DBTX) {
	db.kv.Abort(&tx.kv)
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

func (db *DB) IndexNew(table string, cols []string, unique bool) error {
	_, err := db.update(func(tx *DBTX) (bool, error) { return true, tx.IndexNew(table, cols, unique) })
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

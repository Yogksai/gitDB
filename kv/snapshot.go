package kv

import (
	"encoding/binary"
	"errors"
	"slices"
)

// Снимки для AS OF
//
// copy-on-write и так не трогает старые деревья, ломает их только free list:
// коммит 5 освободил страницу, коммит 6 ее забрал и записал свое, дерево версии 4 теперь мусор
//
// защита от этого уже есть, для открытых транзакций: free list не отдает страницу,
// которую освободили после версии самого старого читателя (см freelist.go popHead)
// так что хранимый снимок это просто вечный читатель, oldestVersion учитывает самый старый снимок
//
// снимок делаем на каждый коммит с хуком (то есть на каждую строку gitdb_log), храним последние keep
// корень каждой версии лежит в каталоге (версия -> корень, см catalog.go)
//
// цена: пока снимок в окне, ни одна страница освобожденная после него не переиспользуется,
// файл растет как с транзакцией которую забыли закрыть, отпускает когда снимок выпал из окна

const KEEP_ALL = -1 // хранить все снимки, файл растет на каждую запись

var ErrNoSnapshot = errors.New("this version is not kept")
var ErrReadOnly = errors.New("cannot write in a read-only transaction")

// big endian, чтобы порядок ключей совпал с порядком версий
func snapKey(version uint64) []byte {
	return binary.BigEndian.AppendUint64(nil, version)
}

// оставить последние keep и снимки последних коммитов веток (heads), их держим всегда:
// от них считается что не закоммичено и на них откатывается gitdb_restore(). окно общее на все ветки,
// и без этого десяток коммитов в test выталкивал бы последний коммит main
func cutWindow(versions []uint64, keep int, heads []uint64) []uint64 {
	if keep == KEEP_ALL || len(versions) <= keep {
		return versions
	}
	cut := len(versions) - keep
	return slices.DeleteFunc(versions, func(version uint64) bool {
		if cut <= 0 {
			return false
		}
		cut--
		return !slices.Contains(heads, version)
	})
}

// снимки последних коммитов всех веток
func (db *KV) heads() []uint64 {
	heads := []uint64{db.headSnap}
	for _, ref := range db.branches {
		heads = append(heads, ref.snap)
	}
	return heads
}

func (db *KV) cutSnapshots() {
	db.snapshots = cutWindow(db.snapshots, db.keep, db.heads())
}

// SetKeep сколько последних снимков хранить, 0 ни одного, KEEP_ALL все, только в памяти
// (сохранить в базу это SaveKeep). лишние выпадают сразу, их страницы free list начнет отдавать
// со следующего коммита, а из каталога их уберет следующий коммит (trimCatalog)
func (db *KV) SetKeep(keep int) {
	db.mutex.Lock()
	defer db.mutex.Unlock()
	db.keep = keep
	db.cutSnapshots()
}

// Snapshots версии которые сейчас можно открыть через BeginAt, копия
func (db *KV) Snapshots() []uint64 {
	db.mutex.Lock()
	defer db.mutex.Unlock()
	return slices.Clone(db.snapshots)
}

// в Commit после того как pending влили, корень основного дерева это уже новая версия
// снимок пишем даже при keep 0: это теперь последний коммит ветки, его держим всегда (cutWindow)
func addSnapshot(db *KV, version uint64) {
	db.catalog.Insert(snapKey(version), putU64s(db.tree.Root))
	db.snapshots = append(db.snapshots, version)
	db.setHeadSnap(version)
	db.cutSnapshots()
}

// корень версии, если она еще в окне
func snapshotRoot(db *KV, version uint64) (uint64, bool) {
	if _, ok := slices.BinarySearch(db.snapshots, version); !ok {
		return 0, false
	}
	val, ok := db.catalog.Get(snapKey(version))
	assert(ok)
	return u64(val, 0), true
}

// BeginAt транзакция только на чтение, видит базу как она была после коммита version
// пока она открыта, ее версия сидит в ongoing и страницы не отдаются, даже если окно уехало
func (db *KV) BeginAt(tx *KVTX, version uint64) error {
	db.mutex.Lock()
	defer db.mutex.Unlock()
	root, ok := snapshotRoot(db, version)
	if !ok {
		return ErrNoSnapshot
	}
	db.begin(tx, root, version)
	tx.readOnly = true
	return nil
}

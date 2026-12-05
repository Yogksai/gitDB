package kv

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/Yogksai/gitDB/btree"
)

// Каталог, маленькое дерево рядом с основным, его корень в мете (snap_root)
// туда кладем все что про версии, а не про данные:
//
//	| ключ                  | значение              | что это                                   |
//	| 8B версия             | 8B корень             | снимок для AS OF (snapshot.go)             |
//	| fa                    | 8B версия             | снимок последнего коммита текущей ветки    |
//	| fb имяA 00 имяB       | 8B корень + 8B версия | общая точка пары веток (merge.go)          |
//	| fc "keep"             | 8B окно               | сколько снимков хранить                    |
//	| fc имя                | 8B значение           | настройки сверху (commit_mode)             |
//	| fd 8B until           | 8B pin                | точка удаленной ветки, пока ее снимки живы |
//	| fe                    | 8B pin + имя          | текущая ветка (branch.go)                  |
//	| ff имя                | корень, pin, снимок   | остальные ветки (снимок последнего коммита) |
//
// версии ключом в big endian и меньше 2^56, так что начинаются с 00 и идут первыми по порядку
// в основное дерево это класть нельзя: оно свое у каждой ветки, а вставка снимка
// поменяла бы тот самый корень, который сохраняем

const (
	CATALOG_HEAD_SNAP = 0xfa
	CATALOG_BASE      = 0xfb
	CATALOG_KEEP      = 0xfc
	CATALOG_GHOST     = 0xfd
	CATALOG_HEAD      = 0xfe
	CATALOG_BRANCH    = 0xff
)

const DEFAULT_BRANCH = "main"

var keepKey = []byte{CATALOG_KEEP, 'k', 'e', 'e', 'p'}

func isSnapshotKey(key []byte) bool {
	return len(key) == 8 && key[0] == 0
}

func u64(data []byte, i int) uint64 {
	return binary.LittleEndian.Uint64(data[8*i:])
}

func putU64s(vals ...uint64) []byte {
	var out []byte
	for _, val := range vals {
		out = binary.LittleEndian.AppendUint64(out, val)
	}
	return out
}

// все что в каталоге в память: при Open, после упавшей записи и после VACUUM (номера страниц другие)
// окно, если его нет в каталоге, остается каким было в памяти (его мог поставить SetKeep)
func loadCatalog(db *KV) {
	db.snapshots = db.snapshots[:0]
	db.keepSaved = false
	db.branch, db.branchPin, db.headSnap = DEFAULT_BRANCH, 0, 0
	db.settings = map[string]uint64{}
	db.bases = map[branchPair]mergeBase{}
	db.branches = map[string]branchRef{}
	db.ghosts = nil
	for iter := db.catalog.Seek(nil, btree.CMP_GT); iter.Valid(); iter.Next() {
		key, val := iter.Deref()
		switch {
		case isSnapshotKey(key):
			db.snapshots = append(db.snapshots, binary.BigEndian.Uint64(key))
		case bytes.Equal(key, keepKey):
			db.keep, db.keepSaved = int(int64(u64(val, 0))), true
		case key[0] == CATALOG_KEEP:
			db.settings[string(key[1:])] = u64(val, 0)
		case key[0] == CATALOG_HEAD_SNAP:
			db.headSnap = u64(val, 0)
		case key[0] == CATALOG_GHOST:
			db.ghosts = append(db.ghosts, ghostPin{until: binary.BigEndian.Uint64(key[1:]), pin: u64(val, 0)})
		case key[0] == CATALOG_BASE:
			db.bases[pairOfKey(key)] = mergeBase{root: u64(val, 0), version: u64(val, 1)}
		case key[0] == CATALOG_HEAD:
			db.branch, db.branchPin = string(val[8:]), u64(val, 0)
		case key[0] == CATALOG_BRANCH:
			ref := branchRef{root: u64(val, 0), pin: u64(val, 1)}
			if len(val) >= 24 { // до ручных коммитов снимок ветки не хранили
				ref.snap = u64(val, 2)
			}
			db.branches[string(key[1:])] = ref
		}
	}
	db.cutSnapshots()
}

// выкинуть из каталога снимки, которые выпали из окна, и точки удаленных веток,
// у которых в окне больше нет снимков. ключи сначала собираем, писать пока идет итератор нельзя
func trimCatalog(db *KV) {
	var stale [][]byte
	for iter := db.catalog.Seek(nil, btree.CMP_GT); iter.Valid(); iter.Next() {
		key, _ := iter.Deref()
		if !isSnapshotKey(key) || (len(db.snapshots) > 0 && binary.BigEndian.Uint64(key) >= db.snapshots[0]) {
			break
		}
		stale = append(stale, bytes.Clone(key))
	}
	live := db.ghosts[:0]
	for _, ghost := range db.ghosts {
		// снимки удаленной ветки все <= until, если самый старый в окне новее, их больше нет
		if len(db.snapshots) == 0 || db.snapshots[0] > ghost.until {
			stale = append(stale, ghostKey(ghost.until))
		} else {
			live = append(live, ghost)
		}
	}
	db.ghosts = live
	for _, key := range stale {
		db.catalog.Delete(key)
	}
}

// служебная запись без данных (ветки, окно), под мьютексом
// порядок как в Commit: старая мета для отката, поменять, записать в две фазы
// версию двигаем, освобожденные страницы каталога помечены ею
func (db *KV) catalogCommit(change func()) error {
	meta := saveMeta(db)
	db.free.curVersion = db.version + 1
	db.free.oldestReader = db.oldestVersion()
	change()
	trimCatalog(db)
	db.releaseReuse()
	db.version++
	if err := updateOrRevert(db, meta); err != nil {
		loadCatalog(db)
		return err
	}
	return nil
}

// SaveKeep окно снимков в каталог, одно на всю базу (не на ветку)
func (db *KV) SaveKeep(keep int) error {
	if keep < 0 && keep != KEEP_ALL {
		return errors.New("bad keep")
	}
	db.mutex.Lock()
	defer db.mutex.Unlock()
	old := db.keep
	defer func() {
		if !db.keepSaved || db.keep != keep { // запись упала, каталог откатился
			db.keep = old
		}
	}()
	return db.catalogCommit(func() {
		db.catalog.Insert(keepKey, putU64s(uint64(int64(keep))))
		db.keep, db.keepSaved = keep, true
		db.cutSnapshots()
	})
}

// SaveSetting настройка уровня выше (table), лежит в каталоге, одна на всю базу
func (db *KV) SaveSetting(name string, val uint64) error {
	assert(name != "keep" && name != "")
	db.mutex.Lock()
	defer db.mutex.Unlock()
	return db.catalogCommit(func() {
		db.settings[name] = val
		db.catalog.Insert(append([]byte{CATALOG_KEEP}, name...), putU64s(val))
	})
}

func (db *KV) Setting(name string) (uint64, bool) {
	db.mutex.Lock()
	defer db.mutex.Unlock()
	val, ok := db.settings[name]
	return val, ok
}

// Keep окно и лежит ли оно в каталоге (если нет, это просто KEEP_ALL по умолчанию)
func (db *KV) Keep() (int, bool) {
	db.mutex.Lock()
	defer db.mutex.Unlock()
	return db.keep, db.keepSaved
}

// для VACUUM, все пары каталога с корнями уже в новом файле
// снимки берем из памяти, а не из дерева: там могут остаться выпавшие из окна, их страницы чужие
// общая точка пары сама по себе не корень живого дерева, ее не копируем, а только смотрим куда переехала
// (movedRoot): если ни от одного живого корня до нее не дойти, ни одна ветка с ней уже не совпадет,
// такую пару просто выкидываем, merge тогда скажет что ветки разошлись
func catalogEntries(db *KV, moveRoot func(uint64) (uint64, error), movedRoot func(uint64) uint64) ([][2][]byte, error) {
	var entries [][2][]byte
	for _, version := range db.snapshots {
		old, _ := snapshotRoot(db, version)
		root, err := moveRoot(old)
		if err != nil {
			return nil, err
		}
		entries = append(entries, [2][]byte{snapKey(version), putU64s(root)})
	}
	if db.keepSaved {
		entries = append(entries, [2][]byte{keepKey, putU64s(uint64(int64(db.keep)))})
	}
	for _, ghost := range db.ghosts {
		entries = append(entries, [2][]byte{ghostKey(ghost.until), putU64s(ghost.pin)})
	}
	for name, val := range db.settings {
		entries = append(entries, [2][]byte{append([]byte{CATALOG_KEEP}, name...), putU64s(val)})
	}
	if db.headSnap != 0 {
		entries = append(entries, [2][]byte{{CATALOG_HEAD_SNAP}, putU64s(db.headSnap)})
	}
	entries = append(entries, [2][]byte{{CATALOG_HEAD}, append(putU64s(db.branchPin), db.branch...)})
	roots := map[string]uint64{}
	for name, ref := range db.branches {
		root, err := moveRoot(ref.root)
		if err != nil {
			return nil, err
		}
		roots[name] = root
	}
	for name, ref := range db.branches {
		entries = append(entries, [2][]byte{branchKey(name), putU64s(roots[name], ref.pin, ref.snap)})
	}
	// все живые корни уже скопированы, теперь общие точки
	for pair, base := range db.bases {
		if root := movedRoot(base.root); root != 0 {
			entries = append(entries, [2][]byte{pair.key(), putU64s(root, base.version)})
		}
	}
	return entries, nil
}

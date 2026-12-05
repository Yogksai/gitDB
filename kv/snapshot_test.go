package kv

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"

	"github.com/Yogksai/gitDB/btree"
)

// коммит со снимком, как это делает таблица для gitdb_log
// хук пишет ключ ~log, чтобы было что вливать вместе с данными
func snapCommit(t *testing.T, db *KV, change func(tx *KVTX)) uint64 {
	t.Helper()
	var tx KVTX
	db.Begin(&tx)
	change(&tx)
	var version uint64
	tx.SetCommitHook(func(v uint64, _ *btree.BTree) ([]byte, []byte, error) {
		version = v
		return []byte("~log"), fmt.Appendf(nil, "%d", v), nil
	})
	if err := db.Commit(&tx); err != nil {
		t.Fatal(err)
	}
	return version
}

func readAt(t *testing.T, db *KV, version uint64, key string) (string, bool) {
	t.Helper()
	var tx KVTX
	if err := db.BeginAt(&tx, version); err != nil {
		t.Fatalf("BeginAt(%d): %v", version, err)
	}
	defer db.Abort(&tx)
	val, ok := tx.Get([]byte(key))
	return string(val), ok
}

func TestSnapshotRead(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()

	v1 := snapCommit(t, db, func(tx *KVTX) { put(tx, "a", "1"); put(tx, "b", "1") })
	v2 := snapCommit(t, db, func(tx *KVTX) { put(tx, "a", "2") })
	db.Set([]byte("c"), []byte("без снимка")) // обычный коммит, снимка нет
	snapCommit(t, db, func(tx *KVTX) { tx.Del(&btree.DeleteReq{Key: []byte("b")}) })

	if val, _ := readAt(t, db, v1, "a"); val != "1" {
		t.Fatalf("в версии %d a=%q", v1, val)
	}
	if val, ok := readAt(t, db, v1, "b"); !ok || val != "1" {
		t.Fatal("удаленный потом ключ не виден в старой версии")
	}
	if val, _ := readAt(t, db, v2, "a"); val != "2" {
		t.Fatalf("в версии %d a=%q", v2, val)
	}
	if _, ok := readAt(t, db, v2, "c"); ok {
		t.Fatal("старая версия видит ключ из будущего")
	}

	var tx KVTX
	if err := db.BeginAt(&tx, v2+1); !errors.Is(err, ErrNoSnapshot) {
		t.Fatalf("версия без снимка открылась: %v", err)
	}
	if err := db.BeginAt(&tx, v1); err != nil {
		t.Fatal(err)
	}
	put(&tx, "a", "в прошлое")
	if err := db.Commit(&tx); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("запись в снимок прошла: %v", err)
	}
	if len(db.ongoing) != 0 {
		t.Fatal("транзакция осталась висеть")
	}
}

// случайные изменения, на каждую версию эталонная мапа
// страниц много и они переиспользуются, так что снимок сломается если free list отдаст его страницу
func TestSnapshotFuzz(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	const keep = 15
	db.SetKeep(keep)
	rng := rand.New(rand.NewSource(1))
	model := map[string]string{}
	models := map[uint64]map[string]string{}
	var versions []uint64

	for round := range 120 {
		version := snapCommit(t, db, func(tx *KVTX) {
			for range 40 {
				key := fmt.Sprintf("k%03d", rng.Intn(300))
				if rng.Intn(4) == 0 {
					tx.Del(&btree.DeleteReq{Key: []byte(key)})
					delete(model, key)
				} else {
					val := fmt.Sprintf("%d-%s", round, bytes.Repeat([]byte("x"), rng.Intn(400)))
					put(tx, key, val)
					model[key] = val
				}
			}
		})
		models[version] = maps(model)
		versions = append(versions, version)

		for i := max(0, len(versions)-keep); i < len(versions); i++ {
			checkSnapshot(t, db, versions[i], models[versions[i]])
		}
	}
	var tx KVTX
	if err := db.BeginAt(&tx, versions[len(versions)-keep-1]); !errors.Is(err, ErrNoSnapshot) {
		t.Fatalf("выпавший из окна снимок открылся: %v", err)
	}
	if got := db.Snapshots(); len(got) != keep {
		t.Fatalf("в окне %d снимков, ждали %d", len(got), keep)
	}
}

func maps(src map[string]string) map[string]string {
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// снимок целиком равен мапе, ни лишнего ни недостающего
func checkSnapshot(t *testing.T, db *KV, version uint64, want map[string]string) {
	t.Helper()
	var tx KVTX
	if err := db.BeginAt(&tx, version); err != nil {
		t.Fatalf("BeginAt(%d): %v", version, err)
	}
	defer db.Abort(&tx)
	count := 0
	for iter := tx.Seek([]byte("k"), btree.CMP_GE, []byte("l"), btree.CMP_LT); iter.Valid(); iter.Next() {
		key, val := iter.Deref()
		if bytes.Compare(key, []byte("l")) >= 0 {
			break // конец диапазона итератор сам не проверяет
		}
		if want[string(key)] != string(val) {
			t.Fatalf("версия %d: %s=%.20q, ждали %.20q", version, key, val, want[string(key)])
		}
		count++
	}
	if count != len(want) {
		t.Fatalf("версия %d: %d ключей, ждали %d", version, count, len(want))
	}
}

// с окном файл в устойчивом режиме перестает расти, со всеми снимками растет
func TestSnapshotWindowReusesPages(t *testing.T) {
	grow := func(keep int) (uint64, uint64) {
		db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
		defer db.Close()
		db.SetKeep(keep)
		round := 0
		rewrite := func() {
			round++ // значение каждый раз новое, одинаковое дерево не перезаписывает
			val := fmt.Sprint(round, bytes.Repeat([]byte("v"), 500))
			snapCommit(t, db, func(tx *KVTX) {
				for i := range 100 {
					put(tx, fmt.Sprintf("k%03d", i), val)
				}
			})
		}
		for range 30 {
			rewrite()
		}
		warm := db.page.flushed
		for range 60 {
			rewrite()
		}
		return warm, db.page.flushed
	}
	if warm, after := grow(5); after > warm+warm/10 {
		t.Fatalf("окно 5: файл растет %d -> %d страниц", warm, after)
	}
	if warm, after := grow(KEEP_ALL); after < warm*2 {
		t.Fatalf("все снимки: файл почти не вырос %d -> %d, страницы снимков отдали?", warm, after)
	}
	if warm, after := grow(0); after > warm+warm/10 {
		t.Fatalf("без снимков: файл растет %d -> %d страниц", warm, after)
	}
}

// снимки переживают переоткрытие, уменьшенное окно чистит дерево snaps на следующем коммите
func TestSnapshotPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openKV(t, path)
	var versions []uint64
	for i := range 5 {
		versions = append(versions, snapCommit(t, db, func(tx *KVTX) { put(tx, "a", fmt.Sprint(i)) }))
	}
	db.Close()

	db = openKV(t, path)
	if got := db.Snapshots(); len(got) != 5 {
		t.Fatalf("после переоткрытия %d снимков", len(got))
	}
	for i, version := range versions {
		if val, _ := readAt(t, db, version, "a"); val != fmt.Sprint(i) {
			t.Fatalf("версия %d: a=%q", version, val)
		}
	}
	db.SetKeep(2)
	db.Set([]byte("b"), []byte("1")) // любой коммит выкидывает лишнее из snaps
	db.Close()

	db = openKV(t, path)
	defer db.Close()
	if got := db.Snapshots(); len(got) != 2 || got[0] != versions[3] {
		t.Fatalf("после окна 2 и переоткрытия снимки %v", got)
	}
}

// запись упала, список снимков откатывается вместе с метой
func TestSnapshotRevert(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	v1 := snapCommit(t, db, func(tx *KVTX) { put(tx, "a", "1") })

	saved, _ := syscall.Dup(db.fd)
	syscall.Close(db.fd)
	var tx KVTX
	db.Begin(&tx)
	put(&tx, "a", "2")
	tx.SetCommitHook(func(v uint64, _ *btree.BTree) ([]byte, []byte, error) { return []byte("~log"), nil, nil })
	if err := db.Commit(&tx); err == nil {
		t.Fatal("коммит с закрытым fd прошел")
	}
	if got := db.Snapshots(); len(got) != 1 || got[0] != v1 {
		t.Fatalf("после отката снимки %v", got)
	}
	syscall.Dup2(saved, db.fd)
	syscall.Close(saved)
	v2 := snapCommit(t, db, func(tx *KVTX) { put(tx, "a", "3") })
	if val, _ := readAt(t, db, v1, "a"); val != "1" {
		t.Fatalf("v1 a=%q", val)
	}
	if val, _ := readAt(t, db, v2, "a"); val != "3" {
		t.Fatalf("v2 a=%q", val)
	}
}

// файл в формате 003 (мета 72 байта, снимков нет) открывается, дальше пишется 004
func TestSnapshotOldFormat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openKV(t, path)
	db.Set([]byte("a"), []byte("1"))
	db.Close()

	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	meta := make([]byte, META_SIZE)
	file.ReadAt(meta, 0)
	copy(meta, DB_SIG_003)
	clear(meta[72:])
	file.WriteAt(meta, 0)
	file.Close()

	db = openKV(t, path)
	defer db.Close()
	if val, _ := db.Get([]byte("a")); string(val) != "1" {
		t.Fatal("старый файл не читается")
	}
	version := snapCommit(t, db, func(tx *KVTX) { put(tx, "a", "2") })
	if val, _ := readAt(t, db, version, "a"); val != "2" {
		t.Fatal("снимок в старом файле не работает")
	}
}

// VACUUM переносит снимки, общие страницы копирует один раз
func TestSnapshotVacuum(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	db.SetKeep(10)
	model := map[string]string{}
	models := map[uint64]map[string]string{}
	val := string(bytes.Repeat([]byte("v"), 300))
	for round := range 30 {
		version := snapCommit(t, db, func(tx *KVTX) {
			for i := range 20 {
				key := fmt.Sprintf("k%03d", (round*20+i)%400)
				put(tx, key, fmt.Sprint(round, val))
				model[key] = fmt.Sprint(round, val)
			}
		})
		models[version] = maps(model)
	}
	stats, err := db.Vacuum()
	if err != nil {
		t.Fatal(err)
	}
	if stats.PagesAfter >= stats.PagesBefore {
		t.Fatalf("vacuum не уменьшил файл %d -> %d", stats.PagesBefore, stats.PagesAfter)
	}
	snapshots := db.Snapshots()
	if len(snapshots) != 10 {
		t.Fatalf("после vacuum %d снимков", len(snapshots))
	}
	for _, version := range snapshots {
		checkSnapshot(t, db, version, models[version])
	}
	// после vacuum все работает как обычно, и снимки дальше копятся
	version := snapCommit(t, db, func(tx *KVTX) { put(tx, "k000", "new") })
	model["k000"] = "new"
	checkSnapshot(t, db, version, model)
	checkSnapshot(t, db, snapshots[1], models[snapshots[1]])
}

// читатели старых версий параллельно с писателями, под -race
// и история для конфликтов не копится из за снимков
func TestSnapshotConcurrent(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	first := snapCommit(t, db, func(tx *KVTX) { put(tx, "a", "first") })

	var wg sync.WaitGroup
	for w := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 20 {
				var tx KVTX
				db.Begin(&tx)
				put(&tx, fmt.Sprintf("w%d-%d", w, i), "x")
				tx.SetCommitHook(func(v uint64, _ *btree.BTree) ([]byte, []byte, error) {
					return fmt.Appendf(nil, "~log%d", v), nil, nil
				})
				if err := db.Commit(&tx); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				var tx KVTX
				if err := db.BeginAt(&tx, first); err != nil {
					t.Error(err)
					return
				}
				if val, _ := tx.Get([]byte("a")); string(val) != "first" {
					t.Errorf("снимок видит a=%q", val)
				}
				db.Abort(&tx)
			}
		}()
	}
	wg.Wait()
	// последний коммит дописывает себя в историю уже после txDone, ее режет следующий txDone
	var tx KVTX
	db.Begin(&tx)
	db.Abort(&tx)
	if len(db.history) != 0 {
		t.Fatalf("история конфликтов не режется: %d", len(db.history))
	}
}

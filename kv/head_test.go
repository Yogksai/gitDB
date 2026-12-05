package kv

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Yogksai/gitDB/btree"
)

// коммит с хуком, как строка gitdb_log: дает снимок и становится последним коммитом ветки
func hookedCommit(t *testing.T, db *KV, key, val string) uint64 {
	t.Helper()
	var tx KVTX
	db.Begin(&tx)
	if key != "" {
		put(&tx, key, val)
	}
	var id uint64
	tx.SetCommitHook(func(version uint64, _ *btree.BTree) ([]byte, []byte, error) {
		id = version
		return []byte(fmt.Sprint("log", version)), []byte("x"), nil
	})
	if err := db.Commit(&tx); err != nil {
		t.Fatal(err)
	}
	return id
}

// снимок последнего коммита каждой ветки держим вне окна: окно общее, коммиты test выталкивали бы main
func TestHeadSnapshotKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openKV(t, path)
	db.SetKeep(2)
	mainHead := hookedCommit(t, db, "a", "1")
	if err := db.CreateBranch("test"); err != nil {
		t.Fatal(err)
	}
	if err := db.Checkout("test"); err != nil {
		t.Fatal(err)
	}
	var testHead uint64
	for i := range 6 {
		testHead = hookedCommit(t, db, fmt.Sprint("t", i), "v")
	}
	db.Set([]byte("dirty"), []byte("1")) // незакоммиченное: без хука снимка нет
	check := func(when string) {
		t.Helper()
		snaps := db.Snapshots()
		if !slices.Contains(snaps, mainHead) || !slices.Contains(snaps, testHead) || len(snaps) != 3 {
			t.Fatalf("%s: снимки %v, головы main %d test %d", when, snaps, mainHead, testHead)
		}
		for branch, want := range map[string]uint64{"main": mainHead, "test": testHead} {
			if got, err := db.HeadSnapshot(branch); err != nil || got != want {
				t.Fatalf("%s: голова %s %d %v, ждали %d", when, branch, got, err, want)
			}
		}
		var tx KVTX
		if err := db.BeginAt(&tx, mainHead); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if val, ok := tx.Get([]byte("a")); !ok || string(val) != "1" {
			t.Fatalf("%s: снимок main испорчен", when)
		}
		db.Abort(&tx)
	}
	check("после коммитов")
	if err := db.SaveSetting("mode", 2); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Vacuum(); err != nil {
		t.Fatal(err)
	}
	check("после vacuum")
	db.Close()

	db = openKV(t, path)
	defer db.Close()
	db.SetKeep(2)
	check("после переоткрытия")
	if val, ok := db.Setting("mode"); !ok || val != 2 {
		t.Fatalf("настройка %d %v", val, ok)
	}
	// checkout меняет голову, у main она своя
	if err := db.Checkout("main"); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.HeadSnapshot("main"); got != mainHead {
		t.Fatalf("после checkout голова main %d", got)
	}
	db.SetKeep(0)
	if snaps := db.Snapshots(); len(snaps) != 2 {
		t.Fatalf("при keep 0 остались %v, ждали две головы", snaps)
	}
}

package kv

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

func mustMerge(t *testing.T, db *KV, name string, want MergeResult) {
	t.Helper()
	got, err := db.MergeFF(name)
	if err != nil {
		t.Fatalf("merge %s: %v", name, err)
	}
	if got != want {
		t.Fatalf("merge %s: %v, ждали %v", name, got, want)
	}
}

// test впереди main, main не менялась: main берет корень test
func TestMergeFastForward(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openKV(t, path)
	db.Set([]byte("k1"), []byte("main"))
	db.CreateBranch("test")
	mustCheckout(t, db, "test")
	db.Set([]byte("k1"), []byte("test"))
	db.Set([]byte("k2"), []byte("test"))
	mustCheckout(t, db, "main")
	mustMerge(t, db, "test", MERGE_FAST_FORWARD)
	want := map[string]string{"k1": "test", "k2": "test"}
	checkBranch(t, db, "main", want)
	checkBranch(t, db, "test", want)
	mustMerge(t, db, "test", MERGE_UP_TO_DATE)

	// еще раз, общая точка сдвинулась на прошлый merge
	mustCheckout(t, db, "test")
	db.Set([]byte("k3"), []byte("test"))
	mustCheckout(t, db, "main")
	db.Close()
	db = openKV(t, path) // общие точки переживают переоткрытие
	defer db.Close()
	mustMerge(t, db, "test", MERGE_FAST_FORWARD)
	checkBranch(t, db, "main", map[string]string{"k1": "test", "k2": "test", "k3": "test"})

	// обе поменялись
	db.Set([]byte("k1"), []byte("main again"))
	mustCheckout(t, db, "test")
	db.Set([]byte("k1"), []byte("test again"))
	if _, err := db.MergeFF("main"); !errors.Is(err, ErrDiverged) {
		t.Fatalf("разошлись, а merge: %v", err)
	}
	if _, err := db.MergeFF("test"); err == nil {
		t.Fatal("merge сама в себя")
	}
}

// test отстала: в нее ничего не писали, а main ушла вперед, test догоняет
func TestMergeCatchUp(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	db.Set([]byte("k1"), []byte("v1"))
	db.CreateBranch("test")
	db.Set([]byte("k1"), []byte("v2"))
	mustCheckout(t, db, "test")
	mustMerge(t, db, "main", MERGE_FAST_FORWARD)
	checkBranch(t, db, "test", map[string]string{"k1": "v2"})
	// main в test уже есть, наоборот тоже
	mustMerge(t, db, "main", MERGE_UP_TO_DATE)
	mustCheckout(t, db, "main")
	mustMerge(t, db, "test", MERGE_UP_TO_DATE)
}

// ветка от ветки: общая точка b с main наследуется от a
func TestMergeInheritedBase(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	db.Set([]byte("k1"), []byte("v1"))
	db.CreateBranch("a")
	mustCheckout(t, db, "a")
	db.CreateBranch("b") // b == a == main
	mustCheckout(t, db, "b")
	db.Set([]byte("k2"), []byte("b"))
	mustCheckout(t, db, "main")
	mustMerge(t, db, "b", MERGE_FAST_FORWARD)
	// a не менялась с тех пор как от нее ушли, main ее уже содержит
	mustMerge(t, db, "a", MERGE_UP_TO_DATE)
	// a догоняет main
	mustCheckout(t, db, "a")
	mustMerge(t, db, "main", MERGE_FAST_FORWARD)
	checkBranch(t, db, "a", map[string]string{"k1": "v1", "k2": "b"})
}

func TestMergeBusy(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	db.CreateBranch("test")
	mustCheckout(t, db, "test")
	db.Set([]byte("k1"), []byte("v"))
	mustCheckout(t, db, "main")
	var tx KVTX
	db.Begin(&tx)
	if _, err := db.MergeFF("test"); !errors.Is(err, ErrMergeBusy) {
		t.Fatalf("merge при открытой транзакции: %v", err)
	}
	db.Abort(&tx)
	mustMerge(t, db, "test", MERGE_FAST_FORWARD)
}

// после merge страницы переиспользуются как надо: много раундов
// пишем в test, вливаем в main, удаляем и создаем test заново, все сверяется с моделью
func TestMergeFuzz(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	db.SetKeep(3)
	model := map[string]string{}
	write := func(round int) {
		var tx KVTX
		db.Begin(&tx)
		for i := range 40 {
			key := fmt.Sprintf("k%03d", (round*7+i*13)%200)
			val := fmt.Sprintf("%d-%d-%0200d", round, i, 0)
			put(&tx, key, val)
			model[key] = val
		}
		if err := db.Commit(&tx); err != nil {
			t.Fatal(err)
		}
	}
	for round := range 60 {
		db.CreateBranch("test")
		mustCheckout(t, db, "test")
		write(round)
		mainModel := map[string]string{}
		for k, v := range model {
			mainModel[k] = v
		}
		mustCheckout(t, db, "main")
		mustMerge(t, db, "test", MERGE_FAST_FORWARD)
		checkBranch(t, db, "main", mainModel)
		if err := db.DropBranch("test"); err != nil {
			t.Fatal(err)
		}
		write(1000 + round) // одна ветка, страницы снова переиспользуются
		checkBranch(t, db, "main", model)
		if round == 30 {
			if _, err := db.Vacuum(); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// VACUUM переносит общие точки, merge после него работает
func TestMergeAfterVacuum(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	for i := range 50 {
		db.Set(fmt.Appendf(nil, "k%03d", i), bytes.Repeat([]byte("v"), 500))
	}
	db.CreateBranch("test")
	mustCheckout(t, db, "test")
	db.Set([]byte("k001"), []byte("test"))
	mustCheckout(t, db, "main")
	if _, err := db.Vacuum(); err != nil {
		t.Fatal(err)
	}
	mustMerge(t, db, "test", MERGE_FAST_FORWARD)
	if val, _ := db.Get([]byte("k001")); string(val) != "test" {
		t.Fatalf("k001=%q", val)
	}
}

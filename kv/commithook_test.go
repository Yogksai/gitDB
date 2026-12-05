package kv

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/Yogksai/gitDB/btree"
)

// хук видит номер своей версии и дерево с прошлыми коммитами, его пара ложится вместе с данными
func TestCommitHook(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()

	commit := func(key string) error {
		var tx KVTX
		db.Begin(&tx)
		put(&tx, key, "data")
		tx.SetCommitHook(func(version uint64, committed *btree.BTree) ([]byte, []byte, error) {
			prev, _ := committed.Get([]byte("last"))
			return []byte("last"), fmt.Appendf(nil, "%d after %s", version, prev), nil
		})
		return db.Commit(&tx)
	}
	if err := commit("a"); err != nil {
		t.Fatal(err)
	}
	if err := commit("b"); err != nil {
		t.Fatal(err)
	}
	val, _ := db.Get([]byte("last"))
	if want := fmt.Sprintf("%d after %d after ", db.version, db.version-1); string(val) != want {
		t.Fatalf("хук записал %q, ждали %q", val, want)
	}
}

// хук упал, значит нет ни данных ни пары, а транзакция закрыта
func TestCommitHookError(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	var tx KVTX
	db.Begin(&tx)
	put(&tx, "a", "data")
	boom := errors.New("boom")
	tx.SetCommitHook(func(uint64, *btree.BTree) ([]byte, []byte, error) { return nil, nil, boom })
	if err := db.Commit(&tx); !errors.Is(err, boom) {
		t.Fatalf("ждали ошибку хука, получили %v", err)
	}
	if _, ok := db.Get([]byte("a")); ok {
		t.Fatal("данные доехали, хотя хук упал")
	}
	if len(db.ongoing) != 0 {
		t.Fatal("транзакция осталась висеть в ongoing")
	}
}

// пустая транзакция и конфликт хук не зовут
func TestCommitHookSkipped(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	called := false
	hook := func(uint64, *btree.BTree) ([]byte, []byte, error) {
		called = true
		return []byte("hook"), nil, nil
	}

	// пустая транзакция с хуком это ручной коммит: данные уже в дереве, хук кладет только свою пару
	var empty KVTX
	db.Begin(&empty)
	empty.SetCommitHook(hook)
	if err := db.Commit(&empty); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("хук пустой транзакции не позвали")
	}
	called = false

	var loser KVTX
	db.Begin(&loser)
	loser.Get([]byte("x"))
	db.Set([]byte("x"), []byte("someone else"))
	put(&loser, "y", "1")
	loser.SetCommitHook(hook)
	if err := db.Commit(&loser); !errors.Is(err, ErrConflict) {
		t.Fatalf("ждали конфликт, получили %v", err)
	}
	if called {
		t.Fatal("хук позвали при конфликте")
	}
}

package kv

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/Yogksai/gitDB/btree"
)

func TestKVTXCommitAbort(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openKV(t, path)

	var tx KVTX
	db.Begin(&tx)
	for i := 0; i < 100; i++ {
		tx.Update(&btree.UpdateReq{Key: []byte(fmt.Sprint("k", i)), Val: []byte("v")})
	}
	if err := db.Commit(&tx); err != nil {
		t.Fatal(err)
	}

	// все снесли, добавили new и передумали
	db.Begin(&tx)
	for i := 0; i < 100; i++ {
		tx.Del(&btree.DeleteReq{Key: []byte(fmt.Sprint("k", i))})
	}
	tx.Update(&btree.UpdateReq{Key: []byte("new"), Val: []byte("x")})
	db.Abort(&tx)

	if _, ok := db.Get([]byte("new")); ok {
		t.Fatal("откаченная вставка видна")
	}
	if _, ok := db.Get([]byte("k50")); !ok {
		t.Fatal("откаченное удаление сработало")
	}
	db.Close()

	db = openKV(t, path)
	defer db.Close()
	for i := 0; i < 100; i++ {
		if _, ok := db.Get([]byte(fmt.Sprint("k", i))); !ok {
			t.Fatal("закоммиченный ключ пропал", i)
		}
	}
}

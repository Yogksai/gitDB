package kv

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/Yogksai/gitDB/btree"
)

func openKV(t *testing.T, path string) *KV {
	t.Helper()
	db := &KV{Path: path}
	if err := db.Open(); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestKVLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openKV(t, path)
	defer db.Close()
	second := &KV{Path: path}
	if err := second.Open(); err == nil {
		second.Close()
		t.Fatal("второй Open должен был упасть, файл занят")
	}
}

func TestKVPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openKV(t, path)
	for i := 0; i < 1000; i++ {
		if err := db.Set([]byte(fmt.Sprintf("key%d", i)), []byte(fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := db.Del(&btree.DeleteReq{Key: []byte("key0")}); !ok || err != nil {
		t.Fatal("del", ok, err)
	}
	db.Close()

	// переоткрыли, все должно остаться
	db = openKV(t, path)
	defer db.Close()
	if _, ok := db.Get([]byte("key0")); ok {
		t.Fatal("key0 же удалили")
	}
	for i := 1; i < 1000; i++ {
		val, ok := db.Get([]byte(fmt.Sprintf("key%d", i)))
		if !ok || string(val) != fmt.Sprint(i) {
			t.Fatalf("key%d = %q %v", i, val, ok)
		}
	}
	if err := db.Set(nil, []byte("x")); err == nil {
		t.Fatal("пустой ключ пролез")
	}
}

// перезаписываем одно и то же много раз, файл не должен расти бесконечно
func TestKVReusePages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openKV(t, path)
	val := bytes.Repeat([]byte("v"), 500)
	write := func() {
		for i := 0; i < 200; i++ {
			if err := db.Set([]byte(fmt.Sprintf("key%03d", i)), val); err != nil {
				t.Fatal(err)
			}
		}
	}
	write()
	firstSize := db.page.flushed
	for round := 0; round < 20; round++ {
		write()
	}
	if db.page.flushed > firstSize*2 {
		t.Fatalf("файл пухнет %d -> %d страниц", firstSize, db.page.flushed)
	}
	db.Close()

	// после переоткрытия свободные страницы тоже должны браться
	db = openKV(t, path)
	defer db.Close()
	before := db.page.flushed
	write()
	if db.page.flushed > before+5 {
		t.Fatalf("после переоткрытия не переиспользует %d -> %d", before, db.page.flushed)
	}
	if val2, ok := db.Get([]byte("key199")); !ok || !bytes.Equal(val2, val) {
		t.Fatal("данные потерялись")
	}
}

func TestKVJunkFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "junk.db")
	os.WriteFile(path, bytes.Repeat([]byte("junk"), btree.BTREE_PAGE_SIZE), 0o644)
	db := &KV{Path: path}
	if err := db.Open(); err == nil {
		db.Close()
		t.Fatal("мусорный файл открылся как база")
	}
}

// закрываем fd под носом у базы, Set должен упасть и откатиться
// потом возвращаем fd обратно и база должна ожить
func TestKVRevert(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openKV(t, path)
	if err := db.Set([]byte("a"), []byte("1")); err != nil {
		t.Fatal(err)
	}

	saved, err := syscall.Dup(db.fd)
	if err != nil {
		t.Fatal(err)
	}
	syscall.Close(db.fd)
	if err := db.Set([]byte("a"), []byte("2")); err == nil {
		t.Fatal("Set с закрытым fd прошел")
	}
	if val, _ := db.Get([]byte("a")); string(val) != "1" {
		t.Fatalf("после отката a=%q", val)
	}
	if !db.failed {
		t.Fatal("failed не выставился")
	}

	if err := syscall.Dup2(saved, db.fd); err != nil {
		t.Fatal(err)
	}
	syscall.Close(saved)
	if err := db.Set([]byte("b"), []byte("3")); err != nil {
		t.Fatal(err)
	}
	if db.failed {
		t.Fatal("failed не сбросился")
	}
	db.Close()

	db = openKV(t, path)
	defer db.Close()
	a, _ := db.Get([]byte("a"))
	b, _ := db.Get([]byte("b"))
	if string(a) != "1" || string(b) != "3" {
		t.Fatalf("после переоткрытия a=%q b=%q", a, b)
	}
}

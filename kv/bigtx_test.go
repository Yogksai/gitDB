package kv

import (
	"bytes"
	"fmt"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/Yogksai/gitDB/btree"
)

// одна транзакция на кучу изменений не должна держать каждую промежуточную копию узла
// раньше pending держал все копии в слайсе, а коммит писал их все в файл,
// DROP TABLE на 1.7M строк разросся до 29 ГБ и его убил jetsam
// см заметку "Баг - огромная транзакция съедает память"

const BIG_TX_KEYS = 20000

func bigKey(i int) []byte {
	return []byte(fmt.Sprintf("key%08d", i))
}

func heapNow() int64 {
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return int64(stats.HeapAlloc)
}

// данных тут ~20000 * 115 байт, это пара мегабайт, копий раньше было на сотни
func TestBigTransaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openKV(t, path)
	val := bytes.Repeat([]byte("v"), 100)

	before := heapNow()
	var tx KVTX
	db.Begin(&tx)
	for i := 0; i < BIG_TX_KEYS; i++ {
		if _, err := tx.Update(&btree.UpdateReq{Key: bigKey(i), Val: val, Mode: btree.MODE_UPSERT}); err != nil {
			t.Fatal(err)
		}
	}
	if grown := heapNow() - before; grown > 32<<20 {
		t.Fatalf("pending на %d ключей держит %d МБ", BIG_TX_KEYS, grown>>20)
	}
	if err := db.Commit(&tx); err != nil {
		t.Fatal(err)
	}
	// живое дерево это ~1300 страниц, с промежуточными копиями было ~59000
	inserted := db.page.flushed
	t.Logf("файл после вставки %d страниц", inserted)
	if inserted > 2000 {
		t.Fatalf("файл после одной транзакции %d страниц", inserted)
	}

	// все удалить тоже одной транзакцией, новые страницы должны браться из free list
	before = heapNow()
	db.Begin(&tx)
	for i := 0; i < BIG_TX_KEYS; i++ {
		if !tx.Del(&btree.DeleteReq{Key: bigKey(i)}) {
			t.Fatal("нет ключа", i)
		}
	}
	if grown := heapNow() - before; grown > 32<<20 {
		t.Fatalf("pending на %d удалений держит %d МБ", BIG_TX_KEYS, grown>>20)
	}
	if err := db.Commit(&tx); err != nil {
		t.Fatal(err)
	}
	if db.page.flushed > inserted+200 {
		t.Fatalf("удаление раздуло файл %d -> %d страниц", inserted, db.page.flushed)
	}
	db.Close()

	db = openKV(t, path)
	defer db.Close()
	for _, i := range []int{0, 1, BIG_TX_KEYS / 2, BIG_TX_KEYS - 1} {
		if _, ok := db.Get(bigKey(i)); ok {
			t.Fatal("удаленный ключ жив", i)
		}
	}
}

// перемешка вставок и удалений в одной транзакции, после переоткрытия все на месте
// страницы которые родились и умерли внутри коммита переиспользуются, данные от этого не должны поехать
func TestBigTransactionData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openKV(t, path)
	for i := 0; i < 3000; i++ {
		if err := db.Set(bigKey(i), []byte("old")); err != nil {
			t.Fatal(err)
		}
	}
	var tx KVTX
	db.Begin(&tx)
	for i := 0; i < 9000; i++ {
		switch {
		case i%3 == 0:
			tx.Del(&btree.DeleteReq{Key: bigKey(i)})
		default:
			val := []byte(fmt.Sprintf("new%d", i))
			if _, err := tx.Update(&btree.UpdateReq{Key: bigKey(i), Val: val, Mode: btree.MODE_UPSERT}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := db.Commit(&tx); err != nil {
		t.Fatal(err)
	}
	db.Close()

	db = openKV(t, path)
	defer db.Close()
	for i := 0; i < 9000; i++ {
		val, ok := db.Get(bigKey(i))
		switch {
		case i%3 == 0:
			if ok {
				t.Fatalf("ключ %d должен быть удален, там %q", i, val)
			}
		case string(val) != fmt.Sprintf("new%d", i):
			t.Fatalf("ключ %d = %q", i, val)
		}
	}
}

package kv

import (
	"bytes"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/Yogksai/gitDB/btree"
)

func put(tx *KVTX, key, val string) {
	tx.Update(&btree.UpdateReq{Key: []byte(key), Val: []byte(val)})
}

func TestSnapshotIsolation(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	db.Set([]byte("a"), []byte("old"))

	var reader KVTX
	db.Begin(&reader)
	db.Set([]byte("a"), []byte("new")) // кто то другой коммитит
	db.Set([]byte("b"), []byte("new"))

	if val, _ := reader.Get([]byte("a")); string(val) != "old" {
		t.Fatalf("читатель видит %q а должен свой снимок", val)
	}
	if _, ok := reader.Get([]byte("b")); ok {
		t.Fatal("читатель видит ключ, добавленный после Begin")
	}
	db.Abort(&reader)
	if val, _ := db.Get([]byte("a")); string(val) != "new" {
		t.Fatal("новая транзакция не видит закоммиченное")
	}
}

func TestCombinedIter(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	for _, key := range []string{"a", "c", "e", "g"} {
		db.Set([]byte(key), []byte("snap"))
	}
	var tx KVTX
	db.Begin(&tx)
	defer db.Abort(&tx)
	put(&tx, "b", "mine")                      // новый
	tx.Del(&btree.DeleteReq{Key: []byte("c")}) // удален
	put(&tx, "e", "mine")                      // обновлен
	tx.Del(&btree.DeleteReq{Key: []byte("g")}) // удален последний

	scan := func(from string, cmp int) string {
		var out []string
		to := "\xff"
		if cmp < 0 {
			to = ""
		}
		for iter := tx.Seek([]byte(from), cmp, []byte(to), -cmp); iter.Valid(); iter.Next() {
			key, val := iter.Deref()
			out = append(out, string(key)+"="+string(val))
		}
		return fmt.Sprint(out)
	}
	if got := scan("", btree.CMP_GT); got != "[a=snap b=mine e=mine]" {
		t.Error("вперед:", got)
	}
	if got := scan("z", btree.CMP_LE); got != "[e=mine b=mine a=snap]" {
		t.Error("назад:", got)
	}
	if got := scan("c", btree.CMP_GE); got != "[e=mine]" {
		t.Error("с удаленного c:", got)
	}
	if val, ok := tx.Get([]byte("c")); ok {
		t.Error("удаленный ключ виден:", val)
	}
}

// пока старый читатель жив, его страницы не должны переиспользоваться
func TestOldReaderPagesNotReused(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	val := func(round int) []byte { return bytes.Repeat([]byte{byte('a' + round)}, 200) }
	writeAll := func(round int) {
		for i := 0; i < 300; i++ {
			db.Set([]byte(fmt.Sprintf("k%03d", i)), val(round))
		}
	}
	writeAll(0)

	var reader KVTX
	db.Begin(&reader)
	for round := 1; round <= 5; round++ {
		writeAll(round)
	}
	for i := 0; i < 300; i++ {
		got, ok := reader.Get([]byte(fmt.Sprintf("k%03d", i)))
		if !ok || !bytes.Equal(got, val(0)) {
			t.Fatalf("снимок читателя похерили на k%03d", i)
		}
	}
	db.Abort(&reader)

	// читатель ушел, теперь страницы должны снова браться
	size := db.page.flushed
	for round := 0; round < 5; round++ {
		writeAll(round)
	}
	if db.page.flushed > size+size/2 {
		t.Fatalf("после ухода читателя страницы не переиспользуются %d -> %d", size, db.page.flushed)
	}
}

func TestConflicts(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	db.Set([]byte("a"), []byte("0"))

	// tx1 прочитал a, tx2 поменял a и закоммитил раньше
	var tx1, tx2 KVTX
	db.Begin(&tx1)
	db.Begin(&tx2)
	a, _ := tx1.Get([]byte("a"))
	put(&tx2, "a", "1")
	put(&tx1, "b", string(a))
	if err := db.Commit(&tx2); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(&tx1); err != ErrConflict {
		t.Fatal("ждали конфликт, а вышло", err)
	}

	// запись против удаления
	db.Begin(&tx1)
	db.Begin(&tx2)
	put(&tx1, "a", "2")
	tx2.Del(&btree.DeleteReq{Key: []byte("a")})
	db.Commit(&tx2)
	if err := db.Commit(&tx1); err != ErrConflict {
		t.Fatal("запись vs удаление, ждали конфликт, а вышло", err)
	}

	// разные ключи друг другу не мешают
	db.Begin(&tx1)
	db.Begin(&tx2)
	put(&tx1, "x", "1")
	put(&tx2, "y", "1")
	if db.Commit(&tx1) != nil || db.Commit(&tx2) != nil {
		t.Fatal("непересекающиеся транзакции законфликтовали")
	}

	// фантом, tx1 сканил диапазон, tx2 вставил в него новый ключ
	db.Begin(&tx1)
	db.Begin(&tx2)
	for iter := tx1.Seek([]byte("k0"), btree.CMP_GE, []byte("k9"), btree.CMP_LE); iter.Valid(); iter.Next() {
	}
	put(&tx1, "z", "1")
	put(&tx2, "k5", "1")
	db.Commit(&tx2)
	if err := db.Commit(&tx1); err != ErrConflict {
		t.Fatal("фантом, ждали конфликт, а вышло", err)
	}

	if len(db.ongoing) != 0 || len(db.history) != 0 {
		t.Fatal("транзакций нет, а ongoing или history не пустые")
	}
}

// куча горутин инкрементят один счетчик, при конфликте повторяют
// если изоляция дырявая, какие то инкременты потеряются
func TestConcurrentCounter(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	const workers, perWorker = 8, 30
	done := make(chan error)
	for w := 0; w < workers; w++ {
		go func() {
			for i := 0; i < perWorker; i++ {
				for {
					var tx KVTX
					db.Begin(&tx)
					count := 0
					if val, ok := tx.Get([]byte("counter")); ok {
						fmt.Sscan(string(val), &count)
					}
					put(&tx, "counter", fmt.Sprint(count+1))
					err := db.Commit(&tx)
					if err == nil {
						break
					}
					if err != ErrConflict {
						done <- err
						return
					}
				}
			}
			done <- nil
		}()
	}
	for w := 0; w < workers; w++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if val, _ := db.Get([]byte("counter")); string(val) != fmt.Sprint(workers*perWorker) {
		t.Fatalf("counter = %s а надо %d", val, workers*perWorker)
	}
}

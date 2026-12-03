package kv

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/Yogksai/gitDB/btree"
)

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

// налили, почти все удалили, файл толстый, VACUUM его ужимает и ничего не теряет
func TestVacuum(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openKV(t, path)
	val := bytes.Repeat([]byte("v"), 500)
	var tx KVTX
	db.Begin(&tx)
	for i := 0; i < 5000; i++ {
		if _, err := tx.Update(&btree.UpdateReq{Key: bigKey(i), Val: val, Mode: btree.MODE_UPSERT}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Commit(&tx); err != nil {
		t.Fatal(err)
	}
	db.Begin(&tx)
	for i := 0; i < 5000; i++ {
		if i%10 != 0 {
			tx.Del(&btree.DeleteReq{Key: bigKey(i)})
		}
	}
	if err := db.Commit(&tx); err != nil {
		t.Fatal(err)
	}
	before := fileSize(t, path)

	stats, err := db.Vacuum()
	if err != nil {
		t.Fatal(err)
	}
	after := fileSize(t, path)
	t.Logf("%d -> %d страниц, файл %d -> %d КБ", stats.PagesBefore, stats.PagesAfter, before>>10, after>>10)
	if after > before/4 {
		t.Fatalf("файл почти не ужался %d -> %d", before, after)
	}
	if after != int64(stats.PagesAfter*btree.BTREE_PAGE_SIZE) {
		t.Fatalf("размер файла %d, а страниц %d", after, stats.PagesAfter)
	}

	check := func() {
		t.Helper()
		for i := 0; i < 5000; i++ {
			got, ok := db.Get(bigKey(i))
			if i%10 == 0 && (!ok || !bytes.Equal(got, val)) {
				t.Fatalf("ключ %d потерялся", i)
			}
			if i%10 != 0 && ok {
				t.Fatalf("удаленный ключ %d ожил", i)
			}
		}
	}
	check()

	// после VACUUM база живая, пишется, и free list работает
	for round := 0; round < 3; round++ {
		for i := 0; i < 200; i++ {
			if err := db.Set(bigKey(i*10), val); err != nil {
				t.Fatal(err)
			}
		}
	}
	if grown := fileSize(t, path) - after; grown > 64<<10 {
		t.Fatalf("после VACUUM перезапись раздула файл на %d КБ", grown>>10)
	}
	check()
	db.Close()

	db = openKV(t, path)
	defer db.Close()
	check()
}

func TestVacuumBusy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openKV(t, path)
	defer db.Close()
	if err := db.Set([]byte("a"), []byte("1")); err != nil {
		t.Fatal(err)
	}
	var reader KVTX
	db.Begin(&reader)
	if _, err := db.Vacuum(); !errors.Is(err, ErrVacuumBusy) {
		t.Fatal("VACUUM при открытой транзакции:", err)
	}
	if _, err := os.Stat(vacuumPath(path)); !os.IsNotExist(err) {
		t.Fatal("после отказа остался .vacuum")
	}
	db.Abort(&reader)
	if _, err := db.Vacuum(); err != nil {
		t.Fatal(err)
	}
	if val, _ := db.Get([]byte("a")); string(val) != "1" {
		t.Fatalf("a = %q", val)
	}
}

func TestVacuumEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openKV(t, path)
	if _, err := db.Vacuum(); err != nil {
		t.Fatal(err)
	}
	if err := db.Set([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db = openKV(t, path)
	defer db.Close()
	if val, _ := db.Get([]byte("k")); string(val) != "v" {
		t.Fatalf("k = %q", val)
	}
}

// VACUUM упал до rename, остался недописанный .vacuum, база целая, а мусор удаляется
func TestVacuumLeftover(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openKV(t, path)
	for i := 0; i < 100; i++ {
		if err := db.Set(bigKey(i), []byte(fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	if err := os.WriteFile(vacuumPath(path), []byte("половина файла"), 0o644); err != nil {
		t.Fatal(err)
	}
	db = openKV(t, path)
	defer db.Close()
	if _, err := os.Stat(vacuumPath(path)); !os.IsNotExist(err) {
		t.Fatal(".vacuum не удалился")
	}
	if val, _ := db.Get(bigKey(42)); string(val) != "42" {
		t.Fatalf("ключ 42 = %q", val)
	}
}

// VACUUM посреди чужих транзакций, либо честно отказывает, либо делает, данные не едут
func TestVacuumConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openKV(t, path)
	defer db.Close()
	for i := 0; i < 500; i++ {
		if err := db.Set(bigKey(i), []byte("0")); err != nil {
			t.Fatal(err)
		}
	}
	stop := make(chan struct{})
	finished := make(chan error, 4)
	for worker := 0; worker < 4; worker++ {
		go func() {
			for n := 0; ; n++ {
				select {
				case <-stop:
					finished <- nil
					return
				default:
				}
				key := bigKey((n*7 + worker) % 500)
				if worker%2 == 0 {
					if _, ok := db.Get(key); !ok {
						finished <- fmt.Errorf("ключ %s пропал", key)
						return
					}
				} else if err := db.Set(key, []byte(fmt.Sprint(n))); err != nil && !errors.Is(err, ErrConflict) {
					finished <- err
					return
				}
			}
		}()
	}
	done := 0
	for attempt := 0; attempt < 2000 && done < 5; attempt++ {
		if _, err := db.Vacuum(); err == nil {
			done++
		} else if !errors.Is(err, ErrVacuumBusy) {
			t.Fatal(err)
		}
	}
	close(stop)
	for worker := 0; worker < 4; worker++ {
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
	}
	if done == 0 {
		t.Fatal("VACUUM ни разу не прошел")
	}
	t.Logf("VACUUM прошел %d раз", done)
	for i := 0; i < 500; i++ {
		if _, ok := db.Get(bigKey(i)); !ok {
			t.Fatal("после всего пропал ключ", i)
		}
	}
}

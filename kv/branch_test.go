package kv

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"testing"

	"github.com/Yogksai/gitDB/btree"
)

// содержимое ветки целиком равно мапе, ветка может быть не текущей
func checkBranch(t *testing.T, db *KV, name string, want map[string]string) {
	t.Helper()
	var tx KVTX
	if err := db.BeginBranch(&tx, name); err != nil {
		t.Fatalf("BeginBranch(%s): %v", name, err)
	}
	defer db.Abort(&tx)
	count := 0
	for iter := tx.Seek([]byte("k"), btree.CMP_GE, nil, 0); iter.Valid(); iter.Next() {
		key, val := iter.Deref()
		if bytes.Compare(key, []byte("l")) >= 0 {
			break
		}
		if want[string(key)] != string(val) {
			t.Fatalf("ветка %s: %s=%.20q, ждали %.20q", name, key, val, want[string(key)])
		}
		count++
	}
	if count != len(want) {
		t.Fatalf("ветка %s: %d ключей, ждали %d", name, count, len(want))
	}
}

func mustCheckout(t *testing.T, db *KV, name string) {
	t.Helper()
	if err := db.Checkout(name); err != nil {
		t.Fatalf("checkout %s: %v", name, err)
	}
}

func TestBranchBasic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openKV(t, path)
	db.Set([]byte("k1"), []byte("main"))
	if err := db.CreateBranch("test"); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateBranch("test"); err == nil {
		t.Fatal("ветка создалась второй раз")
	}
	mustCheckout(t, db, "test")
	db.Set([]byte("k1"), []byte("test"))
	db.Set([]byte("k2"), []byte("only test"))
	checkBranch(t, db, "main", map[string]string{"k1": "main"})
	checkBranch(t, db, "test", map[string]string{"k1": "test", "k2": "only test"})

	var tx KVTX
	db.Begin(&tx)
	if err := db.Checkout("main"); !errors.Is(err, ErrCheckoutBusy) {
		t.Fatalf("checkout при открытой транзакции: %v", err)
	}
	db.Abort(&tx)
	if err := db.DropBranch("test"); err == nil {
		t.Fatal("удалилась текущая ветка")
	}
	db.Close()

	db = openKV(t, path)
	defer db.Close()
	if db.CurrentBranch() != "test" {
		t.Fatalf("после переоткрытия текущая %s", db.CurrentBranch())
	}
	if val, _ := db.Get([]byte("k1")); string(val) != "test" {
		t.Fatalf("после переоткрытия k1=%q", val)
	}
	mustCheckout(t, db, "main")
	if val, _ := db.Get([]byte("k1")); string(val) != "main" {
		t.Fatalf("на main k1=%q", val)
	}
	if got := fmt.Sprint(db.Branches()); got != "[{main true 0} {test false 2}]" {
		t.Fatalf("ветки %s", got)
	}
	if err := db.Checkout("nope"); !errors.Is(err, ErrNoBranch) {
		t.Fatalf("checkout несуществующей: %v", err)
	}
}

// случайные записи в три ветки по очереди, страниц много и они переиспользуются
// после каждого шага все ветки сверяются целиком, ветка сломается если free list отдаст общую страницу
func TestBranchFuzz(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	db.SetKeep(5)
	rng := rand.New(rand.NewSource(3))
	models := map[string]map[string]string{"main": {}}
	write := func(name string, round int) {
		model := models[name]
		snapCommit(t, db, func(tx *KVTX) {
			for range 30 {
				key := fmt.Sprintf("k%03d", rng.Intn(300))
				if rng.Intn(4) == 0 {
					tx.Del(&btree.DeleteReq{Key: []byte(key)})
					delete(model, key)
				} else {
					val := fmt.Sprintf("%s-%d-%s", name, round, bytes.Repeat([]byte("x"), rng.Intn(300)))
					put(tx, key, val)
					model[key] = val
				}
			}
		})
	}
	for round := range 10 {
		write("main", round)
	}
	db.CreateBranch("a")
	models["a"] = maps(models["main"])
	mustCheckout(t, db, "a")
	for round := range 10 {
		write("a", round)
	}
	db.CreateBranch("b") // от a, делит страницы и с main
	models["b"] = maps(models["a"])
	for round := range 150 {
		names := []string{"main", "a", "b"}
		if _, ok := models["a"]; !ok {
			names = []string{"main", "b"}
		}
		name := names[rng.Intn(len(names))]
		mustCheckout(t, db, name)
		write(name, round)
		for branch, model := range models {
			checkBranch(t, db, branch, model)
		}
		if round == 75 {
			// удаляем родителя b, у b и main общие страницы еще от main, держит pin b
			mustCheckout(t, db, "main")
			if err := db.DropBranch("a"); err != nil {
				t.Fatal(err)
			}
			delete(models, "a")
		}
	}
}

// пока живы две ветки файл растет, удалили вторую, снова переиспользует
func TestBranchDropReusesPages(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	db.SetKeep(0)
	round := 0
	rewrite := func() {
		round++
		val := fmt.Sprint(round, bytes.Repeat([]byte("v"), 500))
		var tx KVTX
		db.Begin(&tx)
		for i := range 100 {
			put(&tx, fmt.Sprintf("k%03d", i), val)
		}
		db.Commit(&tx)
	}
	for range 20 {
		rewrite()
	}
	db.CreateBranch("test")
	start := db.page.flushed
	for range 20 {
		rewrite()
	}
	withBranch := db.page.flushed
	if withBranch < start*2 {
		t.Fatalf("с веткой файл почти не вырос %d -> %d, общие страницы отдали?", start, withBranch)
	}
	db.DropBranch("test")
	for range 40 {
		rewrite()
	}
	if db.page.flushed > withBranch+withBranch/10 {
		t.Fatalf("после удаления ветки файл растет %d -> %d", withBranch, db.page.flushed)
	}
}

// снимок удаленной ветки читается, пока он в окне, потом призрак уходит
func TestBranchGhost(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	db.SetKeep(3)
	snapCommit(t, db, func(tx *KVTX) { put(tx, "k1", "main") })
	db.CreateBranch("test")
	mustCheckout(t, db, "test")
	onTest := snapCommit(t, db, func(tx *KVTX) { put(tx, "k2", "test") })
	mustCheckout(t, db, "main")
	db.DropBranch("test")
	// main меняет общую страницу, снимок test на нее ссылается
	snapCommit(t, db, func(tx *KVTX) { put(tx, "k1", "main 2") })
	checkSnapshot(t, db, onTest, map[string]string{"k1": "main", "k2": "test"})
	if len(db.ghosts) != 1 {
		t.Fatalf("призраков %d", len(db.ghosts))
	}
	for i := range 3 {
		snapCommit(t, db, func(tx *KVTX) { put(tx, "k1", fmt.Sprint("more ", i)) })
	}
	if len(db.ghosts) != 0 {
		t.Fatal("снимки удаленной ветки выпали, а призрак остался")
	}
}

// VACUUM переносит ветки
func TestBranchVacuum(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	// много страниц и мусор во free list, чтобы номера после vacuum точно стали другими
	for i := range 50 {
		db.Set(fmt.Appendf(nil, "k%03d", i), bytes.Repeat([]byte("m"), 500))
	}
	db.Set([]byte("k001"), []byte("main"))
	db.CreateBranch("test")
	mustCheckout(t, db, "test")
	db.Set([]byte("k001"), []byte("test"))
	if _, err := db.Vacuum(); err != nil {
		t.Fatal(err)
	}
	// номера страниц другие, память должна совпадать с каталогом нового файла
	if val, _ := db.catalog.Get(branchKey("main")); u64(val, 0) != db.branches["main"].root {
		t.Fatalf("корень main в памяти %d, в каталоге %d", db.branches["main"].root, u64(val, 0))
	}
	if val, _ := db.Get([]byte("k001")); string(val) != "test" {
		t.Fatalf("на test после vacuum k001=%q", val)
	}
	mustCheckout(t, db, "main")
	if val, _ := db.Get([]byte("k001")); string(val) != "main" {
		t.Fatalf("на main после vacuum k001=%q", val)
	}
}

// diff двух веток видит только разницу
func TestBranchDiff(t *testing.T) {
	db := openKV(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	for i := range 2000 {
		db.Set(fmt.Appendf(nil, "k%04d", i), []byte("same"))
	}
	db.CreateBranch("test")
	mustCheckout(t, db, "test")
	db.Set([]byte("k0005"), []byte("changed"))
	db.Del(&btree.DeleteReq{Key: []byte("k0010")})
	db.Set([]byte("k9999"), []byte("new"))

	var a, b KVTX
	db.BeginBranch(&a, "main")
	db.BeginBranch(&b, "test")
	defer db.Abort(&a)
	defer db.Abort(&b)
	var out []string
	stats, err := DiffTX(&a, &b, []byte("k"), []byte("k"), func(key, oldVal, newVal []byte) error {
		out = append(out, fmt.Sprintf("%s %q->%q", key, oldVal, newVal))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `[k0005 "same"->"changed" k0010 "same"->"" k9999 ""->"new"]`
	if fmt.Sprint(out) != want {
		t.Fatalf("diff %v", out)
	}
	if stats.Pages > 40 {
		t.Fatalf("diff прочитал %d страниц на 3 изменения", stats.Pages)
	}
}

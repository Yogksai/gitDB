package table

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Yogksai/gitDB/btree"
	"github.com/Yogksai/gitDB/kv"
)

func openManual(t *testing.T, path string) *DB {
	t.Helper()
	db := &DB{Path: path}
	if err := db.Open(); err != nil {
		t.Fatal(err)
	}
	return db
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func statusText(t *testing.T, db *DB) string {
	t.Helper()
	diffs, err := db.Status(0)
	must(t, err)
	var changes []*tableChanges
	for _, diff := range diffs {
		c := &tableChanges{name: diff.Name, added: int64(diff.Added), updated: int64(diff.Changed), deleted: int64(diff.Removed)}
		if diff.Status != TABLE_CHANGED {
			c.ddl = []string{diff.Status}
		}
		c.ddl = append(c.ddl, diff.IndexChanges...)
		changes = append(changes, c)
	}
	return describeChanges(changes)
}

func TestManualCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openManual(t, path)
	if db.CommitMode() != COMMIT_MANUAL {
		t.Fatalf("новая база в режиме %s", db.CommitMode())
	}
	must(t, db.TableNew(usersDef()))
	db.Insert("users", user(1, "a", 10))
	db.Insert("users", user(2, "b", 20))
	if log := readLog(t, db); len(log) != 0 {
		t.Fatalf("в manual коммиты сами: %v", log)
	}
	if got := statusText(t, db); got != "users: added, +2" {
		t.Fatalf("статус %q", got)
	}
	db.Close()

	db = openManual(t, path) // база уже не новая, но режим записан
	defer db.Close()
	if db.CommitMode() != COMMIT_MANUAL || statusText(t, db) != "users: added, +2" {
		t.Fatalf("после переоткрытия %s %q", db.CommitMode(), statusText(t, db))
	}
	id, err := db.CommitChanges("  первые пользователи ")
	must(t, err)
	log := readLog(t, db)
	if len(log) != 1 || log[0].id != id || log[0].message != "первые пользователи" || log[0].changes != "users: create table, +2" {
		t.Fatalf("лог %+v", log)
	}
	if got := statusText(t, db); got != "" {
		t.Fatalf("после коммита статус %q", got)
	}
	if _, err := db.CommitChanges("еще"); !errors.Is(err, ErrNothingToCommit) {
		t.Fatalf("пустой коммит: %v", err)
	}
	if _, err := db.CommitChanges(" "); err == nil {
		t.Fatal("коммит без сообщения")
	}

	db.Update("users", user(1, "a", 11))
	db.Delete("users", *(&Record{}).AddInt64("id", 2))
	must(t, db.IndexNew("users", []string{"age"}, false))
	if got := statusText(t, db); got != "users: create index (age), ~1 -1" {
		t.Fatalf("статус %q", got)
	}
	id2, err := db.CommitChanges("правки")
	must(t, err)
	if log := readLog(t, db); log[1].parent != id || log[1].changes != "users: create index (age), ~1 -1" {
		t.Fatalf("второй коммит %+v", log[1])
	}

	// у каждой ветки своя рабочая копия, checkout с незакоммиченным можно
	must(t, db.CreateBranch("test"))
	must(t, db.Checkout("test"))
	db.Insert("users", user(3, "c", 30))
	must(t, db.Checkout("main"))
	if got := statusText(t, db); got != "" {
		t.Fatalf("незакоммиченное test утекло в main: %q", got)
	}
	if _, err := db.Merge("test"); err == nil || !strings.Contains(err.Error(), `"test" has uncommitted`) {
		t.Fatalf("merge грязной ветки: %v", err)
	}
	must(t, db.Checkout("test"))
	if got := statusText(t, db); got != "users: +1" {
		t.Fatalf("незакоммиченное test пропало: %q", got)
	}
	id3, err := db.CommitChanges("в test")
	must(t, err)
	must(t, db.Checkout("main"))
	if res, err := db.Merge("test"); err != nil || res != kv.MERGE_FAST_FORWARD {
		t.Fatalf("merge %v %v", res, err)
	}
	if head, _ := db.HeadCommit(); head != id3 || statusText(t, db) != "" {
		t.Fatalf("после merge голова %d, статус %q (id2 %d)", head, statusText(t, db), id2)
	}
}

// при keep_commits = 0 снимок последнего коммита все равно есть
func TestManualKeepZero(t *testing.T) {
	db := openManual(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	must(t, db.SetKeepCommits(0))
	must(t, db.TableNew(usersDef()))
	db.Insert("users", user(1, "a", 10))
	_, err := db.CommitChanges("1")
	must(t, err)
	db.Insert("users", user(2, "b", 10))
	if got := statusText(t, db); got != "users: +1" {
		t.Fatalf("статус %q", got)
	}
	_, err = db.Restore(nil)
	must(t, err)
	if _, _, ok := getUser(t, db, 2); ok || statusText(t, db) != "" {
		t.Fatal("restore() не выкинул незакоммиченное")
	}
}

// дамп всех пользовательских таблиц: схема без префиксов, строки и все ключи индексов без префиксов
// две версии с одинаковым дампом это одни и те же данные и индексы
func dumpTX(t *testing.T, tx *DBTX) string {
	t.Helper()
	names, err := tableNames(tx)
	must(t, err)
	var out bytes.Buffer
	for _, name := range names {
		tdef := *GetTableDef(tx, name)
		prefixes := tdef.Prefixes
		tdef.Prefixes = nil
		def, _ := json.Marshal(tdef)
		fmt.Fprintf(&out, "%s\n", def)
		for i, prefix := range prefixes {
			start := encodeKey(nil, prefix, nil)
			end := append(bytes.Clone(start), bytes.Repeat([]byte{0xff}, 8)...)
			for iter := tx.kv.Seek(start, btree.CMP_GE, end, btree.CMP_LE); iter.Valid(); iter.Next() {
				key, val := iter.Deref()
				if !bytes.HasPrefix(key, start) {
					break
				}
				fmt.Fprintf(&out, "%d %x %x\n", i, key[4:], val)
			}
		}
	}
	return out.String()
}

func dumpAt(t *testing.T, db *DB, id int64) string {
	t.Helper()
	var tx DBTX
	must(t, db.BeginAt(&tx, id))
	defer db.Abort(&tx)
	return dumpTX(t, &tx)
}

func dumpNow(t *testing.T, db *DB) string {
	t.Helper()
	var tx DBTX
	db.Begin(&tx)
	defer db.Abort(&tx)
	return dumpTX(t, &tx)
}

func empDef() *TableDef {
	return &TableDef{
		Name:        "emp",
		Cols:        []string{"id", "boss"},
		Types:       []uint32{TYPE_INT64, TYPE_INT64},
		Indexes:     [][]string{{"id"}},
		ForeignKeys: []ForeignKey{{Cols: []string{"boss"}, Table: "emp"}},
	}
}

func uniqueUsersDef() *TableDef {
	def := usersDef()
	def.Indexes = append(def.Indexes, []string{"name"})
	def.UniqueCols = []int{0, 1}
	return def
}

// камни отката по одному
func TestRestoreCases(t *testing.T) {
	db := openManual(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	must(t, db.TableNew(uniqueUsersDef()))
	must(t, db.TableNew(ordersDef()))
	must(t, db.TableNew(empDef()))
	emp := func(id, boss int64) Record { return *(&Record{}).AddInt64("id", id).AddInt64("boss", boss) }
	db.Insert("users", user(1, "a", 10))
	db.Insert("users", user(2, "b", 20))
	db.Insert("orders", order(1, 1, "book"))
	db.Insert("emp", emp(1, 1))
	db.Insert("emp", emp(2, 1))
	db.Insert("emp", emp(3, 2))
	x, err := db.CommitChanges("X")
	must(t, err)
	want := dumpAt(t, db, x)

	// обмен unique: по строкам назад было бы два "a" на промежуточном шаге
	db.Update("users", user(1, "tmp", 10))
	db.Update("users", user(2, "a", 20))
	db.Update("users", user(1, "b", 10))
	// ссылка на себя: удаляем снизу вверх, назад вставлять надо сверху вниз
	db.Delete("emp", *(&Record{}).AddInt64("id", 3))
	db.Delete("emp", *(&Record{}).AddInt64("id", 2))
	// FK: заказ удалили, потом пользователя, назад сначала пользователь
	db.Delete("orders", *(&Record{}).AddInt64("id", 1))
	db.Delete("users", *(&Record{}).AddInt64("id", 1))
	// таблицу создали после X, на ней ссылка на users
	must(t, db.TableNew(&TableDef{
		Name: "extra", Cols: []string{"id", "user_id"}, Types: []uint32{TYPE_INT64, TYPE_INT64},
		Indexes: [][]string{{"id"}}, ForeignKeys: []ForeignKey{{Cols: []string{"user_id"}, Table: "users"}},
	}))
	db.Insert("extra", *(&Record{}).AddInt64("id", 1).AddInt64("user_id", 2))
	// индекс добавили после X
	must(t, db.IndexNew("users", []string{"age"}, false))

	summary, err := db.Restore(&Ref{Commit: x})
	must(t, err)
	if got := dumpNow(t, db); got != want {
		t.Fatalf("после отката не как в X (%s)\n got  %s\n want %s", summary, got, want)
	}
	if got := statusText(t, db); got != "" {
		t.Fatalf("после отката к последнему коммиту статус %q", got)
	}
	if log := readLog(t, db); len(log) != 1 {
		t.Fatal("в manual откат сам закоммитил")
	}

	// таблицу удалили после X: дети сначала, потом родитель
	must(t, db.TableDrop("orders"))
	db.Delete("emp", *(&Record{}).AddInt64("id", 3))
	if _, err := db.CommitChanges("без заказов"); err != nil {
		t.Fatal(err)
	}
	_, err = db.Restore(&Ref{Commit: x})
	must(t, err)
	if got := dumpNow(t, db); got != want {
		t.Fatalf("после отката удаленной таблицы\n got  %s\n want %s", got, want)
	}
	// ограничения после отката живые: ReferencedBy вернулся
	if _, err := db.Delete("users", *(&Record{}).AddInt64("id", 1)); err == nil {
		t.Fatal("удалили пользователя с заказом")
	}
	if _, err := db.Insert("users", user(9, "a", 1)); err == nil {
		t.Fatal("unique после отката не работает")
	}
	if _, err := db.Restore(nil); err != nil {
		t.Fatal(err)
	}
	if summary, err := db.Restore(&Ref{Commit: x}); err != nil || summary == "" {
		t.Fatalf("откат к X после коммита без заказов: %q %v", summary, err)
	}
	if summary, err := db.Restore(&Ref{Commit: x}); err != nil || summary != "" {
		t.Fatalf("второй откат должен быть пустым: %q %v", summary, err)
	}
}

// в auto откат сам коммит
func TestRestoreAuto(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	must(t, db.TableNew(usersDef()))
	db.Insert("users", user(1, "a", 10))
	x := lastCommitID(t, db)
	db.Insert("users", user(2, "b", 20))
	db.Update("users", user(1, "z", 10))
	_, err := db.Restore(&Ref{Commit: x})
	must(t, err)
	log := readLog(t, db)
	last := log[len(log)-1]
	if last.message != fmt.Sprintf("restore to %d", x) || last.changes != "users: ~1 -1" {
		t.Fatalf("коммит отката %+v", last)
	}
	if dumpNow(t, db) != dumpAt(t, db, x) {
		t.Fatal("не как в X")
	}
}

// случайные правки таблиц с FK и UNIQUE, коммиты в случайные моменты, откат на случайный коммит
// после отката дамп всех таблиц и индексов совпадает со снимком побайтно
func TestRestoreFuzz(t *testing.T) {
	db := openManual(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	must(t, db.SetKeepCommits(kv.KEEP_ALL))
	must(t, db.TableNew(uniqueUsersDef()))
	must(t, db.TableNew(ordersDef()))
	must(t, db.TableNew(empDef()))
	rnd := rand.New(rand.NewSource(1))
	emp := func(id, boss int64) Record { return *(&Record{}).AddInt64("id", id).AddInt64("boss", boss) }
	pk := func(id int64) Record { return *(&Record{}).AddInt64("id", id) }
	var commits []int64
	commit := func() {
		id, err := db.CommitChanges(fmt.Sprint("c", len(commits)))
		if errors.Is(err, ErrNothingToCommit) {
			return
		}
		must(t, err)
		commits = append(commits, id)
	}
	commit()
	restores := 0
	for step := range 3000 {
		n := rnd.Int63n(30)
		var err error
		switch rnd.Intn(12) {
		case 0, 1:
			_, err = db.Insert("users", user(n, fmt.Sprint("u", rnd.Intn(40)), n))
		case 2:
			_, err = db.Update("users", user(n, fmt.Sprint("u", rnd.Intn(40)), rnd.Int63n(5)))
		case 3:
			_, err = db.Delete("users", pk(n))
		case 4, 5:
			_, err = db.Upsert("orders", order(n, rnd.Int63n(30), "x"))
		case 6:
			_, err = db.Delete("orders", pk(n))
		case 7:
			_, err = db.Upsert("emp", emp(n, rnd.Int63n(30)))
		case 8:
			_, err = db.Delete("emp", pk(n))
		case 9:
			if GetTableDefNow(db, "extra") == nil {
				err = db.TableNew(&TableDef{Name: "extra", Cols: []string{"k"}, Types: []uint32{TYPE_INT64}, Indexes: [][]string{{"k"}}})
			} else if rnd.Intn(2) == 0 {
				err = db.TableDrop("extra")
			} else {
				_, err = db.Insert("extra", *(&Record{}).AddInt64("k", n))
			}
		case 10:
			if rnd.Intn(15) == 0 {
				err = db.IndexNew("users", []string{"age"}, false)
			} else if rnd.Intn(15) == 0 && GetTableDefNow(db, "orders") != nil {
				err = db.TableDrop("orders")
			} else if GetTableDefNow(db, "orders") == nil {
				err = db.TableNew(ordersDef())
			}
		case 11:
			if rnd.Intn(3) == 0 {
				commit()
				continue
			}
			var to *Ref
			want := ""
			if rnd.Intn(3) == 0 {
				head, _ := db.HeadCommit()
				want = dumpAt(t, db, head)
			} else {
				id := commits[rnd.Intn(len(commits))]
				to, want = &Ref{Commit: id}, dumpAt(t, db, id)
			}
			if _, err := db.Restore(to); err != nil {
				t.Fatalf("шаг %d откат к %v: %v", step, to, err)
			}
			if got := dumpNow(t, db); got != want {
				t.Fatalf("шаг %d откат к %v\n got  %s\n want %s", step, to, got, want)
			}
			restores++
		}
		// ошибки ограничений тут нормальны, это случайные правки; остальное нет
		var unique *UniqueError
		var fk *ForeignKeyError
		if err != nil && !errors.As(err, &unique) && !errors.As(err, &fk) && !strings.Contains(err.Error(), "exists") &&
			!strings.Contains(err.Error(), "references it") && !strings.Contains(err.Error(), "not found") &&
			!strings.Contains(err.Error(), "duplicate") {
			t.Fatalf("шаг %d: %v", step, err)
		}
	}
	if restores < 50 || len(commits) < 50 {
		t.Fatalf("мало проверили: %d откатов, %d коммитов", restores, len(commits))
	}
	if !slices.IsSorted(commits) {
		t.Fatal("id коммитов не растут")
	}
}

func GetTableDefNow(db *DB, name string) *TableDef {
	var tx DBTX
	db.Begin(&tx)
	defer db.Abort(&tx)
	return GetTableDef(&tx, name)
}

// откат к коммиту без индекса: статус показывает, что индекс пропал
func TestStatusDropIndex(t *testing.T) {
	db := openManual(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	must(t, db.TableNew(usersDef()))
	x, err := db.CommitChanges("без индекса")
	must(t, err)
	must(t, db.IndexNew("users", []string{"age"}, false))
	_, err = db.CommitChanges("индекс")
	must(t, err)
	_, err = db.Restore(&Ref{Commit: x})
	must(t, err)
	if got := statusText(t, db); got != "users: drop index (age)" {
		t.Fatalf("статус %q", got)
	}
}

package table

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yogksai/gitDB/btree"
	"github.com/Yogksai/gitDB/kv"
)

func lastCommitID(t *testing.T, db *DB) int64 {
	t.Helper()
	log := readLog(t, db)
	return log[len(log)-1].id
}

// сколько строк и индексов видно в таблице на коммите id
func usersAt(t *testing.T, db *DB, id int64) (rows int, indexes int, err error) {
	t.Helper()
	var tx DBTX
	if err := db.BeginAt(&tx, id); err != nil {
		return 0, 0, err
	}
	defer db.Abort(&tx)
	tdef := GetTableDef(&tx, "users")
	if tdef == nil {
		return 0, 0, nil
	}
	sc := Scanner{Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE}
	if err := tx.Scan("users", &sc); err != nil {
		t.Fatal(err)
	}
	for ; sc.Valid(); sc.Next() {
		rows++
	}
	return rows, len(tdef.Indexes), nil
}

// схема того времени: индекс созданный потом не виден, удаленная таблица видна даже после сноса мусора
func TestAsOfSchema(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	db.TableNew(usersDef())
	db.Insert("users", user(1, "a", 10))
	db.Insert("users", user(2, "b", 20))
	inserted := lastCommitID(t, db)
	db.IndexNew("users", []string{"age"}, false)
	indexed := lastCommitID(t, db)
	if err := db.TableDrop("users"); err != nil {
		t.Fatal(err)
	}
	if keysUnder(db, TABLE_PREFIX_MIN) != 0 {
		t.Fatal("мусор после DROP не вывезли, тест ничего не проверит")
	}

	if rows, indexes, err := usersAt(t, db, inserted); err != nil || rows != 2 || indexes != 1 {
		t.Fatalf("после вставки: %d строк, %d индексов, %v", rows, indexes, err)
	}
	if rows, indexes, err := usersAt(t, db, indexed); err != nil || rows != 2 || indexes != 2 {
		t.Fatalf("после индекса: %d строк, %d индексов, %v", rows, indexes, err)
	}
	if rows, _, _ := usersAt(t, db, lastCommitID(t, db)); rows != 0 {
		t.Fatal("после DROP таблица все еще видна")
	}
	var tx DBTX
	if err := db.BeginAt(&tx, inserted); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Insert("users", user(3, "c", 30)); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(&tx); err == nil {
		t.Fatal("запись в старую версию закоммитилась")
	}
}

// окно хранится в базе и применяется при Open, 0 выключает историю
func TestKeepCommits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openDB(t, path)
	if keep, _ := db.KeepCommits(); keep != KEEP_DEFAULT {
		t.Fatalf("по умолчанию окно %d", keep)
	}
	db.TableNew(usersDef())
	for i := range 6 {
		db.Insert("users", user(int64(i), "u", 1))
	}
	if err := db.SetKeepCommits(3); err != nil {
		t.Fatal(err)
	}
	if got := len(db.kv.Snapshots()); got != 3 {
		t.Fatalf("после окна 3 осталось %d снимков", got)
	}
	db.Close()

	db = openDB(t, path)
	defer db.Close()
	if keep, _ := db.KeepCommits(); keep != 3 {
		t.Fatalf("после переоткрытия окно %d", keep)
	}
	if got := len(db.kv.Snapshots()); got != 3 {
		t.Fatalf("после переоткрытия %d снимков", got)
	}
	first := readLog(t, db)[0].id
	if _, _, err := usersAt(t, db, first); err == nil || !strings.Contains(err.Error(), "last 3 commits") {
		t.Fatalf("выпавший коммит: %v", err)
	}
	if _, _, err := usersAt(t, db, 9999); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("несуществующий коммит: %v", err)
	}

	db.SetKeepCommits(0)
	db.Insert("users", user(100, "u", 1))
	// остается только снимок последнего коммита ветки, от него считается незакоммиченное
	if got := db.kv.Snapshots(); len(got) != 1 || int64(got[0]) != lastCommitID(t, db) {
		t.Fatalf("история выключена, а снимки %v", got)
	}
	prev := readLog(t, db)
	if _, _, err := usersAt(t, db, prev[len(prev)-2].id); err == nil || !strings.Contains(err.Error(), "history is off") {
		t.Fatalf("при выключенной истории: %v", err)
	}
	db.SetKeepCommits(kv.KEEP_ALL)
	if keep, _ := db.KeepCommits(); keep != kv.KEEP_ALL {
		t.Fatalf("all сохранилось как %d", keep)
	}
}

func TestResolveCommit(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	db.TableNew(usersDef())
	db.Insert("users", user(1, "a", 1))
	log := readLog(t, db)
	want := log[1]

	if id, err := db.ResolveCommit(strings.ToUpper(want.hash[:6])); err != nil || id != want.id {
		t.Fatalf("по началу hash: %d %v", id, err)
	}
	if _, err := db.ResolveCommit(want.hash[:3]); err == nil {
		t.Fatal("hash из 3 символов принят")
	}
	if _, err := db.ResolveCommit("zzzzzz"); err == nil {
		t.Fatal("несуществующий hash найден")
	}
}

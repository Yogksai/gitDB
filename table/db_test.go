package table

import (
	"fmt"
	"path/filepath"
	"testing"
)

func openDB(t *testing.T, path string) *DB {
	t.Helper()
	db := &DB{Path: path, NewCommitMode: COMMIT_AUTO}
	if err := db.Open(); err != nil {
		t.Fatal(err)
	}
	return db
}

func usersDef() *TableDef {
	return &TableDef{
		Name:    "users",
		Cols:    []string{"id", "name", "age"},
		Types:   []uint32{TYPE_INT64, TYPE_BYTES, TYPE_INT64},
		Indexes: [][]string{{"id"}},
	}
}

func user(id int64, name string, age int64) Record {
	return *(&Record{}).AddInt64("id", id).AddStr("name", []byte(name)).AddInt64("age", age)
}

func getUser(t *testing.T, db *DB, id int64) (string, int64, bool) {
	t.Helper()
	rec := (&Record{}).AddInt64("id", id)
	ok, err := db.Get("users", rec)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return "", 0, false
	}
	return string(rec.Get("name").Str), rec.Get("age").I64, true
}

func TestRecord(t *testing.T) {
	rec := (&Record{}).AddStr("name", []byte("bob")).AddInt64("age", 30)
	if val := rec.Get("age"); val == nil || val.Type != TYPE_INT64 || val.I64 != 30 {
		t.Fatal("age")
	}
	if val := rec.Get("name"); val == nil || string(val.Str) != "bob" {
		t.Fatal("name")
	}
	if rec.Get("nope") != nil {
		t.Fatal("колонки нет а Get что то нашел")
	}
}

func TestTableCRUD(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openDB(t, path)
	if err := db.TableNew(usersDef()); err != nil {
		t.Fatal(err)
	}
	if err := db.TableNew(usersDef()); err == nil {
		t.Fatal("таблицу создали два раза")
	}

	if ok, err := db.Insert("users", user(1, "alice", 30)); !ok || err != nil {
		t.Fatal("insert", ok, err)
	}
	if ok, _ := db.Insert("users", user(1, "bob", 1)); ok {
		t.Fatal("insert перезаписал существующую строку")
	}
	if ok, _ := db.Update("users", user(2, "bob", 1)); ok {
		t.Fatal("update создал строку которой не было")
	}
	if ok, _ := db.Update("users", user(1, "alice", 31)); !ok {
		t.Fatal("update не прошел")
	}
	if ok, _ := db.Upsert("users", user(2, "bob", 25)); !ok {
		t.Fatal("upsert не прошел")
	}
	if name, age, ok := getUser(t, db, 1); !ok || name != "alice" || age != 31 {
		t.Fatal("get 1:", name, age, ok)
	}
	if ok, _ := db.Delete("users", *(&Record{}).AddInt64("id", 2)); !ok {
		t.Fatal("delete не прошел")
	}
	if _, _, ok := getUser(t, db, 2); ok {
		t.Fatal("удаленная строка на месте")
	}

	if _, err := db.Insert("users", *(&Record{}).AddInt64("id", 5)); err == nil {
		t.Fatal("строка без колонок пролезла")
	}
	if _, err := db.Insert("nope", user(1, "x", 1)); err == nil {
		t.Fatal("вставили в несуществующую таблицу")
	}
	db.Close()

	db = openDB(t, path)
	defer db.Close()
	if name, _, ok := getUser(t, db, 1); !ok || name != "alice" {
		t.Fatal("после переоткрытия пропало")
	}
	second := usersDef()
	second.Name = "users2"
	if err := db.TableNew(second); err != nil {
		t.Fatal(err)
	}
	if second.Prefixes[0] != TABLE_PREFIX_MIN+1 {
		t.Fatalf("префикс %v", second.Prefixes)
	}
}

func TestTableDefIndexes(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	tdef := &TableDef{
		Name:    "t1",
		Cols:    []string{"k1", "k2", "v1", "v2"},
		Types:   []uint32{TYPE_BYTES, TYPE_INT64, TYPE_BYTES, TYPE_BYTES},
		Indexes: [][]string{{"k1", "k2"}, {"v1"}, {"v2", "k2"}},
	}
	if err := db.TableNew(tdef); err != nil {
		t.Fatal(err)
	}
	// pk дописался в хвост каждого индекса
	if got := fmt.Sprint(tdef.Indexes); got != "[[k1 k2] [v1 k1 k2] [v2 k2 k1]]" {
		t.Fatal(got)
	}
	if fmt.Sprint(tdef.Prefixes) != "[100 101 102]" {
		t.Fatal(tdef.Prefixes)
	}

	bad := &TableDef{
		Name: "t2", Cols: []string{"a", "b"}, Types: []uint32{TYPE_INT64, TYPE_INT64},
		Indexes: [][]string{{"b"}},
	}
	if err := db.TableNew(bad); err == nil {
		t.Fatal("pk не в начале, а таблица создалась")
	}
}

package table

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yogksai/gitDB/btree"
)

// сколько ключей лежит под префиксом, прямо в kv
func keysUnder(db *DB, prefix uint32) int {
	var tx DBTX
	db.Begin(&tx)
	defer db.Abort(&tx)
	start, end := encodeKey(nil, prefix, nil), encodeKey(nil, prefix+1, nil)
	count := 0
	for iter := tx.kv.Seek(start, btree.CMP_GE, end, btree.CMP_LT); iter.Valid(); iter.Next() {
		if key, _ := iter.Deref(); string(key) >= string(end) {
			break
		}
		count++
	}
	return count
}

func TestTableDrop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openDB(t, path)
	def := usersDef()
	def.Indexes = append(def.Indexes, []string{"age"})
	if err := db.TableNew(def); err != nil {
		t.Fatal(err)
	}
	other := &TableDef{Name: "other", Cols: []string{"k"}, Types: []uint32{TYPE_INT64}, Indexes: [][]string{{"k"}}}
	if err := db.TableNew(other); err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 300; i++ {
		ok, err := db.Insert("users", user(i, "u", i%10))
		mustOK(t, ok, err)
		ok, err = db.Insert("other", *(&Record{}).AddInt64("k", i))
		mustOK(t, ok, err)
	}
	prefixes := def.Prefixes
	if keysUnder(db, prefixes[0]) != 300 || keysUnder(db, prefixes[1]) != 300 {
		t.Fatal("ключи не легли")
	}

	if err := db.TableDrop("users"); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range prefixes {
		if n := keysUnder(db, prefix); n != 0 {
			t.Fatalf("под префиксом %d осталось %d ключей", prefix, n)
		}
	}
	if keysUnder(db, other.Prefixes[0]) != 300 {
		t.Fatal("соседняя таблица пострадала")
	}
	if err := db.TableDrop("users"); err == nil || !strings.Contains(err.Error(), "table not found") {
		t.Fatal("второй drop:", err)
	}
	if err := db.TableDrop("@table"); err == nil {
		t.Fatal("служебную таблицу снесли")
	}

	// после переоткрытия таблицы нет, и ее можно создать заново, пустую
	db.Close()
	db = openDB(t, path)
	defer db.Close()
	if _, err := db.Get("users", (&Record{}).AddInt64("id", 1)); err == nil {
		t.Fatal("таблица пережила переоткрытие")
	}
	if err := db.TableNew(usersDef()); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := getUser(t, db, 1); ok {
		t.Fatal("в новой таблице старые строки")
	}
}

func TestTableDropForeignKeys(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	if err := db.TableNew(usersDef()); err != nil {
		t.Fatal(err)
	}
	orders := &TableDef{
		Name: "orders", Cols: []string{"id", "user_id"}, Types: []uint32{TYPE_INT64, TYPE_INT64},
		Indexes:     [][]string{{"id"}},
		ForeignKeys: []ForeignKey{{Cols: []string{"user_id"}, Table: "users", RefCols: []string{"id"}}},
	}
	if err := db.TableNew(orders); err != nil {
		t.Fatal(err)
	}
	if err := db.TableDrop("users"); err == nil || !strings.Contains(err.Error(), "table orders references it") {
		t.Fatal("родителя с детьми снесли:", err)
	}
	if err := db.TableDrop("orders"); err != nil {
		t.Fatal(err)
	}
	// ребенка нет, родитель про него забыл и теперь удаляется
	var tx DBTX
	db.Begin(&tx)
	users := GetTableDef(&tx, "users")
	db.Abort(&tx)
	if users.ReferencedBy != nil {
		t.Fatal("ReferencedBy остался", users.ReferencedBy)
	}
	if err := db.TableDrop("users"); err != nil {
		t.Fatal(err)
	}
}

// свет вырубили после коммита DROP, но до сноса ключей
func TestTableDropPurgeAfterCrash(t *testing.T) {
	old := purgeBatch
	purgeBatch = 7 // чтобы снос шел в несколько пачек
	defer func() { purgeBatch = old }()

	path := filepath.Join(t.TempDir(), "test.db")
	db := openDB(t, path)
	def := usersDef()
	def.Indexes = append(def.Indexes, []string{"age"})
	if err := db.TableNew(def); err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 50; i++ {
		ok, err := db.Insert("users", user(i, "u", i))
		mustOK(t, ok, err)
	}

	var tx DBTX
	db.Begin(&tx)
	if err := tx.TableDrop("users"); err != nil {
		t.Fatal(err)
	}
	if err := db.kv.Commit(&tx.kv); err != nil { // коммит мимо DB.Commit, снос не запустится
		t.Fatal(err)
	}
	if keysUnder(db, def.Prefixes[0]) != 50 || keysUnder(db, def.Prefixes[1]) != 50 {
		t.Fatal("ключи должны были остаться до сноса")
	}
	db.Begin(&tx)
	prefixes, err := droppedPrefixes(&tx)
	db.Abort(&tx)
	if err != nil || len(prefixes) != 2 {
		t.Fatal("список на снос:", prefixes, err)
	}
	db.Close()

	db = openDB(t, path) // Open довозит мусор
	defer db.Close()
	for _, prefix := range def.Prefixes {
		if n := keysUnder(db, prefix); n != 0 {
			t.Fatalf("под префиксом %d осталось %d", prefix, n)
		}
	}
	db.Begin(&tx)
	prefixes, err = droppedPrefixes(&tx)
	db.Abort(&tx)
	if err != nil || prefixes != nil {
		t.Fatal("список не опустел:", prefixes, err)
	}
}

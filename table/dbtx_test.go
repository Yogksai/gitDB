package table

import (
	"path/filepath"
	"testing"
)

func TestDBTXAtomic(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	tdef := usersDef()
	tdef.Indexes = append(tdef.Indexes, []string{"name"})
	if err := db.TableNew(tdef); err != nil {
		t.Fatal(err)
	}

	// строка влезает, а ключ индекса по name уже нет
	// значит и строка должна откатиться вместе с индексом
	long := string(make([]byte, 1500))
	if _, err := db.Insert("users", user(1, long, 1)); err == nil {
		t.Fatal("слишком длинный ключ индекса пролез")
	}
	if _, _, ok := getUser(t, db, 1); ok {
		t.Fatal("строка осталась без индекса")
	}

	var tx DBTX
	db.Begin(&tx)
	tx.Insert("users", user(2, "bob", 2))
	tx.Insert("users", user(3, "carol", 3))
	other := usersDef()
	other.Name = "other"
	if err := tx.TableNew(other); err != nil {
		t.Fatal(err)
	}
	if ok, _ := tx.Get("users", (&Record{}).AddInt64("id", 2)); !ok {
		t.Fatal("транзакция не видит свои же изменения")
	}
	db.Abort(&tx)
	if _, _, ok := getUser(t, db, 2); ok {
		t.Fatal("откаченная вставка видна")
	}
	if _, err := db.Insert("other", user(1, "x", 1)); err == nil {
		t.Fatal("откаченная таблица существует")
	}

	db.Begin(&tx)
	tx.Insert("users", user(2, "bob", 2))
	tx.Insert("users", user(3, "carol", 3))
	if err := db.Commit(&tx); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := getUser(t, db, 3); !ok {
		t.Fatal("закоммиченная строка пропала")
	}
}

package table

import (
	"errors"
	"path/filepath"
	"testing"
)

func mustOK(t *testing.T, ok bool, err error) {
	t.Helper()
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
}

func TestUnique(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	def := usersDef()
	def.Indexes = append(def.Indexes, []string{"name"})
	def.UniqueCols = []int{0, 1}
	if err := db.TableNew(def); err != nil {
		t.Fatal(err)
	}
	ok, err := db.Insert("users", user(1, "alice", 30))
	mustOK(t, ok, err)
	ok, err = db.Insert("users", user(2, "bob", 30))
	mustOK(t, ok, err)

	var uniqueErr *UniqueError
	if _, err := db.Insert("users", user(3, "alice", 1)); !errors.As(err, &uniqueErr) {
		t.Fatal("дубль name вставился:", err)
	}
	if uniqueErr.Error() != `duplicate key value violates unique constraint "users_name_key"` {
		t.Fatal(uniqueErr)
	}
	// дубль pk это не ошибка unique, а просто false как раньше
	if ok, err := db.Insert("users", user(1, "zed", 1)); ok || err != nil {
		t.Fatal("дубль pk:", ok, err)
	}
	// update своей же строки с тем же name это не дубль
	ok, err = db.Update("users", user(1, "alice", 31))
	mustOK(t, ok, err)
	if _, err := db.Update("users", user(2, "alice", 1)); !errors.As(err, &uniqueErr) {
		t.Fatal("update в чужое имя прошел:", err)
	}
	// освободили имя, теперь можно
	ok, err = db.Update("users", user(1, "alicia", 31))
	mustOK(t, ok, err)
	ok, err = db.Insert("users", user(3, "alice", 1))
	mustOK(t, ok, err)
	// после ошибки ничего не записалось, индекс age не врет
	if name, _, found := getUser(t, db, 2); !found || name != "bob" {
		t.Fatal("строка 2 испортилась:", name)
	}

	// unique индекс на уже заполненную таблицу
	db.Insert("users", user(4, "dave", 31))
	if err := db.IndexNew("users", []string{"age"}, true); err == nil {
		t.Fatal("unique по age создался, а там два 31")
	}
	db.Delete("users", idKey(4))
	if err := db.IndexNew("users", []string{"age"}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Insert("users", user(5, "eve", 30)); !errors.As(err, &uniqueErr) {
		t.Fatal("новый unique индекс не работает:", err)
	}
}

func ordersDef() *TableDef {
	return &TableDef{
		Name:        "orders",
		Cols:        []string{"id", "user_id", "item"},
		Types:       []uint32{TYPE_INT64, TYPE_INT64, TYPE_BYTES},
		Indexes:     [][]string{{"id"}},
		ForeignKeys: []ForeignKey{{Cols: []string{"user_id"}, Table: "users"}},
	}
}

func order(id, userID int64, item string) Record {
	return *(&Record{}).AddInt64("id", id).AddInt64("user_id", userID).AddStr("item", []byte(item))
}

func TestForeignKey(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	if err := db.TableNew(ordersDef()); err == nil {
		t.Fatal("ссылка на несуществующую таблицу")
	}
	if err := db.TableNew(usersDef()); err != nil {
		t.Fatal(err)
	}
	if err := db.TableNew(ordersDef()); err != nil {
		t.Fatal(err)
	}
	var tx DBTX
	db.Begin(&tx)
	orders, users := GetTableDef(&tx, "orders"), GetTableDef(&tx, "users")
	db.Abort(&tx)
	if len(orders.Indexes) != 2 || orders.Indexes[1][0] != "user_id" {
		t.Fatal("индекс под внешний ключ не создался:", orders.Indexes)
	}
	if len(users.ReferencedBy) != 1 || users.ReferencedBy[0] != "orders" {
		t.Fatal("родитель не знает про детей:", users.ReferencedBy)
	}

	db.Insert("users", user(1, "alice", 30))
	db.Insert("users", user(2, "bob", 25))
	ok, err := db.Insert("orders", order(10, 1, "book"))
	mustOK(t, ok, err)

	var fkErr *ForeignKeyError
	if _, err := db.Insert("orders", order(11, 99, "ghost")); !errors.As(err, &fkErr) || fkErr.Parent {
		t.Fatal("заказ на несуществующего юзера:", err)
	}
	if _, err := db.Update("orders", order(10, 99, "book")); !errors.As(err, &fkErr) {
		t.Fatal("update на несуществующего юзера:", err)
	}
	if _, err := db.Delete("users", idKey(1)); !errors.As(err, &fkErr) || !fkErr.Parent {
		t.Fatal("удалили юзера с заказами:", err)
	}
	if fkErr.Error() != `update or delete on table "users" violates foreign key constraint "orders_user_id_fkey" on table "orders"` {
		t.Fatal(fkErr)
	}
	ok, err = db.Delete("users", idKey(2)) // у bob заказов нет
	mustOK(t, ok, err)
	ok, err = db.Delete("orders", idKey(10))
	mustOK(t, ok, err)
	ok, err = db.Delete("users", idKey(1)) // теперь и alice можно
	mustOK(t, ok, err)
}

func TestForeignKeySelf(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	err := db.TableNew(&TableDef{
		Name:        "emp",
		Cols:        []string{"id", "boss"},
		Types:       []uint32{TYPE_INT64, TYPE_INT64},
		Indexes:     [][]string{{"id"}},
		ForeignKeys: []ForeignKey{{Cols: []string{"boss"}, Table: "emp"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	emp := func(id, boss int64) Record { return *(&Record{}).AddInt64("id", id).AddInt64("boss", boss) }
	ok, err := db.Insert("emp", emp(1, 1)) // главный сам себе начальник
	mustOK(t, ok, err)
	ok, err = db.Insert("emp", emp(2, 1))
	mustOK(t, ok, err)
	if _, err := db.Delete("emp", idKey(1)); err == nil {
		t.Fatal("удалили начальника у которого есть подчиненный")
	}
	db.Delete("emp", idKey(2))
	ok, err = db.Delete("emp", idKey(1)) // ссылка только на себя, можно
	mustOK(t, ok, err)
}

func TestForeignKeyBadDefs(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	db.TableNew(usersDef())
	bad := map[string]ForeignKey{
		"не pk":         {Cols: []string{"user_id"}, Table: "users", RefCols: []string{"age"}},
		"нет колонки":   {Cols: []string{"nope"}, Table: "users"},
		"тип не тот":    {Cols: []string{"item"}, Table: "users"},
		"служебная":     {Cols: []string{"user_id"}, Table: "@table"},
		"много колонок": {Cols: []string{"user_id", "id"}, Table: "users"},
	}
	for name, fk := range bad {
		def := ordersDef()
		def.ForeignKeys = []ForeignKey{fk}
		if err := db.TableNew(def); err == nil {
			t.Errorf("%s: создалось", name)
		}
	}
}

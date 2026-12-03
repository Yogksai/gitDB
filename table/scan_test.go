package table

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yogksai/gitDB/btree"
)

func scanIDs(t *testing.T, db *DB, table string, sc *Scanner) []int64 {
	t.Helper()
	var tx DBTX
	db.Begin(&tx)
	defer db.Abort(&tx)
	if err := tx.Scan(table, sc); err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for ; sc.Valid(); sc.Next() {
		var rec Record
		sc.Deref(&rec)
		ids = append(ids, rec.Get("id").I64)
	}
	return ids
}

func scanErr(db *DB, table string, sc *Scanner) error {
	var tx DBTX
	db.Begin(&tx)
	defer db.Abort(&tx)
	return tx.Scan(table, sc)
}

func idKey(id int64) Record { return *(&Record{}).AddInt64("id", id) }

func TestScanPrimaryKey(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	if err := db.TableNew(usersDef()); err != nil {
		t.Fatal(err)
	}
	// с отрицательными, чтобы проверить переворот знакового бита
	for id := int64(-5); id <= 20; id++ {
		if _, err := db.Insert("users", user(id, fmt.Sprint("u", id), id*2)); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		cmp1 int
		from int64
		cmp2 int
		to   int64
		want string
	}{
		{btree.CMP_GE, 3, btree.CMP_LE, 6, "[3 4 5 6]"},
		{btree.CMP_GT, 3, btree.CMP_LT, 6, "[4 5]"},
		{btree.CMP_GE, -2, btree.CMP_LT, 1, "[-2 -1 0]"},
		{btree.CMP_LE, 6, btree.CMP_GE, 3, "[6 5 4 3]"}, // назад
		{btree.CMP_LT, 0, btree.CMP_GT, -4, "[-1 -2 -3]"},
		{btree.CMP_GE, 19, btree.CMP_LE, 100, "[19 20]"}, // до конца таблицы
		{btree.CMP_GE, 7, btree.CMP_LE, 6, "[]"},
	}
	for _, tc := range cases {
		sc := &Scanner{Cmp1: tc.cmp1, Key1: idKey(tc.from), Cmp2: tc.cmp2, Key2: idKey(tc.to)}
		if got := fmt.Sprint(scanIDs(t, db, "users", sc)); got != tc.want {
			t.Errorf("%d %d .. %d %d вышло %s а надо %s", tc.cmp1, tc.from, tc.cmp2, tc.to, got, tc.want)
		}
	}

	bad := &Scanner{Cmp1: btree.CMP_GE, Key1: idKey(1), Cmp2: btree.CMP_GE, Key2: idKey(2)}
	if err := scanErr(db, "users", bad); err == nil {
		t.Fatal("бесконечный диапазон пролез")
	}
}

// pk из двух колонок, ищем только по первой
func TestScanPartialKey(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	tdef := &TableDef{
		Name: "t", Cols: []string{"a", "b", "v"},
		Types:   []uint32{TYPE_INT64, TYPE_BYTES, TYPE_INT64},
		Indexes: [][]string{{"a", "b"}},
	}
	if err := db.TableNew(tdef); err != nil {
		t.Fatal(err)
	}
	for a := int64(1); a <= 3; a++ {
		for _, b := range []string{"x", "y", "z"} {
			rec := (&Record{}).AddInt64("a", a).AddStr("b", []byte(b)).AddInt64("v", 0)
			if _, err := db.Insert("t", *rec); err != nil {
				t.Fatal(err)
			}
		}
	}
	scan := func(cmp1 int, key1 Record, cmp2 int, key2 Record) string {
		sc := &Scanner{Cmp1: cmp1, Key1: key1, Cmp2: cmp2, Key2: key2}
		var tx DBTX
		db.Begin(&tx)
		defer db.Abort(&tx)
		if err := tx.Scan("t", sc); err != nil {
			t.Fatal(err)
		}
		var out []string
		for ; sc.Valid(); sc.Next() {
			var rec Record
			sc.Deref(&rec)
			out = append(out, fmt.Sprintf("%d%s", rec.Get("a").I64, rec.Get("b").Str))
		}
		return fmt.Sprint(out)
	}
	a := func(n int64) Record { return *(&Record{}).AddInt64("a", n) }

	if got := scan(btree.CMP_GE, a(2), btree.CMP_LE, a(2)); got != "[2x 2y 2z]" {
		t.Error("a = 2:", got)
	}
	if got := scan(btree.CMP_GT, a(1), btree.CMP_LE, a(3)); got != "[2x 2y 2z 3x 3y 3z]" {
		t.Error("1 < a <= 3:", got)
	}
	if got := scan(btree.CMP_LE, a(2), btree.CMP_GE, a(2)); got != "[2z 2y 2x]" {
		t.Error("a = 2 назад:", got)
	}
	if got := scan(btree.CMP_GE, Record{}, btree.CMP_LE, Record{}); got != "[1x 1y 1z 2x 2y 2z 3x 3y 3z]" {
		t.Error("вся таблица:", got)
	}

	bad := &Scanner{Cmp1: btree.CMP_GE, Key1: *(&Record{}).AddStr("b", []byte("x")),
		Cmp2: btree.CMP_LE, Key2: *(&Record{}).AddStr("b", []byte("x"))}
	if err := scanErr(db, "t", bad); err == nil {
		t.Error("по b индекса нет, а скан прошел")
	}
}

func TestSecondaryIndex(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	tdef := usersDef()
	tdef.Indexes = append(tdef.Indexes, []string{"age"}, []string{"name"})
	if err := db.TableNew(tdef); err != nil {
		t.Fatal(err)
	}
	upsert := func(id int64, name string, age int64) {
		if _, err := db.Upsert("users", user(id, name, age)); err != nil {
			t.Fatal(err)
		}
	}
	upsert(1, "alice", 30)
	upsert(2, "bob", 25)
	upsert(3, "carol", 30)
	upsert(4, "dave", 40)

	age := func(n int64) Record { return *(&Record{}).AddInt64("age", n) }
	byAge := func(from, to int64) string {
		sc := &Scanner{Cmp1: btree.CMP_GE, Key1: age(from), Cmp2: btree.CMP_LE, Key2: age(to)}
		return fmt.Sprint(scanIDs(t, db, "users", sc))
	}
	if got := byAge(30, 30); got != "[1 3]" {
		t.Fatal("age 30:", got)
	}
	// старый ключ индекса должен уйти
	upsert(1, "alice", 41)
	if got := byAge(30, 30); got != "[3]" {
		t.Fatal("после апдейта age 30:", got)
	}
	if got := byAge(40, 50); got != "[4 1]" {
		t.Fatal("age 40..50:", got)
	}
	if ok, err := db.Delete("users", idKey(3)); !ok || err != nil {
		t.Fatal("delete", ok, err)
	}
	if got := byAge(0, 100); got != "[2 4 1]" {
		t.Fatal("все по age:", got)
	}

	name := func(s string) Record { return *(&Record{}).AddStr("name", []byte(s)) }
	sc := &Scanner{Cmp1: btree.CMP_GT, Key1: name("b"), Cmp2: btree.CMP_LT, Key2: name("e")}
	if got := fmt.Sprint(scanIDs(t, db, "users", sc)); got != "[2 4]" {
		t.Fatal("name в (b, e):", got)
	}
}

// индекс на таблицу где уже есть строки, старые строки должны попасть в индекс
func TestIndexNewBackfill(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	if err := db.TableNew(usersDef()); err != nil {
		t.Fatal(err)
	}
	db.Insert("users", user(1, "alice", 30))
	db.Insert("users", user(2, "bob", 25))
	if err := db.IndexNew("users", []string{"age"}, false); err != nil {
		t.Fatal(err)
	}
	if err := db.IndexNew("users", []string{"age"}, false); err == nil {
		t.Fatal("один и тот же индекс создался два раза")
	}
	db.Insert("users", user(3, "carol", 27)) // новая строка, индекс уже живой

	age := func(n int64) Record { return *(&Record{}).AddInt64("age", n) }
	sc := &Scanner{Cmp1: btree.CMP_GE, Key1: age(0), Cmp2: btree.CMP_LE, Key2: age(100)}
	if got := fmt.Sprint(scanIDs(t, db, "users", sc)); got != "[2 3 1]" {
		t.Fatal("по age:", got)
	}
}

// CREATE INDEX читает пачками, на стыке пачек ни одна строка не теряется и не дублируется
func TestIndexNewBatches(t *testing.T) {
	old := indexBatch
	indexBatch = 3
	defer func() { indexBatch = old }()

	db := openDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	if err := db.TableNew(usersDef()); err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 10; i++ { // 10 строк это 3 полные пачки и хвост из одной
		db.Insert("users", user(i, fmt.Sprint("user", i), 100-i))
	}
	if err := db.IndexNew("users", []string{"age"}, false); err != nil {
		t.Fatal(err)
	}
	age := func(n int64) Record { return *(&Record{}).AddInt64("age", n) }
	sc := &Scanner{Cmp1: btree.CMP_GE, Key1: age(0), Cmp2: btree.CMP_LE, Key2: age(1000)}
	if got := fmt.Sprint(scanIDs(t, db, "users", sc)); got != "[10 9 8 7 6 5 4 3 2 1]" {
		t.Fatal("по age:", got)
	}

	// дубль в разных пачках (строка 1 и строка 9), unique все равно его видит
	db.Insert("users", user(11, "dup", 99))
	if err := db.IndexNew("users", []string{"age"}, true); err == nil || !strings.Contains(err.Error(), "duplicated") {
		t.Fatal("unique с дублем создался:", err)
	}
	// ровно 12 строк, это 4 полные пачки, последняя пачка пустая
	db.Delete("users", idKey(11))
	db.Insert("users", user(11, "u11", 50))
	db.Insert("users", user(12, "u12", 51))
	if err := db.IndexNew("users", []string{"name"}, true); err != nil {
		t.Fatal(err)
	}
	name := func(s string) Record { return *(&Record{}).AddStr("name", []byte(s)) }
	sc = &Scanner{Cmp1: btree.CMP_GE, Key1: name(""), Cmp2: btree.CMP_LE, Key2: name("zzz")}
	if got := len(scanIDs(t, db, "users", sc)); got != 12 {
		t.Fatal("в индексе по name строк:", got)
	}
}

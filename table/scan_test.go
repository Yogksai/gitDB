package table

import (
	"fmt"
	"path/filepath"
	"testing"

	"GitDB/btree"
)

func scanIDs(t *testing.T, db *DB, table string, sc *Scanner) []int64 {
	t.Helper()
	if err := db.Scan(table, sc); err != nil {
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
	if err := db.Scan("users", bad); err == nil {
		t.Fatal("бесконечный диапазон пролез")
	}
}

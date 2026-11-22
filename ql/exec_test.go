package ql

import (
	"fmt"
	"path/filepath"
	"testing"

	"GitDB/table"
)

func openTestDB(t *testing.T, path string) *table.DB {
	t.Helper()
	db := &table.DB{Path: path}
	if err := db.Open(); err != nil {
		t.Fatal(err)
	}
	return db
}

func evalSQL(t *testing.T, expr string, env table.Record) (table.Value, error) {
	t.Helper()
	stmt := mustParse(t, "select "+expr+" from t").(*QLSelect)
	ctx := evalContext{env: env}
	eval(&ctx, stmt.Output[0])
	return ctx.out, ctx.err
}

func cellString(val table.Value) string {
	if val.Type == table.TYPE_BYTES {
		return string(val.Str)
	}
	return fmt.Sprint(val.I64)
}

func TestEval(t *testing.T) {
	env := *(&table.Record{}).AddInt64("a", 10).AddStr("s", []byte("hi"))
	cases := map[string]string{
		"a + 2 * 3":             "16",
		"-a % 3":                "-1",
		"a / 3":                 "3",
		"s + '!'":               "hi!",
		"a > 5 and s = 'hi'":    "1",
		"not (a > 5) or a = 11": "0",
		"(a, s) > (10, 'ha')":   "1",
		"(a, s) < (10, 'ha')":   "0",
		"a != 10":               "0",
		"0 and (1 / 0)":         "0", // правая часть даже не считается
	}
	for expr, want := range cases {
		val, err := evalSQL(t, expr, env)
		if err != nil {
			t.Errorf("%s: %v", expr, err)
			continue
		}
		if got := cellString(val); got != want {
			t.Errorf("%s = %s а надо %s", expr, got, want)
		}
	}
	for _, expr := range []string{"a / 0", "a + s", "nope", "-s", "(a, s)", "a = 'x'"} {
		if _, err := evalSQL(t, expr, env); err == nil {
			t.Errorf("должно было упасть: %s", expr)
		}
	}
}

func TestScanInit(t *testing.T) {
	db := openTestDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	tdef := &table.TableDef{
		Name: "t", Cols: []string{"a", "b", "v"},
		Types:   []uint32{table.TYPE_INT64, table.TYPE_INT64, table.TYPE_BYTES},
		Indexes: [][]string{{"a", "b"}, {"v"}},
	}
	if err := db.TableNew(tdef); err != nil {
		t.Fatal(err)
	}
	for a := int64(1); a <= 3; a++ {
		for b := int64(1); b <= 2; b++ {
			rec := (&table.Record{}).AddInt64("a", a).AddInt64("b", b).AddStr("v", []byte(fmt.Sprint("v", a*10+b)))
			db.Insert("t", *rec)
		}
	}
	run := func(where string) string {
		stmt := mustParse(t, "select a from t "+where).(*QLSelect)
		var sc table.Scanner
		if err := scanInit(&stmt.QLScan, &sc); err != nil {
			return "error: " + err.Error()
		}
		var tx table.DBTX
		db.Begin(&tx)
		defer db.Abort(&tx)
		if err := tx.Scan("t", &sc); err != nil {
			return "error: " + err.Error()
		}
		var out []string
		for ; sc.Valid(); sc.Next() {
			var rec table.Record
			sc.Deref(&rec)
			out = append(out, fmt.Sprintf("%d%d", rec.Get("a").I64, rec.Get("b").I64))
		}
		return fmt.Sprint(out)
	}
	cases := map[string]string{
		"":                                    "[11 12 21 22 31 32]",
		"index by a = 2":                      "[21 22]",
		"index by a > 1":                      "[21 22 31 32]",
		"index by a <= 2":                     "[22 21 12 11]",
		"index by a > 1 and a < 3":            "[21 22]",
		"index by a < 3 and a > 1":            "[22 21]",
		"index by (a, b) > (1, 1) and a <= 2": "[12 21 22]",
		"index by v >= 'v22'":                 "[22 31 32]", // по вторичному
		"index by b = 1":                      "error: no index",
	}
	for where, want := range cases {
		if got := run(where); got != want {
			t.Errorf("%q вышло %s а надо %s", where, got, want)
		}
	}
}

func TestExecSQL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openTestDB(t, path)
	exec := func(sql string) *QLResult {
		t.Helper()
		res, err := Exec(db, sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return res
	}
	rows := func(sql string) string {
		t.Helper()
		var out []string
		for _, row := range exec(sql).Rows {
			var cells []string
			for _, val := range row {
				cells = append(cells, cellString(val))
			}
			out = append(out, fmt.Sprint(cells))
		}
		return fmt.Sprint(out)
	}

	exec(`create table users (
		name string, id int64, age int64,
		index (age),
		primary key (id),
	)`)
	res := exec(`insert into users (id, name, age) values
		(1, 'alice', 30), (2, 'bob', 25), (3, 'carol', 30), (4, 'dave', 40), (5, 'eve', -1)`)
	if res.Affected != 5 {
		t.Fatal("вставилось", res.Affected)
	}

	cases := map[string]string{
		"select name from users index by id = 2":                          "[[bob]]",
		"select id, name from users index by id > 3":                      "[[4 dave] [5 eve]]",
		"select id from users index by id <= 2":                           "[[2] [1]]",
		"select name from users index by age = 30":                        "[[alice] [carol]]",
		"select id from users filter age >= 30 and name != 'carol'":       "[[1] [4]]",
		"select id, age * 2 as dbl from users index by id > 1 limit 1, 2": "[[3 60] [4 80]]",
		"select * from users index by id = 5":                             "[[5 eve -1]]",
		"select name + '!' from users index by age < 30 and age > 0":      "[[bob!]]",
	}
	for sql, want := range cases {
		if got := rows(sql); got != want {
			t.Errorf("%s:\n вышло %s\n надо  %s", sql, got, want)
		}
	}
	if names := exec("select id, age * 2 as dbl from users index by id = 1").Names; fmt.Sprint(names) != "[id dbl]" {
		t.Error("имена колонок:", names)
	}

	if exec("update users set age = age + 1 filter age = 30").Affected != 2 {
		t.Fatal("update задел не столько")
	}
	if got := rows("select id from users index by age = 31"); got != "[[1] [3]]" {
		t.Error("после update:", got)
	}
	if exec("delete from users index by id >= 4").Affected != 2 {
		t.Fatal("delete задел не столько")
	}

	// вторая строка кривая, первая тоже не должна остаться
	if _, err := Exec(db, "insert into users (id, name, age) values (10, 'x', 1), (11, 'y', 'bad')"); err == nil {
		t.Fatal("строка вместо числа пролезла")
	}
	if got := rows("select id from users index by id = 10"); got != "[]" {
		t.Error("половина insert осталась:", got)
	}
	if _, err := Exec(db, "update users set id = 9"); err == nil {
		t.Error("pk поменялся")
	}
	if _, err := Exec(db, "select x from nope"); err == nil {
		t.Error("селект из несуществующей таблицы прошел")
	}
	db.Close()

	db = openTestDB(t, path)
	defer db.Close()
	if got := rows("select name, age from users"); got != "[[alice 31] [bob 25] [carol 31]]" {
		t.Error("после переоткрытия:", got)
	}
}

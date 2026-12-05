package ql

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yogksai/gitDB/btree"
	"github.com/Yogksai/gitDB/table"
)

func openTestDB(t *testing.T, path string) *table.DB {
	t.Helper()
	db := &table.DB{Path: path, NewCommitMode: table.COMMIT_AUTO}
	if err := db.Open(); err != nil {
		t.Fatal(err)
	}
	return db
}

func mustExec(t *testing.T, db *table.DB, sql string) *QLResult {
	t.Helper()
	res, err := Exec(db, sql)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return res
}

func rowsString(res *QLResult) string {
	var out []string
	for _, row := range res.Rows {
		var cells []string
		for _, val := range row {
			cells = append(cells, cellString(val))
		}
		out = append(out, strings.Join(cells, " "))
	}
	return "[" + strings.Join(out, ", ") + "]"
}

// какой диапазон планировщик вытащил из WHERE
func TestPlanScan(t *testing.T) {
	tdef := &table.TableDef{
		Name: "t", Cols: []string{"a", "b", "v"},
		Types:   []uint32{table.TYPE_INT64, table.TYPE_INT64, table.TYPE_BYTES},
		Indexes: [][]string{{"a", "b"}, {"v", "a", "b"}},
	}
	show := func(where string) string {
		var node QLNode
		if where != "" {
			node = mustParse(t, "select 1 from t where "+where).(*QLSelect).Where
		}
		sc := planScan(tdef, "t", node, table.Record{})
		key := func(rec table.Record) string {
			var parts []string
			for i, col := range rec.Cols {
				parts = append(parts, col+"="+cellString(rec.Vals[i]))
			}
			return strings.Join(parts, ",")
		}
		cmp := map[int]string{btree.CMP_GE: ">=", btree.CMP_GT: ">", btree.CMP_LT: "<", btree.CMP_LE: "<="}
		return fmt.Sprintf("%s(%s) .. %s(%s)", cmp[sc.Cmp1], key(sc.Key1), cmp[sc.Cmp2], key(sc.Key2))
	}
	cases := map[string]string{
		"":                       ">=() .. <=()", // вся таблица
		"a = 2":                  ">=(a=2) .. <=(a=2)",
		"2 = a":                  ">=(a=2) .. <=(a=2)",
		"a > 1":                  ">(a=1) .. <=()",
		"a > 1 and a <= 5":       ">(a=1) .. <=(a=5)",
		"10 > a":                 ">=() .. <(a=10)", // перевернули
		"a = 1 and b >= 3":       ">=(a=1,b=3) .. <=(a=1)",
		"b = 1":                  ">=() .. <=()", // b не первая ни в одном индексе
		"v = 'x' and a = 1":      ">=(v=x,a=1) .. <=(v=x,a=1)",
		"a = 1 or a = 2":         ">=() .. <=()", // OR не трогаем
		"a = 'x'":                ">=() .. <=()", // тип не тот, пусть фильтр ругается
		"a = b":                  ">=() .. <=()",
		"a + 0 = 1":              ">=() .. <=()",
		"a = 1 + 1 and v <> 'q'": ">=(a=2) .. <=(a=2)",
	}
	for where, want := range cases {
		if got := show(where); got != want {
			t.Errorf("where %q вышло %s а надо %s", where, got, want)
		}
	}
}

func TestExecSQL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openTestDB(t, path)
	query := func(sql string) string {
		t.Helper()
		return rowsString(mustExec(t, db, sql))
	}

	if tag := mustExec(t, db, `CREATE TABLE users (
		name text NOT NULL,
		id bigint PRIMARY KEY,
		age int
	)`).Tag; tag != "CREATE TABLE" {
		t.Fatal(tag)
	}
	res := mustExec(t, db, `INSERT INTO users (id, name, age) VALUES
		(1, 'alice', 30), (2, 'bob', 25), (3, 'carol', 30), (4, 'dave', 40), (5, 'eve', -1)`)
	if res.Tag != "INSERT 0 5" {
		t.Fatal(res.Tag)
	}
	// индекс на уже заполненную таблицу
	if tag := mustExec(t, db, "CREATE INDEX users_age ON users (age)").Tag; tag != "CREATE INDEX" {
		t.Fatal(tag)
	}

	cases := map[string]string{
		"select name from users where id = 2":                                "[bob]",
		"select id, name from users where id > 3":                            "[4 dave, 5 eve]",
		"select id from users where id <= 2 order by id desc":                "[2, 1]",
		"select name from users where age = 30":                              "[alice, carol]",
		"select id from users where age >= 30 and name <> 'carol'":           "[1, 4]",
		"select id, age * 2 as dbl from users where id > 1 limit 2 offset 1": "[3 60, 4 80]",
		"select * from users where id = 5":                                   "[5 eve -1]",
		"select name || '!' from users where age < 30 and age > 0":           "[bob!]",
		"select name from users order by age desc, name":                     "[dave, alice, carol, bob, eve]",
		"select name, age from users order by 2 limit 1":                     "[eve -1]",
		"select 1 + 1":                        "[2]",
		"select 'a' || 'b' as ab where false": "[]",
	}
	for sql, want := range cases {
		if got := query(sql); got != want {
			t.Errorf("%s:\n вышло %s\n надо  %s", sql, got, want)
		}
	}
	if names := mustExec(t, db, "select id, age * 2 as dbl, age + 1 from users where id = 1").Names; fmt.Sprint(names) != "[id dbl ?column?]" {
		t.Error("имена колонок:", names)
	}
	if names := mustExec(t, db, "select * from users where id = 100").Names; fmt.Sprint(names) != "[id name age]" {
		t.Error("имена для пустого результата:", names)
	}

	// дубликат ключа это ошибка, как в postgres
	if _, err := Exec(db, "insert into users values (1, 'x', 1)"); err == nil || !strings.Contains(err.Error(), "users_pkey") {
		t.Fatal("дубликат вставился:", err)
	}
	if tag := mustExec(t, db, "insert into users values (1, 'x', 1), (6, 'frank', 50) on conflict do nothing").Tag; tag != "INSERT 0 1" {
		t.Fatal("do nothing:", tag)
	}
	mustExec(t, db, "insert into users (id, name, age) values (6, 'frank', 51) on conflict (id) do update set age = excluded.age + age")
	if got := query("select age from users where id = 6"); got != "[101]" {
		t.Fatal("do update:", got)
	}
	if _, err := Exec(db, "insert into users values (7, 'x', 1) on conflict (name) do nothing"); err == nil {
		t.Fatal("конфликт не по pk прошел")
	}

	if tag := mustExec(t, db, "update users set age = age + 1 where age = 30").Tag; tag != "UPDATE 2" {
		t.Fatal(tag)
	}
	if got := query("select id from users where age = 31"); got != "[1, 3]" {
		t.Error("индекс после update:", got)
	}
	if tag := mustExec(t, db, "delete from users where id >= 4").Tag; tag != "DELETE 3" {
		t.Fatal(tag)
	}

	// вторая строка кривая, первая тоже не должна остаться
	if _, err := Exec(db, "insert into users (id, name, age) values (10, 'x', 1), (11, 'y', 'bad')"); err == nil {
		t.Fatal("строка вместо числа пролезла")
	}
	if got := query("select id from users where id = 10"); got != "[]" {
		t.Error("половина insert осталась:", got)
	}
	for _, sql := range []string{
		"update users set id = 9",
		"select x from nope",
		"select * from users where name", // where по строке, а надо булев
		"select name from users order by 5",
		"create index on users (nope)",
	} {
		if _, err := Exec(db, sql); err == nil {
			t.Errorf("прошло а не должно: %s", sql)
		}
	}
	db.Close()

	db = openTestDB(t, path)
	defer db.Close()
	if got := query("select name, age from users"); got != "[alice 31, bob 25, carol 31]" {
		t.Error("после переоткрытия:", got)
	}
}

func TestSession(t *testing.T) {
	db := openTestDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	mustExec(t, db, "create table kv (k text primary key, v int)")

	session := NewSession(db)
	run := func(sql string) (string, error) {
		res, err := session.Exec(sql)
		if err != nil {
			return "", err
		}
		return res.Tag, nil
	}
	mustRun := func(sql string) string {
		t.Helper()
		tag, err := run(sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return tag
	}

	mustRun("begin")
	mustRun("insert into kv values ('a', 1)")
	if got := rowsString(mustExec(t, db, "select k from kv")); got != "[]" {
		t.Fatal("незакоммиченное видно снаружи:", got)
	}
	if tag := mustRun("commit"); tag != "COMMIT" {
		t.Fatal(tag)
	}
	if got := rowsString(mustExec(t, db, "select k from kv")); got != "[a]" {
		t.Fatal("после commit:", got)
	}

	mustRun("begin")
	mustRun("insert into kv values ('b', 2)")
	mustRun("rollback")
	if got := rowsString(mustExec(t, db, "select k from kv")); got != "[a]" {
		t.Fatal("после rollback:", got)
	}

	// ошибка внутри транзакции ломает ее до конца
	mustRun("begin")
	mustRun("insert into kv values ('c', 3)")
	if _, err := run("insert into kv values ('a', 1)"); err == nil {
		t.Fatal("дубликат")
	}
	if _, err := run("select 1"); err == nil || !strings.Contains(err.Error(), "aborted") {
		t.Fatal("сломанная транзакция продолжила работать:", err)
	}
	if tag := mustRun("commit"); tag != "ROLLBACK" {
		t.Fatal("commit сломанной транзакции должен откатить, а вышло", tag)
	}
	if got := rowsString(mustExec(t, db, "select k from kv")); got != "[a]" {
		t.Fatal("c из сломанной транзакции осталась:", got)
	}

	if _, err := run("commit"); err == nil {
		t.Fatal("commit без begin")
	}
	mustRun("begin")
	if _, err := run("begin"); err == nil {
		t.Fatal("begin внутри begin")
	}
	session.Close()
}

func TestDropTable(t *testing.T) {
	db := shopDB(t)
	for sql, want := range map[string]string{
		"drop table nope":          `table "nope" does not exist`,
		"drop table users":         "cannot drop table users because table orders references it",
		"drop table users cascade": "CASCADE is not supported",
		"drop table orders, nope":  `table "nope" does not exist`,
		"drop table @table":        "syntax error",
	} {
		if _, err := Exec(db, sql); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: ошибка %v, надо %q", sql, err, want)
		}
	}
	// orders, nope упал целиком, orders живая
	if got := rowsString(mustExec(t, db, "select count(*) from orders")); got != "[6]" {
		t.Fatalf("orders после неудачного drop: %s", got)
	}

	// внутри транзакции drop откатывается
	session := NewSession(db)
	defer session.Close()
	for _, sql := range []string{"begin", "drop table orders", "rollback"} {
		if _, err := session.Exec(sql); err != nil {
			t.Fatal(sql, err)
		}
	}
	if got := rowsString(mustExec(t, db, "select count(*) from orders")); got != "[6]" {
		t.Fatalf("rollback не вернул orders: %s", got)
	}

	if res := mustExec(t, db, "drop table if exists nope, orders, users restrict"); res.Tag != "DROP TABLE" {
		t.Fatal(res.Tag)
	}
	if _, err := Exec(db, "select * from users"); err == nil {
		t.Fatal("users пережила drop")
	}
	mustExec(t, db, "create table users (id bigint primary key, name text)")
	if got := rowsString(mustExec(t, db, "select count(*) from users")); got != "[0]" {
		t.Fatalf("новая users не пустая: %s", got)
	}
}

func TestVacuumSQL(t *testing.T) {
	db := shopDB(t)
	mustExec(t, db, "drop table orders")
	res := mustExec(t, db, "vacuum")
	if !strings.HasPrefix(res.Tag, "VACUUM ") || !strings.Contains(res.Tag, "MB -> ") {
		t.Fatal(res.Tag)
	}
	if got := rowsString(mustExec(t, db, "select name from users where id = 3")); got != "[carol]" {
		t.Fatalf("после vacuum users: %s", got)
	}
	mustExec(t, db, "vacuum full")

	// внутри своей транзакции нельзя, как в postgres
	session := NewSession(db)
	defer session.Close()
	if _, err := session.Exec("begin"); err != nil {
		t.Fatal(err)
	}
	if _, err := session.Exec("vacuum"); err == nil || !strings.Contains(err.Error(), "inside a transaction block") {
		t.Fatal("vacuum в транзакции:", err)
	}
	// а пока чужая транзакция открыта, отказ
	if _, err := Exec(db, "vacuum"); err == nil || !strings.Contains(err.Error(), "other transactions are open") {
		t.Fatal("vacuum при чужой транзакции:", err)
	}
	if _, err := session.Exec("rollback"); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "vacuum")
}

// BEGIN ... COMMIT это один коммит, в сообщении все запросы кроме select
func TestCommitLogSQL(t *testing.T) {
	db := openTestDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	mustExec(t, db, "create table kv (k text primary key, v int)")

	session := NewSession(db)
	defer session.Close()
	for _, sql := range []string{
		"begin", "insert into kv values ('a', 1), ('b', 2)", "select * from kv",
		"update kv set v = 3\n where k = 'a';", "commit",
		"begin", "delete from kv", "rollback",
	} {
		if _, err := session.Exec(sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	res := mustExec(t, db, "select message, changes, rows_added, rows_updated from gitdb_log where rows_added > 0")
	want := `[insert into kv values ('a', 1), ('b', 2); update kv set v = 3  where k = 'a' kv: +2 ~1 2 1]`
	if got := rowsString(res); got != want {
		t.Fatalf("got %s\nwant %s", got, want)
	}
	if res := mustExec(t, db, "select count(*) from gitdb_log"); rowsString(res) != "[2]" {
		t.Fatalf("откат оставил коммит: %s", rowsString(res))
	}
	if _, err := Exec(db, "update gitdb_log set message = 'x'"); err == nil {
		t.Fatal("update gitdb_log прошел") // delete можно, это чистка истории (TestTruncateLog)
	}
}

func TestAsOfSQL(t *testing.T) {
	db := openTestDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	mustExec(t, db, "create table kv (k text primary key, v int)")
	mustExec(t, db, "insert into kv values ('a', 1), ('b', 2)") // коммит 2
	mustExec(t, db, "update kv set v = 10 where k = 'a'")       // 3
	mustExec(t, db, "delete from kv where k = 'b'")             // 4
	hash := string(mustExec(t, db, "select hash from gitdb_log where id = 2").Rows[0][0].Str)

	cases := map[string]string{
		"select * from kv as of 2":                                        "[a 1, b 2]",
		"select * from kv as of 3 x where x.v > 5":                        "[a 10]",
		"select * from kv as of '" + hash[:8] + "'":                       "[a 1, b 2]",
		"select * from kv as of 2 x join kv as of 2 y on x.k = y.k":       "[a 1 a 1, b 2 b 2]",
		"select count(*) from kv as of 4":                                 "[1]",
		"select * from kv as b where b.k = 'a'":                           "[a 10]", // обычный алиас не сломался
		"select * from kv as of 2 join kv as of '" + hash + "' z on true": "[a 1 a 1, a 1 b 2, b 2 a 1, b 2 b 2]",
	}
	for sql, want := range cases {
		if got := rowsString(mustExec(t, db, sql)); got != want {
			t.Errorf("%s\n got  %s\n want %s", sql, got, want)
		}
	}
	for sql, want := range map[string]string{
		"select * from kv as of 2 x join kv as of 3 y on x.k = y.k": "different AS OF",
		"select * from kv as of 2 x join kv y on x.k = y.k":         "different AS OF",
		"select * from kv as of 77":                                 "not found",
		"select * from kv as of":                                    "expected a commit id",
		"set gitdb.keep_commits = lots":                             "invalid value",
		"set work_mem = 4":                                          "unrecognized configuration parameter",
	} {
		if _, err := Exec(db, sql); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: ждали ошибку %q, получили %v", sql, want, err)
		}
	}
	plan := rowsString(mustExec(t, db, "explain select * from kv as of 2"))
	if !strings.Contains(plan, "read kv as of 2") {
		t.Errorf("explain не пишет версию: %s", plan)
	}

	mustExec(t, db, "set gitdb.keep_commits to 2")
	if got := rowsString(mustExec(t, db, "show gitdb.keep_commits")); got != "[2]" {
		t.Errorf("show: %s", got)
	}
	if _, err := Exec(db, "select * from kv as of 2"); err == nil || !strings.Contains(err.Error(), "last 2 commits") {
		t.Errorf("коммит вне окна: %v", err)
	}
	mustExec(t, db, "set gitdb.keep_commits = all")
	if got := rowsString(mustExec(t, db, "show gitdb.keep_commits")); got != "[all]" {
		t.Errorf("show all: %s", got)
	}
}

// AS OF внутри BEGIN читает свой снимок и не трогает транзакцию, SET внутри нельзя
func TestAsOfInSession(t *testing.T) {
	db := openTestDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	mustExec(t, db, "create table kv (k text primary key, v int)")
	mustExec(t, db, "insert into kv values ('a', 1)") // 2

	session := NewSession(db)
	defer session.Close()
	exec := func(sql string) (string, error) {
		res, err := session.Exec(sql)
		if err != nil {
			return "", err
		}
		return rowsString(res), nil
	}
	exec("begin")
	exec("update kv set v = 5 where k = 'a'")
	if got, err := exec("select * from kv as of 2"); err != nil || got != "[a 1]" {
		t.Fatalf("as of внутри begin: %s %v", got, err)
	}
	if got, _ := exec("select * from kv"); got != "[a 5]" {
		t.Fatalf("своя транзакция пропала: %s", got)
	}
	if got, err := exec("show gitdb.keep_commits"); err != nil || got != "[100]" {
		t.Fatalf("show внутри begin: %s %v", got, err)
	}
	if _, err := exec("set gitdb.keep_commits = 5"); err == nil {
		t.Fatal("set внутри begin прошел")
	}
	if tag, _ := session.Exec("commit"); tag.Tag != "ROLLBACK" {
		t.Fatalf("после ошибки commit должен откатить, а вышло %s", tag.Tag)
	}
}

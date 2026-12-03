package ql

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yogksai/gitDB/table"
)

// магазинчик, на нем гоняем join, group by, like и ограничения
func shopDB(t *testing.T) *table.DB {
	t.Helper()
	db := openTestDB(t, filepath.Join(t.TempDir(), "test.db"))
	t.Cleanup(func() { db.Close() })
	for _, sql := range []string{
		`CREATE TABLE users (id bigint PRIMARY KEY, name text NOT NULL, email text UNIQUE, city text)`,
		`CREATE TABLE orders (
			id bigint PRIMARY KEY,
			user_id bigint NOT NULL REFERENCES users,
			item text,
			price int
		)`,
		`INSERT INTO users VALUES
			(1, 'alice', 'alice@x.kz', 'almaty'),
			(2, 'bob', 'bob@x.kz', 'astana'),
			(3, 'carol', 'carol@x.kz', 'almaty'),
			(4, 'dave', 'dave@x.kz', 'shymkent')`,
		`INSERT INTO orders VALUES
			(10, 1, 'book', 500), (11, 1, 'pen', 50), (12, 2, 'book', 700),
			(13, 3, 'lamp', 1500), (14, 3, 'pen', 60), (15, 3, 'book', 450)`,
	} {
		mustExec(t, db, sql)
	}
	return db
}

func TestJoin(t *testing.T) {
	db := shopDB(t)
	cases := map[string]string{
		"select u.name, o.item from users u join orders o on o.user_id = u.id where o.price > 400 order by o.id": "[alice book, bob book, carol lamp, carol book]",
		// голое имя если оно только у одной таблицы
		"select name, item from users join orders on user_id = users.id where item = 'pen' order by name": "[alice pen, carol pen]",
		// порядок таблиц наоборот, тоже работает
		"select o.id, u.city from orders o inner join users u on u.id = o.user_id where u.city = 'astana'": "[12 astana]",
		"select u.id, o.* from users u join orders o on o.user_id = u.id where o.id = 13":                  "[3 13 3 lamp 1500]",
		// через запятую это cross join, условие в where
		"select count(*) from users, orders":                                              "[24]",
		"select u.name from users u, orders o where o.user_id = u.id and o.item = 'lamp'": "[carol]",
		// три таблицы, сама на себя с алиасами
		"select a.name, b.name from users a join users b on a.city = b.city and a.id < b.id":                                                                    "[alice carol]",
		"select u.name, o1.item, o2.item from users u join orders o1 on o1.user_id = u.id join orders o2 on o2.user_id = u.id and o2.id > o1.id where u.id = 1": "[alice book pen]",
	}
	for sql, want := range cases {
		if got := rowsString(mustExec(t, db, sql)); got != want {
			t.Errorf("%s\n вышло %s\n надо  %s", sql, got, want)
		}
	}
	if names := mustExec(t, db, "select * from users u join orders o on o.user_id = u.id where o.id = 10").Names; fmt.Sprint(names) != "[id name email city id user_id item price]" {
		t.Error("имена для *:", names)
	}
	bad := map[string]string{
		"select id from users join orders on user_id = users.id":                       "ambiguous",
		"select x.name from users u":                                                   "missing FROM-clause entry",
		"select u.price from users u":                                                  "does not exist",
		"select * from users u join orders o on o.user_id = z.id":                      "missing FROM-clause entry",
		"select * from users u join orders o on o.user_id = p.id join users p on true": "invalid reference",
		"select * from users join users on true":                                       "specified more than once",
		"select * from users u left join orders o on o.user_id = u.id":                 "NULL",
	}
	for sql, want := range bad {
		if _, err := Exec(db, sql); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", sql, err)
		}
	}
}

// при join индекс внутренней таблицы выбирается по значению из внешней строки
func TestPlanJoin(t *testing.T) {
	orders := &table.TableDef{
		Name: "orders", Cols: []string{"id", "user_id", "item"},
		Types:   []uint32{table.TYPE_INT64, table.TYPE_INT64, table.TYPE_BYTES},
		Indexes: [][]string{{"id"}, {"user_id", "id"}},
	}
	outer := table.Record{Cols: []string{"u.id", "u.name"}, Vals: []table.Value{{Type: table.TYPE_INT64, I64: 7}, {Type: table.TYPE_BYTES, Str: []byte("x")}}}
	where := mustParse(t, "select 1 from t where o.user_id = u.id and o.item like 'bo%' and u.name = 'x'").(*QLSelect).Where
	sc := planScan(orders, "o", where, outer)
	if fmt.Sprint(sc.Key1.Cols, sc.Key1.Vals[0].I64, sc.Key2.Cols) != "[user_id] 7 [user_id]" {
		t.Fatalf("join не попал в индекс: %+v", sc)
	}
	// без внешней строки u.id неизвестен, индексу отдать нечего
	if sc := planScan(orders, "o", where, table.Record{}); len(sc.Key1.Cols) != 0 {
		t.Fatalf("без outer: %+v", sc)
	}
}

func TestGroupBy(t *testing.T) {
	db := shopDB(t)
	cases := map[string]string{
		"select count(*) from orders": "[6]",
		"select count(*), sum(price), min(price), max(price), avg(price) from orders":        "[6 3260 50 1500 543]",
		"select max(item), min(item) from orders":                                            "[pen book]", // по строкам тоже
		"select count(*) from orders where price > 10000":                                    "[0]",        // пустая таблица это 0, не пусто
		"select sum(price) from orders where price > 10000":                                  "[0]",
		"select user_id, count(*), sum(price) from orders group by user_id order by user_id": "[1 2 550, 2 1 700, 3 3 2010]",
		"select item, count(*) as n from orders group by item order by n desc, item":         "[book 3, pen 2, lamp 1]",
		"select item from orders group by item having count(*) > 1 order by item":            "[book, pen]",
		"select user_id, sum(price) from orders group by 1 order by 2 desc limit 1":          "[3 2010]",
		"select item || '!' as x, count(*) from orders group by x order by x":                "[book! 3, lamp! 1, pen! 2]",
		// с join, сколько потратил каждый город
		"select u.city, sum(o.price) from users u join orders o on o.user_id = u.id group by u.city order by sum(o.price) desc": "[almaty 2560, astana 700]",
		// u.name и name это одна колонка
		"select name, count(*) from users u join orders o on o.user_id = u.id group by u.name order by name": "[alice 2, bob 1, carol 3]",
		"select count(*) * 10 + 1 from users": "[41]",
	}
	for sql, want := range cases {
		if got := rowsString(mustExec(t, db, sql)); got != want {
			t.Errorf("%s\n вышло %s\n надо  %s", sql, got, want)
		}
	}
	if names := mustExec(t, db, "select user_id, count(*), sum(price) total from orders group by user_id").Names; fmt.Sprint(names) != "[user_id count total]" {
		t.Error("имена:", names)
	}
	bad := map[string]string{
		"select item, price from orders group by item":     "must appear in the GROUP BY",
		"select * from orders group by item":               "GROUP BY",
		"select item from orders where count(*) > 1":       "not allowed",
		"select sum(item) from orders":                     "does not exist",
		"select max(price) from orders where price > 9999": "NULL",
		"select count(sum(price)) from orders":             "nested",
		"select lower(item) from orders":                   "does not exist",
		"select sum(*) from orders":                        "count(*)",
		"select item from orders group by count(*)":        "not allowed in GROUP BY",
	}
	for sql, want := range bad {
		if _, err := Exec(db, sql); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", sql, err)
		}
	}
	mustExec(t, db, "create table big (id int primary key, n bigint)")
	mustExec(t, db, "insert into big values (1, 9223372036854775807), (2, 1)")
	if _, err := Exec(db, "select sum(n) from big"); err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Error("переполнение sum:", err)
	}
}

func TestLike(t *testing.T) {
	cases := map[string]bool{
		"'abc' like 'abc'":       true,
		"'abc' like 'a%'":        true,
		"'abc' like '%c'":        true,
		"'abc' like '%b%'":       true,
		"'abc' like 'a_c'":       true,
		"'abc' like 'a_'":        false,
		"'abc' like ''":          false,
		"'' like '%'":            true,
		"'aXbXc' like 'a%b%c'":   true,
		"'abcabd' like '%abd'":   true, // откат к % после неудачи
		"'50%' like '50\\%'":     true,
		"'50x' like '50\\%'":     false,
		"'привет' like 'пр_вет'": true, // _ это символ, а не байт
		"'ABC' like 'abc'":       false,
		"'ABC' ilike 'a%'":       true,
		"'abc' not like 'a%'":    false,
	}
	for expr, want := range cases {
		val, err := evalSQL(t, expr, table.Record{})
		if err != nil {
			t.Errorf("%s: %v", expr, err)
			continue
		}
		if (val.I64 != 0) != want {
			t.Errorf("%s вышло %v", expr, val.I64 != 0)
		}
	}
	if _, err := evalSQL(t, "1 like '1'", table.Record{}); err == nil {
		t.Error("like по числу")
	}

	db := shopDB(t)
	mustExec(t, db, "create index on users (name)")
	if got := rowsString(mustExec(t, db, "select name from users where name like '%o%' order by name")); got != "[bob, carol]" {
		t.Error(got)
	}
	tdef := &table.TableDef{Name: "users", Cols: []string{"id", "name"}, Types: []uint32{table.TYPE_INT64, table.TYPE_BYTES}, Indexes: [][]string{{"id"}, {"name", "id"}}}
	where := mustParse(t, "select 1 from users where name like 'ca%'").(*QLSelect).Where
	sc := planScan(tdef, "users", where, table.Record{})
	if fmt.Sprintf("%s %s", sc.Key1.Vals[0].Str, sc.Key2.Vals[0].Str) != "ca cb" {
		t.Fatalf("like 'ca%%' не стал диапазоном: %+v", sc)
	}
	if got := rowsString(mustExec(t, db, "select name from users where name like 'ca%'")); got != "[carol]" {
		t.Error(got)
	}
}

func TestUniqueSQL(t *testing.T) {
	db := shopDB(t)
	query := func(sql string) string { return rowsString(mustExec(t, db, sql)) }
	if _, err := Exec(db, "insert into users values (5, 'eve', 'alice@x.kz', 'almaty')"); err == nil || !strings.Contains(err.Error(), "users_email_key") {
		t.Fatal("дубль email:", err)
	}
	// do nothing без цели ловит и unique
	mustExec(t, db, "insert into users values (5, 'eve', 'alice@x.kz', 'almaty') on conflict do nothing")
	// do update по email обновляет ту строку, у которой этот email
	mustExec(t, db, "insert into users values (5, 'eve', 'alice@x.kz', 'oral') on conflict (email) do update set city = excluded.city")
	if got := query("select id, city from users where email = 'alice@x.kz'"); got != "[1 oral]" {
		t.Fatal("do update по unique:", got)
	}
	// цель (id) не ловит конфликт по email
	if _, err := Exec(db, "insert into users values (5, 'eve', 'bob@x.kz', 'x') on conflict (id) do nothing"); err == nil {
		t.Fatal("конфликт по email проглотился с целью id")
	}
	if _, err := Exec(db, "insert into users values (5, 'e', 'e', 'x') on conflict (city) do nothing"); err == nil {
		t.Fatal("on conflict по не уникальной колонке")
	}
	if _, err := Exec(db, "update users set email = 'bob@x.kz' where id = 3"); err == nil {
		t.Fatal("update в чужой email")
	}
	mustExec(t, db, "update users set email = 'c@x.kz' where id = 3")

	if _, err := Exec(db, "create unique index on orders (item)"); err == nil {
		t.Fatal("unique по item, а там три book")
	}
	mustExec(t, db, "create table tags (a int, b int, primary key (a, b), unique (b, a))") // unique на pk игнорим
	mustExec(t, db, "create table pairs (id int primary key, x int, y int, constraint xy unique (x, y))")
	mustExec(t, db, "insert into pairs values (1, 1, 1), (2, 1, 2)")
	if _, err := Exec(db, "insert into pairs values (3, 1, 2)"); err == nil || !strings.Contains(err.Error(), "pairs_x_y_key") {
		t.Fatal("составной unique:", err)
	}
}

func TestForeignKeySQL(t *testing.T) {
	db := shopDB(t)
	if _, err := Exec(db, "insert into orders values (20, 99, 'ghost', 1)"); err == nil || !strings.Contains(err.Error(), "orders_user_id_fkey") {
		t.Fatal("заказ на несуществующего:", err)
	}
	if _, err := Exec(db, "delete from users where id = 1"); err == nil || !strings.Contains(err.Error(), `on table "orders"`) {
		t.Fatal("удалили юзера с заказами:", err)
	}
	if tag := mustExec(t, db, "delete from users where id = 4").Tag; tag != "DELETE 1" { // у dave заказов нет
		t.Fatal(tag)
	}
	if _, err := Exec(db, "update orders set user_id = 4 where id = 10"); err == nil {
		t.Fatal("перевесили заказ на удаленного")
	}
	// сначала заказы, потом юзер, в одной транзакции
	session := NewSession(db)
	defer session.Close()
	for _, sql := range []string{"begin", "delete from orders where user_id = 1", "delete from users where id = 1", "commit"} {
		if _, err := session.Exec(sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	if got := rowsString(mustExec(t, db, "select count(*) from users where id = 1")); got != "[0]" {
		t.Fatal(got)
	}

	mustExec(t, db, `create table emp (
		id int primary key,
		boss int,
		constraint boss_fk foreign key (boss) references emp (id) on delete restrict
	)`)
	mustExec(t, db, "insert into emp values (1, 1), (2, 1)")
	if _, err := Exec(db, "delete from emp where id = 1"); err == nil {
		t.Fatal("удалили начальника")
	}
	for _, sql := range []string{
		"create table x (id int primary key, u int references nope)",
		"create table x (id int primary key, u text references users)",
		"create table x (id int primary key, u int references users (name))",
		"create table x (id int primary key, u int references users on delete cascade)",
	} {
		if _, err := Exec(db, sql); err == nil {
			t.Errorf("создалось: %s", sql)
		}
	}
}

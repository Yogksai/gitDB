package csvio

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yogksai/gitDB/ql"
	"github.com/Yogksai/gitDB/table"
)

func TestParseCopy(t *testing.T) {
	cases := map[string]string{
		`\copy users FROM 'users.csv' WITH (FORMAT csv, HEADER)`:              "users [] true users.csv true 44 0",
		`\copy Users (id, Name) from 'a b.csv' csv;`:                          "users [id name] true a b.csv false 44 0",
		`\copy users to 'out.csv' csv header delimiter ';'`:                   "users [] false out.csv true 59 0",
		`\copy t from 'x.csv' with (format csv, header false, delimiter ',')`: "t [] true x.csv false 44 0",
		`\copy big from 'big.csv' with (format csv, header, batch 500)`:       "big [] true big.csv true 44 500",
	}
	for text, want := range cases {
		cmd, err := ParseCopy(text)
		if err != nil {
			t.Errorf("%s: %v", text, err)
			continue
		}
		got := fmt.Sprint(cmd.Table, " ", cmd.Cols, " ", cmd.From, " ", cmd.File, " ", cmd.Header, " ", cmd.Delimiter, " ", cmd.Batch)
		if got != want {
			t.Errorf("%s\n вышло %s\n надо  %s", text, got, want)
		}
	}
	query, err := ParseCopy(`\copy (select name, count(*) from t where name <> ')' group by name) to 'r.csv' csv header`)
	if err != nil || query.Query != `select name, count(*) from t where name <> ')' group by name` || query.From {
		t.Fatalf("%+v %v", query, err)
	}
	for _, bad := range []string{
		`\copy users from users.csv`,
		`\copy users into 'a.csv'`,
		`\copy (select 1) from 'a.csv'`,
		`\copy users from 'a.csv' with (format json)`,
		`\copy users from 'a.csv' delimiter ';;'`,
		`\copy users from 'a.csv' batch 0`,
		`\copy users from 'a.csv' wat`,
		`\copy`,
	} {
		if _, err := ParseCopy(bad); err == nil {
			t.Errorf("распарсилось: %s", bad)
		}
	}
}

func openDB(t *testing.T) *table.DB {
	t.Helper()
	db := &table.DB{Path: filepath.Join(t.TempDir(), "test.db"), NewCommitMode: table.COMMIT_AUTO}
	if err := db.Open(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := ql.Exec(db, "create table users (id bigint primary key, name text, city text)"); err != nil {
		t.Fatal(err)
	}
	return db
}

func query(t *testing.T, db *table.DB, sql string) string {
	t.Helper()
	res, err := ql.Exec(db, sql)
	if err != nil {
		t.Fatal(err)
	}
	var rows []string
	for _, row := range res.Rows {
		var cells []string
		for _, val := range row {
			cells = append(cells, cellText(val))
		}
		rows = append(rows, strings.Join(cells, "|"))
	}
	return strings.Join(rows, ", ")
}

func mustCopy(t *testing.T, text string) *Copy {
	t.Helper()
	cmd, err := ParseCopy(text)
	if err != nil {
		t.Fatal(err)
	}
	return cmd
}

func TestImport(t *testing.T) {
	db := openDB(t)
	// заголовок в другом порядке, кавычки, запятая и перенос строки внутри поля
	data := "city,id,name\n" +
		"almaty,2,bob\n" +
		"\"astana, center\",1,\"alice \"\"the great\"\"\"\n" +
		"oral,3,\"carol\nsecond line\"\n"
	count, err := Import(db, mustCopy(t, `\copy users from 'x' csv header`), strings.NewReader(data))
	if err != nil || count != 3 {
		t.Fatal(count, err)
	}
	if got := query(t, db, "select id, name, city from users"); got != "1|alice \"the great\"|astana, center, 2|bob|almaty, 3|carol\nsecond line|oral" {
		t.Fatal(got)
	}

	// без заголовка по порядку таблицы, свой разделитель
	count, err = Import(db, mustCopy(t, `\copy users from 'x' csv delimiter ';'`), strings.NewReader("4;dave;shymkent\n"))
	if err != nil || count != 1 {
		t.Fatal(count, err)
	}

	// ошибка на третьей строке откатывает весь файл
	bad := "id,name,city\n10,a,x\n11,b,y\nnope,c,z\n"
	if _, err := Import(db, mustCopy(t, `\copy users from 'x' csv header`), strings.NewReader(bad)); err == nil || !strings.Contains(err.Error(), "line 4") {
		t.Fatal("кривое число:", err)
	}
	if got := query(t, db, "select count(*) from users"); got != "4" {
		t.Fatal("половина файла осталась:", got)
	}
	// с BATCH пачки до ошибки остаются
	count, err = Import(db, mustCopy(t, `\copy users from 'x' csv header batch 2`), strings.NewReader(bad))
	if err == nil || count != 2 {
		t.Fatal("batch:", count, err)
	}
	if got := query(t, db, "select count(*) from users"); got != "6" {
		t.Fatal("после batch:", got)
	}

	errorCases := map[string]string{
		"id,name\n20,x\n":             "missing",        // нет колонки city
		"id,name,city,age\n1,a,b,2\n": "does not exist", // лишняя
		"id,name,city\n1,dup,x\n":     "duplicate key",  // pk уже есть
		"id,name,city\n30,a\n":        "expected 3 columns",
	}
	for data, want := range errorCases {
		if _, err := Import(db, mustCopy(t, `\copy users from 'x' csv header`), strings.NewReader(data)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", data, err)
		}
	}
	if _, err := Import(db, mustCopy(t, `\copy nope from 'x' csv`), strings.NewReader("")); err == nil {
		t.Error("нет таблицы")
	}
}

func TestExportRoundTrip(t *testing.T) {
	db := openDB(t)
	ql.Exec(db, `insert into users values (1, 'alice', 'almaty'), (2, 'bob, jr', 'astana'), (3, 'say "hi"', 'almaty')`)

	var out bytes.Buffer
	count, err := Export(db, mustCopy(t, `\copy users to 'x' csv header`), &out)
	if err != nil || count != 3 {
		t.Fatal(count, err)
	}
	want := "id,name,city\n1,alice,almaty\n2,\"bob, jr\",astana\n3,\"say \"\"hi\"\"\",almaty\n"
	if out.String() != want {
		t.Fatalf("%q", out.String())
	}

	// что выгрузили, то и загрузится обратно один в один
	copyDB := &table.DB{Path: filepath.Join(t.TempDir(), "copy.db"), NewCommitMode: table.COMMIT_AUTO}
	copyDB.Open()
	defer copyDB.Close()
	ql.Exec(copyDB, "create table users (id bigint primary key, name text, city text)")
	if _, err := Import(copyDB, mustCopy(t, `\copy users from 'x' csv header`), strings.NewReader(out.String())); err != nil {
		t.Fatal(err)
	}
	if query(t, copyDB, "select * from users") != query(t, db, "select * from users") {
		t.Fatal("туда-обратно не совпало")
	}

	out.Reset()
	count, err = Export(db, mustCopy(t, `\copy (select city, count(*) as n from users group by city order by city) to 'x' csv header`), &out)
	if err != nil || count != 2 || out.String() != "city,n\nalmaty,2\nastana,1\n" {
		t.Fatalf("%d %v %q", count, err, out.String())
	}
	out.Reset()
	if _, err := Export(db, mustCopy(t, `\copy users (name) to 'x' csv`), &out); err != nil || out.String() != "alice\n\"bob, jr\"\n\"say \"\"hi\"\"\"\n" {
		t.Fatalf("%v %q", err, out.String())
	}
}

// каждая пачка это свой коммит в gitdb_log, счетчики прошлой пачки не тащатся в следующую
func TestImportCommitLog(t *testing.T) {
	db := openDB(t)
	data := "1,a,x\n2,b,x\n3,c,x\n"
	if _, err := Import(db, mustCopy(t, `\copy users from 'dir/users.csv' csv batch 2`), strings.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	got := query(t, db, "select message, changes from gitdb_log where rows_added > 0")
	want := `\copy users FROM 'users.csv'|users: +2, \copy users FROM 'users.csv'|users: +1`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

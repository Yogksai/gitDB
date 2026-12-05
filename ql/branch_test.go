package ql

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestBranchSQL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openTestDB(t, path)
	mustExec(t, db, "create table books (id int primary key, title text, price int)")
	mustExec(t, db, "insert into books values (1, 'go', 10), (2, 'sql', 20), (3, 'c', 30)")
	mustExec(t, db, "create branch test")
	mustExec(t, db, "set gitdb.branch = 'test'")
	if got := rowsString(mustExec(t, db, "show gitdb.branch")); got != "[test]" {
		t.Fatalf("show branch: %s", got)
	}
	mustExec(t, db, "update books set price = 15 where id = 1")
	mustExec(t, db, "delete from books where id = 2")
	mustExec(t, db, "insert into books values (4, 'rust', 40)")
	mustExec(t, db, "create table only_test (k int primary key)")

	cases := map[string]string{
		"select * from books":                                                                                "[1 go 15, 3 c 30, 4 rust 40]",
		"select * from gitdb_diff('books', 'main', 'test')":                                                  "[before 1 go 10, after 1 go 15, removed 2 sql 20, added 4 rust 40]",
		"select * from gitdb_diff('books', 'test', 'main')":                                                  "[before 1 go 15, after 1 go 10, added 2 sql 20, removed 4 rust 40]",
		"select * from gitdb_diff('books', 'main')":                                                          "[before 1 go 10, after 1 go 15, removed 2 sql 20, added 4 rust 40]",
		"select id from gitdb_diff('books', 'main', 'test') d where d.diff_type = 'added'":                   "[4]",
		"select count(*) from gitdb_diff('books', 'test', 'test')":                                           "[0]",
		"select * from gitdb_diff('only_test', 'main', 'test')":                                              "[]",
		"select name, current from gitdb_branches":                                                           "[main 0, test 1]",
		"select diff_type, title from gitdb_diff('books', 'main', 'test') order by title, diff_type limit 2": "[after go, before go]",
	}
	for sql, want := range cases {
		if got := rowsString(mustExec(t, db, sql)); got != want {
			t.Errorf("%s\n got  %s\n want %s", sql, got, want)
		}
	}
	// голова test в логе это коммит, diff по номеру и по hash
	head := mustExec(t, db, "select id, hash from gitdb_log order by id desc limit 1").Rows[0]
	if got := rowsString(mustExec(t, db, "select count(*) from gitdb_diff('books', 2, '"+string(head[1].Str[:8])+"')")); got != "[4]" {
		t.Errorf("diff по коммитам: %s", got)
	}
	plan := rowsString(mustExec(t, db, "explain select * from gitdb_diff('books', 'main', 'test')"))
	if !strings.Contains(plan, "read gitdb_diff('books', 'main', 'test')") || !strings.Contains(plan, "computed in memory, 4 rows") {
		t.Errorf("explain: %s", plan)
	}

	for sql, want := range map[string]string{
		"create branch test":                                "already exists",
		"drop branch test":                                  "current branch",
		"set gitdb.branch = 'nope'":                         "does not exist",
		"select * from gitdb_diff('books')":                 "usage",
		"select * from gitdb_diff('nope', 'main', 'test')":  "neither",
		"select * from gitdb_diff('books', 'zzzz', 'test')": "not a branch",
		"select * from nope_fn(1)":                          "unknown table function",
	} {
		if _, err := Exec(db, sql); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: ждали ошибку %q, получили %v", sql, want, err)
		}
	}

	// ветка переживает переоткрытие, на main своя история
	db.Close()
	db = openTestDB(t, path)
	defer db.Close()
	if got := rowsString(mustExec(t, db, "show gitdb.branch")); got != "[test]" {
		t.Fatalf("после переоткрытия: %s", got)
	}
	mustExec(t, db, "set gitdb.branch = main")
	if got := rowsString(mustExec(t, db, "select * from books")); got != "[1 go 10, 2 sql 20, 3 c 30]" {
		t.Errorf("main: %s", got)
	}
	if _, err := Exec(db, "select * from only_test"); err == nil {
		t.Error("таблица из test видна на main")
	}
	mustExec(t, db, "drop branch test")
	mustExec(t, db, "drop branch if exists test")
	if got := rowsString(mustExec(t, db, "select name from gitdb_branches")); got != "[main]" {
		t.Errorf("ветки после drop: %s", got)
	}
}

// переключиться нельзя пока открыта транзакция, CREATE BRANCH внутри BEGIN тоже
func TestBranchInSession(t *testing.T) {
	db := openTestDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	mustExec(t, db, "create branch test")
	session := NewSession(db)
	defer session.Close()
	session.Exec("begin")
	if _, err := Exec(db, "set gitdb.branch = test"); err == nil || !strings.Contains(err.Error(), "transactions are open") {
		t.Fatalf("checkout при открытой транзакции: %v", err)
	}
	if _, err := session.Exec("create branch x"); err == nil {
		t.Fatal("create branch внутри begin")
	}
	session.Exec("rollback")
	mustExec(t, db, "set gitdb.branch = test")
}

func TestMergeSQL(t *testing.T) {
	db := openTestDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	mustExec(t, db, "create table books (id int primary key, title text)")
	mustExec(t, db, "insert into books values (1, 'go')")
	mustExec(t, db, "create branch test")
	mustExec(t, db, "set gitdb.branch = test")
	mustExec(t, db, "insert into books values (2, 'sql')")
	mustExec(t, db, "create table authors (id int primary key)")
	mustExec(t, db, "set gitdb.branch = main")
	if tag := mustExec(t, db, "merge branch test").Tag; tag != "MERGE fast-forward" {
		t.Fatalf("tag %s", tag)
	}
	if got := rowsString(mustExec(t, db, "select * from books")); got != "[1 go, 2 sql]" {
		t.Fatalf("после merge: %s", got)
	}
	mustExec(t, db, "select * from authors")
	// лог тоже пришел из test, как в git после fast-forward
	if got := rowsString(mustExec(t, db, "select message from gitdb_log order by id desc limit 1")); got != "[create table authors (id int primary key)]" {
		t.Fatalf("лог: %s", got)
	}
	if tag := mustExec(t, db, "merge branch test").Tag; tag != "MERGE already up to date" {
		t.Fatalf("tag %s", tag)
	}
	mustExec(t, db, "insert into books values (3, 'c')")
	mustExec(t, db, "set gitdb.branch = test")
	mustExec(t, db, "insert into books values (4, 'rust')")
	for sql, want := range map[string]string{
		"merge branch main": "three-way merge is not supported",
		"merge branch nope": "does not exist",
		"merge branch test": "into itself",
	} {
		if _, err := Exec(db, sql); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: ждали ошибку %q, получили %v", sql, want, err)
		}
	}
}

// чистка журнала: DELETE FROM gitdb_log, сама чистка остается коммитом
func TestTruncateLog(t *testing.T) {
	db := openTestDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	mustExec(t, db, "create table kv (k int primary key, v int)")
	for i := range 5 {
		mustExec(t, db, fmt.Sprintf("insert into kv values (%d, %d)", i, i))
	}
	// 1 create, 2-6 insert
	last := mustExec(t, db, "select id, hash from gitdb_log order by id desc limit 1").Rows[0]
	if tag := mustExec(t, db, "delete from gitdb_log where id < 5").Tag; tag != "DELETE 4" {
		t.Fatalf("tag %s", tag)
	}
	got := rowsString(mustExec(t, db, "select id, parent, rows_deleted, changes from gitdb_log"))
	want := fmt.Sprintf("[5 4 0 kv: +1, 6 5 0 kv: +1, 7 %d 4 gitdb_log: -4]", last[0].I64)
	if got != want {
		t.Fatalf("после чистки\n got  %s\n want %s", got, want)
	}

	// все целиком: остается одна строка, сама чистка, ее родитель уже стерт
	mustExec(t, db, "delete from gitdb_log")
	got = rowsString(mustExec(t, db, "select id, parent, message from gitdb_log"))
	if got != "[8 7 delete from gitdb_log]" {
		t.Fatalf("после полной чистки: %s", got)
	}
	// ничего не удалили - коммита нет
	mustExec(t, db, "delete from gitdb_log where id = 12345")
	if got := rowsString(mustExec(t, db, "select count(*) from gitdb_log")); got != "[1]" {
		t.Fatalf("пустая чистка оставила коммит: %s", got)
	}
	// добавлять и менять руками все так же нельзя
	for _, sql := range []string{
		"insert into gitdb_log values (100, 0, 'x', 'x', 'x', 0, 0, 0, 'x')",
		"update gitdb_log set message = 'fake'",
		"drop table gitdb_log",
	} {
		if _, err := Exec(db, sql); err == nil || !strings.Contains(err.Error(), "system table") {
			t.Errorf("%s: %v", sql, err)
		}
	}
	// данные и AS OF не тронуты: снимок коммита 3 жив, хоть строки лога уже нет
	if got := rowsString(mustExec(t, db, "select count(*) from kv as of 3")); got != "[2]" {
		t.Errorf("as of 3: %s", got)
	}
}

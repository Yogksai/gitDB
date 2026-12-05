package ql

import (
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

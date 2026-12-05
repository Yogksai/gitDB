package ql

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yogksai/gitDB/table"
)

// ручные коммиты и откат через SQL
func TestManualCommitSQL(t *testing.T) {
	db := &table.DB{Path: filepath.Join(t.TempDir(), "test.db")}
	if err := db.Open(); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := rowsString(mustExec(t, db, "show gitdb.commit_mode")); got != "[manual]" {
		t.Fatalf("режим новой базы %s", got)
	}
	mustExec(t, db, "create table kv (k int primary key, v text)")
	mustExec(t, db, "insert into kv values (1, 'a'), (2, 'b')")
	if got := rowsString(mustExec(t, db, "select * from gitdb_status")); got != "[kv added 2 0 0 ]" {
		t.Fatalf("статус %s", got)
	}
	if _, err := Exec(db, "select * from gitdb_diff('kv', 'HEAD')"); err == nil || !strings.Contains(err.Error(), "no commits yet") {
		t.Fatalf("HEAD без коммитов: %v", err)
	}
	res := mustExec(t, db, "call gitdb_commit('первые данные')")
	if res.Names[2] != "changes" || string(res.Rows[0][2].Str) != "kv: create table, +2" {
		t.Fatalf("коммит %v", rowsString(res))
	}
	if got := rowsString(mustExec(t, db, "select message, changes from gitdb_log")); got != "[первые данные kv: create table, +2]" {
		t.Fatalf("лог %s", got)
	}

	mustExec(t, db, "update kv set v = 'z' where k = 1")
	mustExec(t, db, "insert into kv values (3, 'c')")
	mustExec(t, db, "create index on kv (v)")
	cases := map[string]string{
		"select * from gitdb_status":                                 "[kv changed 1 1 0 create index (v)]",
		"select * from gitdb_diff('kv', 'HEAD')":                     "[before 1 a, after 1 z, added 3 c]",
		"select count(*) from gitdb_diff('kv', 'head', 'main')":      "[3]",
		"select table_name from gitdb_status where rows_changed > 0": "[kv]",
		"select k, v from gitdb_diff('kv', 'HEAD') d where d.k = 3":  "[3 c]",
		"select count(*) from gitdb_log":                             "[1]",
	}
	for sql, want := range cases {
		if got := rowsString(mustExec(t, db, sql)); got != want {
			t.Errorf("%s\n got  %s\n want %s", sql, got, want)
		}
	}
	res = mustExec(t, db, "call gitdb_restore()")
	if got := string(res.Rows[0][0].Str); !strings.Contains(got, "kv: drop table, create table, +2") || !strings.Contains(got, "not committed yet") {
		t.Fatalf("restore %s", got)
	}
	if got := rowsString(mustExec(t, db, "select * from kv")); got != "[1 a, 2 b]" {
		t.Fatalf("после restore %s", got)
	}
	if got := rowsString(mustExec(t, db, "select * from gitdb_status")); got != "[]" {
		t.Fatalf("после restore статус %s", got)
	}
	if got := rowsString(mustExec(t, db, "call gitdb_restore()")); !strings.Contains(got, "nothing to restore") {
		t.Fatalf("второй restore %s", got)
	}

	session := NewSession(db)
	defer session.Close()
	session.Exec("begin")
	if _, err := session.Exec("call gitdb_commit('x')"); err == nil || !strings.Contains(err.Error(), "inside a transaction") {
		t.Fatalf("call внутри begin: %v", err)
	}
	session.Exec("rollback")

	for sql, want := range map[string]string{
		"call gitdb_commit('x')":        "nothing to commit",
		"call gitdb_commit()":           "usage",
		"call gitdb_restore(1, 2)":      "usage",
		"call gitdb_restore('nope')":    "not a branch",
		"call nope()":                   "unknown procedure",
		"set gitdb.commit_mode = weird": "invalid value",
		"create branch head":            "bad branch name",
	} {
		if _, err := Exec(db, sql); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: ждали ошибку %q, получили %v", sql, want, err)
		}
	}

	// в auto откат сам коммит
	mustExec(t, db, "set gitdb.commit_mode = auto")
	mustExec(t, db, "delete from kv where k = 2")
	first := rowsString(mustExec(t, db, "select hash from gitdb_log order by id limit 1"))
	mustExec(t, db, "call gitdb_restore('"+first[1:9]+"')")
	if got := rowsString(mustExec(t, db, "select changes from gitdb_log order by id desc limit 1")); got != "[kv: +1]" {
		t.Fatalf("коммит отката в auto %s", got)
	}
}

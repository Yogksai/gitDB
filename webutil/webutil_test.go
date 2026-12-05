package webutil

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/Yogksai/gitDB/ql"
	"github.com/Yogksai/gitDB/table"
)

func openDB(t *testing.T) *table.DB {
	t.Helper()
	db := &table.DB{Path: filepath.Join(t.TempDir(), "test.db"), NewCommitMode: table.COMMIT_AUTO}
	if err := db.Open(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func mustExec(t *testing.T, db *table.DB, sql string) {
	t.Helper()
	if _, err := ql.Exec(db, sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func TestListTables(t *testing.T) {
	db := openDB(t)
	tables, err := ListTables(db)
	if err != nil || len(tables) != 0 {
		t.Fatal("пустая база:", tables, err)
	}
	mustExec(t, db, "create table users (id bigint primary key, name text, age int)")
	mustExec(t, db, "create table books (title text, year int, author bigint references users, primary key (title))")
	mustExec(t, db, "create index on users (age)")
	mustExec(t, db, "create index on users (name, id)") // id и так приклеивается, показываем без него
	mustExec(t, db, "create unique index on users (name)")

	tables, err = ListTables(db)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(tables); got != "[{books [{title text true} {year bigint false} {author bigint false}] [{[author] false}] [{[author] users [id]}]} "+
		"{users [{id bigint true} {name text false} {age bigint false}] [{[age] false} {[name] false} {[name] true}] []}]" {
		t.Fatal(got)
	}
}

func TestTableRows(t *testing.T) {
	db := openDB(t)
	mustExec(t, db, "create table nums (n int primary key, word text)")
	mustExec(t, db, "insert into nums values (3, 'three'), (1, 'one'), (5, 'five'), (2, 'two'), (4, 'four')")

	show := func(offset, limit int) string {
		page, err := TableRows(db, "nums", offset, limit)
		if err != nil {
			t.Fatal(err)
		}
		var ns []int64
		for _, row := range page.Rows {
			ns = append(ns, row[0].I64)
		}
		return fmt.Sprint(ns, page.HasMore)
	}
	cases := map[[2]int]string{
		{0, 2}:  "[1 2] true",
		{2, 2}:  "[3 4] true",
		{4, 2}:  "[5] false",
		{3, 2}:  "[4 5] false", // ровно до конца, следующей страницы нет
		{10, 2}: "[] false",
	}
	for args, want := range cases {
		if got := show(args[0], args[1]); got != want {
			t.Errorf("offset %d limit %d вышло %s а надо %s", args[0], args[1], got, want)
		}
	}
	for _, name := range []string{"nope", "@table", "@meta"} {
		if _, err := TableRows(db, name, 0, 10); err != ErrNoTable {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestEncodeCell(t *testing.T) {
	cases := map[string]Cell{
		"big":    EncodeCell(table.Value{Type: table.TYPE_INT64, I64: 9007199254740993}),
		"text":   EncodeCell(table.Value{Type: table.TYPE_BYTES, Str: []byte("привет")}),
		"binary": EncodeCell(table.Value{Type: table.TYPE_BYTES, Str: []byte{0xff, 0x00, 0x41}}),
	}
	want := map[string]Cell{
		"big":    {"int", "9007199254740993"},
		"text":   {"text", "привет"},
		"binary": {"hex", "ff0041"},
	}
	for name, cell := range cases {
		if cell != want[name] {
			t.Errorf("%s: %+v", name, cell)
		}
	}

	rows := [][]table.Value{{{Type: table.TYPE_INT64, I64: 1}}, {{Type: table.TYPE_INT64, I64: 2}}}
	if out, cut := EncodeRows(rows, 1); len(out) != 1 || !cut {
		t.Fatal("обрезка не сработала")
	}
	if out, cut := EncodeRows(nil, 10); out == nil || cut {
		t.Fatal("пустой результат должен быть [], а не null")
	}
}

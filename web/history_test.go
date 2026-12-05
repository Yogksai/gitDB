package web

import (
	"fmt"
	"net/http"
	"testing"
)

func TestHistoryAPI(t *testing.T) {
	server, _ := newTestServer(t)
	out := query(t, server, "", `
		create table books (id bigint primary key, title text);
		insert into books values (1, 'go'), (2, 'sql');
		create table old (id bigint primary key);
		insert into old values (7);
		create branch test;
		set gitdb.branch = test;
		update books set title = 'go 2' where id = 1;
		delete from books where id = 2;
		insert into books values (3, 'c');
		drop table old;`)
	if out["error"] != nil {
		t.Fatal(out["error"])
	}

	code, branches := call(t, server, "GET", "/api/branches", "")
	if code != http.StatusOK || fmt.Sprint(branches["branches"]) != "[map[current:false fork:0 head:4 name:main] map[current:true fork:4 head:10 name:test]]" {
		t.Fatalf("branches %d %v", code, branches)
	}

	_, log := call(t, server, "GET", "/api/commits", "")
	commits := log["commits"].([]any)
	if log["branch"] != "test" || len(commits) != 8 {
		t.Fatalf("журнал test: %v", log)
	}
	_, mainLog := call(t, server, "GET", "/api/commits?branch=main", "")
	if len(mainLog["commits"].([]any)) != 4 {
		t.Fatalf("журнал main: %v", mainLog)
	}
	if code, _ := call(t, server, "GET", "/api/commits?branch=nope", ""); code != http.StatusNotFound {
		t.Fatalf("нет ветки: %d", code)
	}

	// diff коммита с родителем: каждую таблицу видно со статусом и строками
	diffOf := func(id any) string {
		t.Helper()
		code, out := call(t, server, "GET", fmt.Sprintf("/api/commits/%v", id), "")
		if code != http.StatusOK {
			t.Fatalf("commit %v: %d %v", id, code, out)
		}
		var text string
		for _, item := range out["tables"].([]any) {
			table := item.(map[string]any)
			text += fmt.Sprintf("%s %s +%v ~%v -%v:", table["status"], table["name"], table["added"], table["changed"], table["removed"])
			for _, row := range table["rows"].([]any) {
				r := row.(map[string]any)
				text += fmt.Sprintf(" %s", r["kind"])
				for _, cell := range r["cells"].([]any) {
					text += "," + cell.(map[string]any)["value"].(string)
				}
			}
			text += ";"
		}
		return text
	}
	byMessage := map[string]any{}
	for _, item := range commits {
		commit := item.(map[string]any)
		byMessage[commit["message"].(string)] = commit["id"]
	}
	cases := map[string]string{
		"create table books (id bigint primary key, title text)": "added books +0 ~0 -0:;",
		"insert into books values (1, 'go'), (2, 'sql')":         "changed books +2 ~0 -0: added,1,go added,2,sql;",
		"update books set title = 'go 2' where id = 1":           "changed books +0 ~1 -0: before,1,go after,1,go 2;",
		"drop table old": "removed old +0 ~0 -1: removed,7;",
	}
	for message, want := range cases {
		if got := diffOf(byMessage[message]); got != want {
			t.Errorf("%s\n got  %s\n want %s", message, got, want)
		}
	}
	if code, _ := call(t, server, "GET", "/api/commits/999", ""); code != http.StatusNotFound {
		t.Fatalf("нет коммита: %d", code)
	}
}

func TestStatusAPI(t *testing.T) {
	server, db := newTestServer(t)
	if err := db.SetCommitMode("manual"); err != nil {
		t.Fatal(err)
	}
	query(t, server, "", `create table kv (k bigint primary key, v text); insert into kv values (1, 'a');`)
	_, status := call(t, server, "GET", "/api/status", "")
	if status["mode"] != "manual" || status["head"] != float64(0) || fmt.Sprint(status["tables"]) == "[]" {
		t.Fatalf("статус %v", status)
	}
	tables := status["tables"].([]any)
	first := tables[0].(map[string]any)
	if len(tables) != 1 || first["name"] != "kv" || first["status"] != "added" || first["added"] != float64(1) {
		t.Fatalf("таблицы %v", tables)
	}
	query(t, server, "", `call gitdb_commit('kv')`)
	_, status = call(t, server, "GET", "/api/status", "")
	if fmt.Sprint(status["tables"]) != "[]" || status["head"] == float64(0) {
		t.Fatalf("после коммита %v", status)
	}
}

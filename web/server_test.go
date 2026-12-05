package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yogksai/gitDB/table"
)

func newTestServer(t *testing.T) (*Server, *table.DB) {
	t.Helper()
	db := &table.DB{Path: filepath.Join(t.TempDir(), "test.db"), NewCommitMode: table.COMMIT_AUTO}
	if err := db.Open(); err != nil {
		t.Fatal(err)
	}
	server := New(db)
	t.Cleanup(func() {
		server.Close()
		db.Close()
	})
	return server, db
}

func call(t *testing.T, server *Server, method, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func query(t *testing.T, server *Server, session, sql string) map[string]any {
	t.Helper()
	body, _ := json.Marshal(queryRequest{SQL: sql, Session: session})
	code, out := call(t, server, "POST", "/api/query", string(body))
	if code != http.StatusOK {
		t.Fatalf("%s: %d %v", sql, code, out)
	}
	return out
}

func tags(out map[string]any) string {
	var list []string
	for _, result := range out["results"].([]any) {
		list = append(list, result.(map[string]any)["tag"].(string))
	}
	return strings.Join(list, ", ")
}

func TestQuery(t *testing.T) {
	server, _ := newTestServer(t)
	out := query(t, server, "", `
		create table users (id bigint primary key, name text);
		insert into users values (1, 'alice'), (9007199254740993, 'big');
		select * from users where id > 1`) // последний без ;
	if got := tags(out); got != "CREATE TABLE, INSERT 0 2, SELECT 1" || out["error"] != nil {
		t.Fatal(got, out["error"])
	}
	selected := out["results"].([]any)[2].(map[string]any)
	if got := fmt.Sprint(selected["columns"], selected["rows"]); got != "[id name] [[map[type:int value:9007199254740993] map[type:text value:big]]]" {
		t.Fatal(got)
	}
	if out["session"] == "" {
		t.Fatal("сессия не выдалась")
	}

	// на ошибке стоп, но то что выполнилось отдаем
	out = query(t, server, "", "insert into users values (2, 'bob'); insert into users values (1, 'dup'); insert into users values (3, 'never')")
	if tags(out) != "INSERT 0 1" || !strings.Contains(out["error"].(string), "duplicate key") {
		t.Fatal(tags(out), out["error"])
	}
	if got := tags(query(t, server, "", "select * from users where id = 3")); got != "SELECT 0" {
		t.Fatal("после ошибки выполнилось дальше:", got)
	}

	if code, _ := call(t, server, "POST", "/api/query", "not json"); code != http.StatusBadRequest {
		t.Fatal("кривой json:", code)
	}
}

// транзакция живет между запросами одной вкладки, другая вкладка ее не видит
func TestSessionTransaction(t *testing.T) {
	server, _ := newTestServer(t)
	query(t, server, "", "create table kv (k text primary key, v int)")

	tab := query(t, server, "", "begin")["session"].(string)
	out := query(t, server, tab, "insert into kv values ('a', 1)")
	if out["in_transaction"] != true || out["session"] != tab {
		t.Fatal("транзакция потерялась:", out)
	}
	if got := tags(query(t, server, "", "select * from kv")); got != "SELECT 0" {
		t.Fatal("чужая вкладка видит незакоммиченное:", got)
	}
	if _, page := call(t, server, "GET", "/api/tables/kv", ""); len(page["rows"].([]any)) != 0 {
		t.Fatal("просмотр видит незакоммиченное")
	}
	query(t, server, tab, "commit")
	if got := tags(query(t, server, "", "select * from kv")); got != "SELECT 1" {
		t.Fatal("после commit:", got)
	}
}

func TestSweepIdleSessions(t *testing.T) {
	server, db := newTestServer(t)
	query(t, server, "", "create table kv (k text primary key, v int)")
	tab := query(t, server, "", "begin; insert into kv values ('a', 1)")["session"].(string)

	if closed := server.sessions.sweep(time.Now()); closed != 0 {
		t.Fatal("закрыло свежую сессию")
	}
	// две, первый create table без session тоже завел себе сессию
	if closed := server.sessions.sweep(time.Now().Add(SESSION_IDLE + time.Second)); closed != 2 {
		t.Fatal("не закрыло протухшую:", closed)
	}
	out := query(t, server, tab, "commit")
	if out["session"] == tab || out["error"] == nil {
		t.Fatal("протухшая сессия ожила:", out)
	}
	var tx table.DBTX
	db.Begin(&tx)
	defer db.Abort(&tx)
	rec := (&table.Record{}).AddStr("k", []byte("a"))
	if ok, _ := tx.Get("kv", rec); ok {
		t.Fatal("транзакцию протухшей сессии закоммитило")
	}
}

func TestTables(t *testing.T) {
	server, _ := newTestServer(t)
	query(t, server, "", "create table nums (n int primary key); create index on nums (n)")
	var values []string
	for i := 1; i <= 120; i++ {
		values = append(values, fmt.Sprintf("(%d)", i))
	}
	query(t, server, "", "insert into nums values "+strings.Join(values, ", "))

	code, out := call(t, server, "GET", "/api/tables", "")
	if code != http.StatusOK || out["database"] != "test.db" || len(out["tables"].([]any)) != 1 {
		t.Fatal(code, out)
	}

	code, page := call(t, server, "GET", "/api/tables/nums?offset=100&limit=50", "")
	rows := page["rows"].([]any)
	first := rows[0].([]any)[0].(map[string]any)["value"]
	if code != http.StatusOK || len(rows) != 20 || first != "101" || page["has_more"] != false || page["offset"] != 100.0 {
		t.Fatal(code, len(rows), first, page["has_more"], page["offset"])
	}

	for path, want := range map[string]int{
		"/api/tables/nope":           http.StatusNotFound,
		"/api/tables/@table":         http.StatusNotFound,
		"/api/tables/nums?offset=-1": http.StatusBadRequest,
		"/api/tables/nums?limit=abc": http.StatusBadRequest,
	} {
		if code, _ := call(t, server, "GET", path, ""); code != want {
			t.Errorf("%s: %d а надо %d", path, code, want)
		}
	}
	// только чтение, писать в таблицу через этот адрес нельзя
	if code, _ := call(t, server, "POST", "/api/tables/nums", "{}"); code != http.StatusMethodNotAllowed {
		t.Fatal("post в таблицу:", code)
	}
}

func TestStatic(t *testing.T) {
	server, _ := newTestServer(t)
	for _, path := range []string{"/", "/app.js", "/style.css"} {
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if !bytes.Contains(rec.Body.Bytes(), []byte("app.js")) {
		t.Fatal("не та страница")
	}
}

func TestCopy(t *testing.T) {
	server, _ := newTestServer(t)
	query(t, server, "", "create table users (id bigint primary key, name text)")
	command := func(text string) string { return "/api/copy?command=" + url.QueryEscape(text) }

	csv := "name,id\nalice,1\n\"bob, jr\",2\n"
	code, out := call(t, server, "POST", command(`\copy users from 'whatever.csv' csv header`), csv)
	if code != http.StatusOK || out["tag"] != "COPY 2" {
		t.Fatal(code, out)
	}
	_, out = call(t, server, "POST", command(`\copy users from 'x.csv' csv header`), "name,id\ncarol,1\n")
	if !strings.Contains(fmt.Sprint(out["error"]), "duplicate key") {
		t.Fatal("дубль:", out)
	}

	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, httptest.NewRequest("GET", command(`\copy users to 'dir/users.csv' csv header`), nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "id,name\n1,alice\n2,\"bob, jr\"\n" ||
		rec.Header().Get("X-Copy-Count") != "2" || !strings.Contains(rec.Header().Get("Content-Disposition"), `filename=users.csv`) {
		t.Fatal(rec.Code, rec.Body.String(), rec.Header())
	}

	// не в ту сторону и внутри транзакции нельзя
	if code, _ := call(t, server, "GET", command(`\copy users from 'x.csv' csv`), ""); code != http.StatusBadRequest {
		t.Fatal("from через GET:", code)
	}
	tab := query(t, server, "", "begin")["session"].(string)
	code, out = call(t, server, "POST", command(`\copy users from 'x.csv' csv`)+"&session="+tab, "3,dave\n")
	if code != http.StatusBadRequest || !strings.Contains(fmt.Sprint(out["error"]), "transaction") {
		t.Fatal("copy внутри транзакции:", code, out)
	}
}

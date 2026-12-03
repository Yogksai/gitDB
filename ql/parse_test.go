package ql

import (
	"fmt"
	"testing"

	"github.com/Yogksai/gitDB/table"
)

func TestQLNodeString(t *testing.T) {
	name := func(s string) QLNode { return QLNode{Value: table.Value{Type: QL_SYM, Str: []byte(s)}} }
	node := QLNode{Value: table.Value{Type: QL_ADD}, Kids: []QLNode{
		name("a"),
		{Value: table.Value{Type: QL_MUL}, Kids: []QLNode{name("b"), name("c")}},
	}}
	if got := node.String(); got != "(+ a (* b c))" {
		t.Fatal(got)
	}
}

func mustParse(t *testing.T, sql string) any {
	t.Helper()
	stmt, err := ParseStmt(sql)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return stmt
}

// приоритеты как в postgres
func TestParseExpr(t *testing.T) {
	cases := map[string]string{
		"1 + 2 * 3 - 4":          "(- (+ 1 (* 2 3)) 4)",
		"(a + b) * c":            "(* (+ a b) c)",
		"-a * -2":                "(* (- a) (- 2))",
		"a = 1 or b < 2 and c":   "(or (= a 1) (and (< b 2) c))",
		"not a >= 'x' or b <> 1": "(or (not (>= a \"x\")) (!= b 1))",
		"(a, b) > (1, 'z')":      "(> (tuple a b) (tuple 1 \"z\"))",
		"a || b = 'xy'":          "(= (|| a b) \"xy\")",
		"a || 1 + 2":             "(|| a (+ 1 2))",
		"users.Name":             "users.name", // без кавычек в нижний регистр
		`"Weird Col"`:            "Weird Col",
		"true and false":         "(and 1 0)",
		"'it''s'":                `"it's"`,
	}
	for expr, want := range cases {
		stmt := mustParse(t, "SELECT "+expr+" FROM t").(*QLSelect)
		if got := stmt.Output[0].String(); got != want {
			t.Errorf("%s вышло %s а надо %s", expr, got, want)
		}
	}
}

func TestParseStatements(t *testing.T) {
	sel := mustParse(t, `
		SELECT a, b * 2 AS b2, c total, *   -- коммент
		FROM Foo
		WHERE a > 1 AND b != 'x'
		ORDER BY b DESC, 1
		OFFSET 10 LIMIT 20;`).(*QLSelect)
	if fmt.Sprint(sel.Names) != "[a b2 total *]" || len(sel.From) != 1 || sel.From[0].Table != "foo" ||
		sel.Where.String() != `(and (> a 1) (!= b "x"))` ||
		len(sel.OrderBy) != 2 || !sel.OrderBy[0].Desc || sel.OrderBy[1].Desc ||
		sel.Offset != 10 || sel.Limit != 20 {
		t.Fatalf("select: %+v", sel)
	}
	if names := mustParse(t, "select a + 1, x from t").(*QLSelect).Names; fmt.Sprint(names) != "[?column? x]" {
		t.Fatal("имена без AS:", names)
	}
	if noFrom := mustParse(t, "select 1 + 1").(*QLSelect); len(noFrom.From) != 0 {
		t.Fatal("select без from")
	}

	create := mustParse(t, `CREATE TABLE t (
		a int, b varchar(20) NOT NULL, c bigint,
		PRIMARY KEY (b, a)
	);`).(*QLCreateTable)
	if fmt.Sprint(create.Def.Cols) != "[b a c]" || fmt.Sprint(create.Def.Indexes) != "[[b a]]" ||
		fmt.Sprint(create.Def.Types) != fmt.Sprint([]uint32{table.TYPE_BYTES, table.TYPE_INT64, table.TYPE_INT64}) {
		t.Fatalf("create: %+v", create.Def)
	}
	inline := mustParse(t, "create table u (name text, id bigint primary key)").(*QLCreateTable)
	if fmt.Sprint(inline.Def.Cols) != "[id name]" {
		t.Fatalf("pk в колонке: %+v", inline.Def)
	}

	index := mustParse(t, "create index users_age_idx on users (age, name)").(*QLCreateIndex)
	noName := mustParse(t, "create index on users (age)").(*QLCreateIndex)
	if index.Table != "users" || fmt.Sprint(index.Cols) != "[age name]" || noName.Table != "users" {
		t.Fatal("create index")
	}

	insert := mustParse(t, "insert into t (a, b) values (1, 'x'), (-2, 'y')").(*QLInsert)
	if insert.OnConflict != CONFLICT_ERROR || len(insert.Values) != 2 || insert.Values[1][0].String() != "(- 2)" {
		t.Fatalf("insert: %+v", insert)
	}
	noCols := mustParse(t, "insert into t values (1, 'x') on conflict do nothing").(*QLInsert)
	if noCols.Names != nil || noCols.OnConflict != CONFLICT_NOTHING {
		t.Fatalf("insert без колонок: %+v", noCols)
	}
	upsert := mustParse(t, "insert into t (a, b) values (1, 'x') on conflict (a) do update set b = excluded.b || '!'").(*QLInsert)
	if upsert.OnConflict != CONFLICT_UPDATE || fmt.Sprint(upsert.ConflictCols) != "[a]" ||
		upsert.SetValues[0].String() != `(|| excluded.b "!")` {
		t.Fatalf("upsert: %+v", upsert)
	}

	update := mustParse(t, "update t set a = a + 1, b = 'z' where a = 3").(*QLUpdate)
	if fmt.Sprint(update.Names) != "[a b]" || update.Values[0].String() != "(+ a 1)" || update.Where.String() != "(= a 3)" {
		t.Fatalf("update: %+v", update)
	}
	del := mustParse(t, "delete from t where a > 1").(*QLDelete)
	if del.Where.String() != "(> a 1)" {
		t.Fatalf("delete: %+v", del)
	}

	for sql, want := range map[string]any{
		"begin": &QLBegin{}, "BEGIN TRANSACTION;": &QLBegin{}, "start transaction": &QLBegin{},
		"commit": &QLCommit{}, "end": &QLCommit{}, "rollback": &QLRollback{}, "abort": &QLRollback{},
	} {
		if got := mustParse(t, sql); fmt.Sprintf("%T", got) != fmt.Sprintf("%T", want) {
			t.Errorf("%s распарсился как %T", sql, got)
		}
	}
}

func TestParseErrors(t *testing.T) {
	bad := []string{
		"select from t",
		"select a t where",
		"insert into t (a, b) values (1)",
		"create table t (a int)",               // нет pk
		"create table t (a float primary key)", // нет такого типа
		"create table t (a int primary key, b int primary key)",
		"select a from t limit",
		"select 'abc from t",
		"select a from t extra stuff",
		"select null",
		`select "abc from t`,
		"insert into t values (1) on conflict do update set a = 1", // без (колонок)
		"select a from t index by a = 1",                           // старый синтаксис больше не работает
	}
	for _, sql := range bad {
		if _, err := ParseStmt(sql); err == nil {
			t.Errorf("кривой sql распарсился: %s", sql)
		}
	}
}

func TestSplitStatements(t *testing.T) {
	stmts, rest := SplitStatements("select 1; select 'a;b' as \"x;y\" -- ;коммент\n; ;  insert into t")
	if len(stmts) != 2 || stmts[0] != "select 1;" || rest != "  insert into t" {
		t.Fatalf("%q %q", stmts, rest)
	}
	if _, rest := SplitStatements("select 1;  \n"); rest != "" {
		t.Fatalf("хвост из пробелов должен быть пустым: %q", rest)
	}
}

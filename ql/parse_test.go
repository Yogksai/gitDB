package ql

import (
	"fmt"
	"testing"

	"GitDB/btree"
	"GitDB/table"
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

// приоритеты и ассоциативность
func TestParseExpr(t *testing.T) {
	cases := map[string]string{
		"1 + 2 * 3 - 4":          "(- (+ 1 (* 2 3)) 4)",
		"a + b * c":              "(+ a (* b c))",
		"(a + b) * c":            "(* (+ a b) c)",
		"-a * -2":                "(* (- a) (- 2))",
		"a = 1 or b < 2 and c":   "(or (= a 1) (and (< b 2) c))",
		"not a >= 'x' or b <> 1": "(or (not (>= a \"x\")) (!= b 1))",
		"(a, b) > (1, 'z')":      "(> (tuple a b) (tuple 1 \"z\"))",
		"a % 3 / 2":              "(/ (% a 3) 2)",
	}
	for expr, want := range cases {
		stmt := mustParse(t, "select "+expr+" from t").(*QLSelect)
		if got := stmt.Output[0].String(); got != want {
			t.Errorf("%s вышло %s а надо %s", expr, got, want)
		}
	}
}

func TestParseStatements(t *testing.T) {
	sel := mustParse(t, "SELECT a, b * 2 AS b2, * FROM foo INDEX BY a > 1 AND a < 5 FILTER b != 'x' LIMIT 10, 20;").(*QLSelect)
	if fmt.Sprint(sel.Names) != "[a b2 *]" || sel.Table != "foo" ||
		sel.Key1.String() != "(> a 1)" || sel.Key2.String() != "(< a 5)" ||
		sel.Filter.String() != "(!= b \"x\")" || sel.Offset != 10 || sel.Limit != 20 {
		t.Fatalf("select: %+v", sel)
	}

	create := mustParse(t, `create table t (
		a int64, b bytes, c int64,
		index (c, b),
		primary key (b, a),
	);`).(*QLCreateTable)
	if fmt.Sprint(create.Def.Cols) != "[b a c]" || fmt.Sprint(create.Def.Indexes) != "[[b a] [c b]]" {
		t.Fatalf("create: %+v", create.Def)
	}

	insert := mustParse(t, "insert into t (a, b) values (1, 'x'), (-2, \"y\\n\")").(*QLInsert)
	if insert.Mode != btree.MODE_INSERT_ONLY || len(insert.Values) != 2 ||
		insert.Values[1][0].String() != "(- 2)" || string(insert.Values[1][1].Str) != "y\n" {
		t.Fatalf("insert: %+v", insert)
	}

	update := mustParse(t, "update t set a = a + 1, b = 'z' index by a = 3").(*QLUpdate)
	if fmt.Sprint(update.Names) != "[a b]" || update.Values[0].String() != "(+ a 1)" || update.Key1.String() != "(= a 3)" {
		t.Fatalf("update: %+v", update)
	}

	del := mustParse(t, "delete from t filter a > 1 limit 5").(*QLDelete)
	if del.Filter.String() != "(> a 1)" || del.Limit != 5 {
		t.Fatalf("delete: %+v", del)
	}
}

func TestParseErrors(t *testing.T) {
	bad := []string{
		"select from t",
		"select a t",
		"select a from t index by a",
		"insert into t (a, b) values (1)",
		"create table t (a int64)",
		"create table t (a float, primary key (a))",
		"select a from t limit",
		"select 'abc from t",
		"select a from t extra",
	}
	for _, sql := range bad {
		if _, err := ParseStmt(sql); err == nil {
			t.Errorf("кривой sql распарсился: %s", sql)
		}
	}
}

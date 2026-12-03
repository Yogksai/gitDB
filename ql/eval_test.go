package ql

import (
	"fmt"
	"testing"

	"github.com/Yogksai/gitDB/table"
)

func evalSQL(t *testing.T, expr string, env table.Record) (table.Value, error) {
	t.Helper()
	stmt := mustParse(t, "select "+expr+" from t").(*QLSelect)
	ctx := evalContext{env: env}
	eval(&ctx, stmt.Output[0])
	return ctx.out, ctx.err
}

func cellString(val table.Value) string {
	if val.Type == table.TYPE_BYTES {
		return string(val.Str)
	}
	return fmt.Sprint(val.I64)
}

func TestEval(t *testing.T) {
	env := *(&table.Record{}).AddInt64("a", 10).AddStr("s", []byte("hi"))
	cases := map[string]string{
		"a + 2 * 3":             "16",
		"-a % 3":                "-1",
		"a / 3":                 "3",
		"s || '!'":              "hi!",
		"s || a":                "hi10", // число клеится как текст
		"t.a + 1":               "11",   // с таблицей тоже находит
		"a > 5 and s = 'hi'":    "1",
		"not (a > 5) or a = 11": "0",
		"(a, s) > (10, 'ha')":   "1",
		"(a, s) < (10, 'ha')":   "0",
		"a <> 10":               "0",
		"false and (1 / 0)":     "0", // правая часть даже не считается
	}
	for expr, want := range cases {
		val, err := evalSQL(t, expr, env)
		if err != nil {
			t.Errorf("%s: %v", expr, err)
			continue
		}
		if got := cellString(val); got != want {
			t.Errorf("%s = %s а надо %s", expr, got, want)
		}
	}
	for _, expr := range []string{"a / 0", "a + s", "s + '!'", "nope", "-s", "(a, s)", "a = 'x'"} {
		if _, err := evalSQL(t, expr, env); err == nil {
			t.Errorf("должно было упасть: %s", expr)
		}
	}
}

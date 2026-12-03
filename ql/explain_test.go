package ql

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yogksai/gitDB/table"
)

func planText(t *testing.T, res *QLResult) string {
	t.Helper()
	var lines []string
	for _, row := range res.Rows {
		lines = append(lines, string(row[0].Str))
	}
	return strings.Join(lines, "\n")
}

func mustContain(t *testing.T, plan string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(plan, part) {
			t.Errorf("в плане нет %q\n%s", part, plan)
		}
	}
}

// свечки как в btc csv, ts через минуту, close по кругу из 7 значений
func candlesDB(t *testing.T, n int) *table.DB {
	t.Helper()
	db := openTestDB(t, filepath.Join(t.TempDir(), "test.db"))
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, "create table candles (ts bigint primary key, close text, volume int)")
	var values []string
	for i := 0; i < n; i++ {
		values = append(values, fmt.Sprintf("(%d, '%d', %d)", i*60, i%7, i%3))
	}
	mustExec(t, db, "insert into candles values "+strings.Join(values, ", "))
	return db
}

func TestExplainPicksIndex(t *testing.T) {
	db := shopDB(t)
	mustExec(t, db, "create index on orders (item)")
	cases := map[string][]string{
		"explain select * from users where id = 2": {"1. read users", "lookup by primary key: id = 2", "2. output *"},
		// индекс по внешнему значению, u.id для orders известен
		"explain select u.name, o.item from users u join orders o on o.user_id = u.id where o.price > 400 order by o.id": {
			"1. read users as u", "whole table",
			"2. for each u: read orders as o", "lookup by index (user_id): user_id = u.id", "keep if o.price > 400",
			"4. sort by o.id",
		},
		// LIKE 'bo%' индекс покрыл целиком, в фильтре остается только price
		"explain select * from orders where item like 'bo%' and price > 100": {"range on index (item): item LIKE 'bo%'", "keep if price > 100"},
		"explain select * from orders where id >= 11 and id < 14":            {"range on primary key: id in [11, 14)"},
		"explain select * from orders limit 2":                               {"3. limit 2", "stops reading as soon as it has enough rows"},
		"explain update orders set price = price + 1 where id >= 12 and item <> 'pen'": {
			"range on primary key: id >= 12", "keep if item <> 'pen'", "2. update matching rows: set price = price + 1",
		},
		"EXPLAIN (ANALYZE) select count(*) from users": {"1. read users", "total "},
	}
	for sql, parts := range cases {
		mustContain(t, planText(t, mustExec(t, db, sql)), parts...)
	}
	// LIKE 'bo%' покрыт, значит и not used писать не про что
	if plan := planText(t, mustExec(t, db, "explain select * from orders where item like 'b%k'")); !strings.Contains(plan, "keep if item LIKE 'b%k'") {
		t.Errorf("LIKE с %% посередине надо перепроверять\n%s", plan)
	}
}

func TestExplainHints(t *testing.T) {
	db := candlesDB(t, 50)
	window := "select count(*) from candles a join candles b on b.ts > a.ts and b.ts <= a.ts + 180 where a.close = b.close"
	plan := planText(t, mustExec(t, db, "explain "+window))
	mustContain(t, plan,
		"2. for each a: read candles as b",
		"range on primary key: ts in (a.ts, a.ts + 180]",
		"keep if a.close = b.close",
		"hint: a.close = b.close is checked row by row, no index of candles starts with close",
		"CREATE INDEX ON candles (close, ts);",
	)

	// сделали как советовали, план поменялся и подсказка пропала
	mustExec(t, db, "create index on candles (close, ts)")
	plan = planText(t, mustExec(t, db, "explain "+window))
	mustContain(t, plan, "range on index (close, ts): close = a.close, ts in (a.ts, a.ts + 180]")
	if strings.Contains(plan, "hint:") || strings.Contains(plan, "keep if") {
		t.Errorf("после индекса фильтр и подсказка лишние\n%s", plan)
	}

	plan = planText(t, mustExec(t, db, "explain select * from candles where close like '%5' or volume = 1"))
	if strings.Contains(plan, "hint:") {
		t.Errorf("OR целиком, советовать нечего\n%s", plan)
	}
	plan = planText(t, mustExec(t, db, "explain select * from candles where close like '%5' and close ilike 'x%'"))
	mustContain(t, plan, "close LIKE '%5' can't use an index, the pattern starts with a wildcard", "ILIKE ignores case")

	plan = planText(t, mustExec(t, db, "explain delete from candles where volume = 2"))
	mustContain(t, plan, "2. delete matching rows", "CREATE INDEX ON candles (volume);")
}

func TestExplainAnalyzeCounts(t *testing.T) {
	db := candlesDB(t, 100)
	// на каждую a до трех следующих минут, всего 3*100 - 6 = 294
	// close по модулю 7, а соседи отличаются на 1..3, так что совпадений нет
	plan := planText(t, mustExec(t, db, "explain analyze select count(*) from candles a join candles b on b.ts > a.ts and b.ts <= a.ts + 180 where a.close = b.close"))
	mustContain(t, plan,
		"100 rows",
		"100 lookups, 294 rows (~2.9 per a)",
		"294 -> 0 rows (0% kept)",
		"3. compute count(*)",
		"1 group",
		"total ", "read 394 rows, returned 1 row",
	)

	plan = planText(t, mustExec(t, db, "explain analyze select close, count(*) from candles where ts < 600 group by close having count(*) > 1"))
	mustContain(t, plan, "range on primary key: ts < 600", "10 rows", "7 groups", "keep groups if count(*) > 1", "7 -> 3 groups")

	// ANALYZE реально выполняет запрос, но результат не меняет
	if got := rowsString(mustExec(t, db, "select count(*) from candles where volume = 0")); got != "[34]" {
		t.Errorf("count вышел %s", got)
	}
	plan = planText(t, mustExec(t, db, "explain analyze select * from candles where volume = 0"))
	mustContain(t, plan, "100 -> 34 rows (34% kept)", "2. output *", "34 rows")
}

func TestExplainErrors(t *testing.T) {
	db := shopDB(t)
	for sql, want := range map[string]string{
		"explain analyze delete from users":                          "EXPLAIN ANALYZE only works with SELECT",
		"explain insert into users values (5, 'eve', 'e@x.kz', 'a')": "EXPLAIN only works with SELECT, UPDATE and DELETE",
		"explain explain select 1":                                   "EXPLAIN inside EXPLAIN",
		"explain (verbose) select 1":                                 "only ANALYZE is supported",
		"explain select nope from users":                             `column "nope" does not exist`,
	} {
		if _, err := Exec(db, sql); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: ошибка %v, надо %q", sql, err, want)
		}
	}
	// explain analyze delete не должен был ничего удалить
	if got := rowsString(mustExec(t, db, "select count(*) from users")); got != "[4]" {
		t.Errorf("users осталось %s", got)
	}
}

// выражение -> текст -> снова выражение должно дать то же дерево
func TestSqlText(t *testing.T) {
	for _, expr := range []string{
		"a - (b - c)", "(a - b) - c", "a * (b + c)", "-(a + 1)", "NOT (a = 1 OR b = 2)",
		"a = 1 AND (b = 2 OR c LIKE 'x''y%')", "count(*) > 1", "a.ts + 60 * 2", "x || 'a' || y", "a <> b",
	} {
		first := mustParse(t, "select "+expr).(*QLSelect).Output[0]
		text := sqlText(first)
		again := mustParse(t, "select "+text).(*QLSelect).Output[0]
		if !nodesEqual(first, again) {
			t.Errorf("%s -> %s поменяло смысл", expr, text)
		}
	}
	if text := sqlText(mustParse(t, "select (a - b) - c").(*QLSelect).Output[0]); text != "a - b - c" {
		t.Errorf("лишние скобки: %s", text)
	}
}

func TestNumbersText(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 999: "999", 1500: "1.5K", 7847702: "7.8M", 470862120: "471M", 362000: "362K"} {
		if got := countText(n); got != want {
			t.Errorf("countText(%d) = %s, надо %s", n, got, want)
		}
	}
	for pair, want := range map[[2]int64]string{{362, 470862}: "0.08%", {0, 5}: "0%", {1, 1000000}: "<0.01%", {34, 100}: "34%"} {
		if got := percentText(pair[0], pair[1]); got != want {
			t.Errorf("percentText(%v) = %s, надо %s", pair, got, want)
		}
	}
}

package ql

import (
	"slices"
	"strings"

	"github.com/Yogksai/gitDB/btree"
	"github.com/Yogksai/gitDB/table"
)

// самый тупой планировщик, режем WHERE по AND и ищем куски типа колонка = 5 или колонка > 5
// берем индекс где больше всего первых колонок зажато через =, плюс диапазон на следующей
// WHERE все равно потом проверяется на каждой строке, так что накосячить тут можно только в скорости
//
// при JOIN планируем каждую таблицу отдельно, и "константой" считается все что уже известно
// из строк внешних таблиц (outer), так o.user_id = u.id для orders превращается в o.user_id = 5

type colBounds struct {
	eq    *condition
	lower *condition // > или >=
	upper *condition // < или <=
}

type condition struct {
	col   string
	op    uint32
	val   table.Value
	expr  QLNode // как было написано в запросе, для EXPLAIN
	part  int    // из какого куска WHERE
	exact bool   // LIKE 'abc%' индекс отбирает ровно то что надо, перепроверять нечего
}

// что выбрал планировщик, по этому строим Scanner, и это же печатает EXPLAIN
type scanPlan struct {
	index   int         // -1 вся таблица по pk
	eq      []condition // колонки индекса зажатые через =, по порядку
	lower   *condition  // диапазон на следующей колонке
	upper   *condition
	parts   []QLNode // WHERE порезанный по AND
	covered []bool   // кусок целиком ушел в индекс, проверять его уже бессмысленно
}

func planScan(tdef *table.TableDef, alias string, where QLNode, outer table.Record) table.Scanner {
	return choosePlan(tdef, alias, where, outer).scanner()
}

func choosePlan(tdef *table.TableDef, alias string, where QLNode, outer table.Record) scanPlan {
	plan := scanPlan{index: -1, parts: splitAnd(where)}
	plan.covered = make([]bool, len(plan.parts))
	bounds := map[string]*colBounds{}
	conds := make([][]condition, len(plan.parts))
	for i, part := range plan.parts {
		conds[i] = indexConditions(tdef, alias, part, outer)
		for j := range conds[i] {
			cond := &conds[i][j]
			cond.part = i
			colBound := bounds[cond.col]
			if colBound == nil {
				colBound = &colBounds{}
				bounds[cond.col] = colBound
			}
			switch {
			case cond.op == QL_CMP_EQ && colBound.eq == nil:
				colBound.eq = cond
			case (cond.op == QL_CMP_GT || cond.op == QL_CMP_GE) && colBound.lower == nil:
				colBound.lower = cond
			case (cond.op == QL_CMP_LT || cond.op == QL_CMP_LE) && colBound.upper == nil:
				colBound.upper = cond
			}
		}
	}

	best, bestScore, bestEq := -1, 0, 0
	for i, index := range tdef.Indexes {
		eq := 0
		for eq < len(index) && bounds[index[eq]] != nil && bounds[index[eq]].eq != nil {
			eq++
		}
		score := eq * 4
		if eq < len(index) && bounds[index[eq]] != nil {
			if bounds[index[eq]].lower != nil {
				score++
			}
			if bounds[index[eq]].upper != nil {
				score++
			}
		}
		if score > bestScore {
			best, bestScore, bestEq = i, score, eq
		}
	}
	if best < 0 {
		return plan
	}

	plan.index = best
	index := tdef.Indexes[best]
	used := map[*condition]bool{}
	for _, col := range index[:bestEq] {
		plan.eq = append(plan.eq, *bounds[col].eq)
		used[bounds[col].eq] = true
	}
	if bestEq < len(index) && bounds[index[bestEq]] != nil {
		colBound := bounds[index[bestEq]]
		plan.lower, plan.upper = colBound.lower, colBound.upper
		used[plan.lower] = plan.lower != nil
		used[plan.upper] = plan.upper != nil
	}
	// LIKE 'a%b' индекс сужает только до 'a', такой кусок проверяем еще раз
	for i := range conds {
		plan.covered[i] = len(conds[i]) > 0 && (plan.parts[i].Type != QL_LIKE || conds[i][0].exact)
		for j := range conds[i] {
			if !used[&conds[i][j]] {
				plan.covered[i] = false
			}
		}
	}
	return plan
}

// по умолчанию вся таблица по pk, пустой ключ это минус/плюс бесконечность
func (plan scanPlan) scanner() table.Scanner {
	sc := table.Scanner{Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE}
	for _, cond := range plan.eq {
		sc.Key1.Cols = append(sc.Key1.Cols, cond.col)
		sc.Key1.Vals = append(sc.Key1.Vals, cond.val)
	}
	sc.Key2 = table.Record{Cols: slices.Clone(sc.Key1.Cols), Vals: slices.Clone(sc.Key1.Vals)}
	if plan.lower != nil {
		sc.Key1.Cols = append(sc.Key1.Cols, plan.lower.col)
		sc.Key1.Vals = append(sc.Key1.Vals, plan.lower.val)
		sc.Cmp1 = toBtreeCmp(plan.lower.op)
	}
	if plan.upper != nil {
		sc.Key2.Cols = append(sc.Key2.Cols, plan.upper.col)
		sc.Key2.Vals = append(sc.Key2.Vals, plan.upper.val)
		sc.Cmp2 = toBtreeCmp(plan.upper.op)
	}
	return sc
}

// a AND (b AND c) -> [a b c], OR не трогаем, он целиком один кусок
func splitAnd(node QLNode) []QLNode {
	if node.Type == QL_UNINIT {
		return nil
	}
	if node.Type == QL_AND {
		return append(splitAnd(node.Kids[0]), splitAnd(node.Kids[1])...)
	}
	return []QLNode{node}
}

func andNodes(a, b QLNode) QLNode {
	switch {
	case a.Type == QL_UNINIT:
		return b
	case b.Type == QL_UNINIT:
		return a
	}
	return binop(QL_AND, a, b)
}

// что из куска WHERE можно отдать индексу
//   - колонка op константа или константа op колонка (тогда op переворачиваем, 5 < a это a > 5)
//   - колонка LIKE 'abc%' это диапазон от 'abc' до 'abd' не включая
func indexConditions(tdef *table.TableDef, alias string, node QLNode, outer table.Record) []condition {
	if node.Type == QL_LIKE {
		col, ok := tableColumn(tdef, alias, node.Kids[0])
		if !ok || columnType(tdef, col) != table.TYPE_BYTES {
			return nil
		}
		pattern, ok := constantValue(tdef, alias, node.Kids[1], outer, table.TYPE_BYTES)
		if !ok {
			return nil
		}
		prefix := likePrefix(pattern.Str)
		if len(prefix) == 0 {
			return nil // '%abc' индекс не поможет, только полный скан
		}
		exact := string(pattern.Str) == string(prefix)+"%"
		conds := []condition{{col: col, op: QL_CMP_GE, val: table.Value{Type: table.TYPE_BYTES, Str: prefix}, expr: node, exact: exact}}
		if upper, ok := nextPrefix(prefix); ok {
			conds = append(conds, condition{col: col, op: QL_CMP_LT, val: table.Value{Type: table.TYPE_BYTES, Str: upper}, expr: node, exact: exact})
		}
		return conds
	}

	flipped := map[uint32]uint32{
		QL_CMP_EQ: QL_CMP_EQ, QL_CMP_GT: QL_CMP_LT, QL_CMP_GE: QL_CMP_LE,
		QL_CMP_LT: QL_CMP_GT, QL_CMP_LE: QL_CMP_GE,
	}
	if _, ok := flipped[node.Type]; !ok {
		return nil
	}
	column, constant, op := node.Kids[0], node.Kids[1], node.Type
	col, ok := tableColumn(tdef, alias, column)
	if !ok {
		column, constant, op = constant, column, flipped[op]
		if col, ok = tableColumn(tdef, alias, column); !ok {
			return nil
		}
	}
	val, ok := constantValue(tdef, alias, constant, outer, columnType(tdef, col))
	if !ok {
		return nil
	}
	return []condition{{col: col, op: op, val: val, expr: constant}}
}

// колонка этой таблицы, alias.col или просто col
func tableColumn(tdef *table.TableDef, alias string, node QLNode) (string, bool) {
	if node.Type != QL_SYM {
		return "", false
	}
	name := string(node.Str)
	if dot := strings.IndexByte(name, '.'); dot >= 0 {
		if name[:dot] != alias {
			return "", false
		}
		name = name[dot+1:]
	}
	return name, slices.Contains(tdef.Cols, name)
}

func columnType(tdef *table.TableDef, col string) uint32 {
	return tdef.Types[slices.Index(tdef.Cols, col)]
}

// выражение которое считается без строки этой таблицы, только по outer
// тип должен совпасть с колонкой, иначе пусть разбирается фильтр
func constantValue(tdef *table.TableDef, alias string, node QLNode, outer table.Record, want uint32) (table.Value, bool) {
	if refersTo(tdef, alias, node) {
		return table.Value{}, false
	}
	ctx := evalContext{env: outer}
	eval(&ctx, node)
	if ctx.err != nil || ctx.out.Type != want {
		return table.Value{}, false
	}
	return ctx.out, true
}

func refersTo(tdef *table.TableDef, alias string, node QLNode) bool {
	if _, ok := tableColumn(tdef, alias, node); ok {
		return true
	}
	return slices.ContainsFunc(node.Kids, func(kid QLNode) bool { return refersTo(tdef, alias, kid) })
}

func toBtreeCmp(op uint32) int {
	return map[uint32]int{
		QL_CMP_GE: btree.CMP_GE, QL_CMP_GT: btree.CMP_GT,
		QL_CMP_LT: btree.CMP_LT, QL_CMP_LE: btree.CMP_LE,
	}[op]
}

// кусок шаблона до первого % или _, \% это просто процент
func likePrefix(pattern []byte) []byte {
	var prefix []byte
	for i := 0; i < len(pattern); i++ {
		switch ch := pattern[i]; {
		case ch == '\\' && i+1 < len(pattern):
			i++
			prefix = append(prefix, pattern[i])
		case ch == '%' || ch == '_':
			return prefix
		default:
			prefix = append(prefix, ch)
		}
	}
	return prefix
}

// самая маленькая строка которая больше всех строк начинающихся с prefix
// abc -> abd, ab\xff -> ac, из одних \xff не бывает (тогда верхней границы нет)
func nextPrefix(prefix []byte) ([]byte, bool) {
	next := slices.Clone(prefix)
	for len(next) > 0 {
		last := len(next) - 1
		if next[last] < 0xff {
			next[last]++
			return next, true
		}
		next = next[:last]
	}
	return nil, false
}

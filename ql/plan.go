package ql

import (
	"slices"
	"strings"

	"GitDB/btree"
	"GitDB/table"
)

// самый тупой планировщик, режем WHERE по AND и ищем куски типа колонка = 5 или колонка > 5
// берем индекс где больше всего первых колонок зажато через =, плюс диапазон на следующей
// WHERE все равно потом проверяется на каждой строке, так что накосячить тут можно только в скорости
//
// при JOIN планируем каждую таблицу отдельно, и "константой" считается все что уже известно
// из строк внешних таблиц (outer), так o.user_id = u.id для orders превращается в o.user_id = 5

type colBounds struct {
	eq    *table.Value
	lower *bound // > или >=
	upper *bound // < или <=
}

type bound struct {
	cmp int // btree.CMP_*
	val table.Value
}

type condition struct {
	col string
	op  uint32
	val table.Value
}

func planScan(tdef *table.TableDef, alias string, where QLNode, outer table.Record) table.Scanner {
	bounds := map[string]*colBounds{}
	for _, part := range splitAnd(where) {
		for _, cond := range indexConditions(tdef, alias, part, outer) {
			colBound := bounds[cond.col]
			if colBound == nil {
				colBound = &colBounds{}
				bounds[cond.col] = colBound
			}
			switch {
			case cond.op == QL_CMP_EQ && colBound.eq == nil:
				colBound.eq = &cond.val
			case (cond.op == QL_CMP_GT || cond.op == QL_CMP_GE) && colBound.lower == nil:
				colBound.lower = &bound{toBtreeCmp(cond.op), cond.val}
			case (cond.op == QL_CMP_LT || cond.op == QL_CMP_LE) && colBound.upper == nil:
				colBound.upper = &bound{toBtreeCmp(cond.op), cond.val}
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

	// по умолчанию вся таблица по pk, пустой ключ это минус/плюс бесконечность
	sc := table.Scanner{Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE}
	if best < 0 {
		return sc
	}
	index := tdef.Indexes[best]
	for _, col := range index[:bestEq] {
		sc.Key1.Cols = append(sc.Key1.Cols, col)
		sc.Key1.Vals = append(sc.Key1.Vals, *bounds[col].eq)
	}
	sc.Key2 = table.Record{Cols: slices.Clone(sc.Key1.Cols), Vals: slices.Clone(sc.Key1.Vals)}
	if bestEq < len(index) {
		col := index[bestEq]
		if colBound := bounds[col]; colBound != nil {
			if colBound.lower != nil {
				sc.Key1.Cols = append(sc.Key1.Cols, col)
				sc.Key1.Vals = append(sc.Key1.Vals, colBound.lower.val)
				sc.Cmp1 = colBound.lower.cmp
			}
			if colBound.upper != nil {
				sc.Key2.Cols = append(sc.Key2.Cols, col)
				sc.Key2.Vals = append(sc.Key2.Vals, colBound.upper.val)
				sc.Cmp2 = colBound.upper.cmp
			}
		}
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
		conds := []condition{{col, QL_CMP_GE, table.Value{Type: table.TYPE_BYTES, Str: prefix}}}
		if upper, ok := nextPrefix(prefix); ok {
			conds = append(conds, condition{col, QL_CMP_LT, table.Value{Type: table.TYPE_BYTES, Str: upper}})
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
	return []condition{{col, op, val}}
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

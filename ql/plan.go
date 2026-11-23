package ql

import (
	"slices"

	"GitDB/btree"
	"GitDB/table"
)

// самый тупой планировщик, режем WHERE по AND и ищем куски типа колонка = 5 или колонка > 5
// берем индекс где больше всего первых колонок зажато через =, плюс диапазон на следующей
// WHERE все равно потом проверяется на каждой строке, так что накосячить тут можно только в скорости

type colBounds struct {
	eq    *table.Value
	lower *bound // > или >=
	upper *bound // < или <=
}

type bound struct {
	cmp int // btree.CMP_*
	val table.Value
}

func planScan(tdef *table.TableDef, where QLNode) table.Scanner {
	bounds := map[string]*colBounds{}
	for _, part := range splitAnd(where) {
		col, cmpCode, val, ok := simpleCondition(tdef, part)
		if !ok {
			continue
		}
		colBound := bounds[col]
		if colBound == nil {
			colBound = &colBounds{}
			bounds[col] = colBound
		}
		switch {
		case cmpCode == QL_CMP_EQ && colBound.eq == nil:
			colBound.eq = &val
		case (cmpCode == QL_CMP_GT || cmpCode == QL_CMP_GE) && colBound.lower == nil:
			colBound.lower = &bound{toBtreeCmp(cmpCode), val}
		case (cmpCode == QL_CMP_LT || cmpCode == QL_CMP_LE) && colBound.upper == nil:
			colBound.upper = &bound{toBtreeCmp(cmpCode), val}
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

// колонка op константа или константа op колонка (тогда op переворачиваем, 5 < a это a > 5)
// константа должна считаться без строки и тип должен совпасть с колонкой, иначе пусть разбирается фильтр
func simpleCondition(tdef *table.TableDef, node QLNode) (string, uint32, table.Value, bool) {
	flipped := map[uint32]uint32{
		QL_CMP_EQ: QL_CMP_EQ, QL_CMP_GT: QL_CMP_LT, QL_CMP_GE: QL_CMP_LE,
		QL_CMP_LT: QL_CMP_GT, QL_CMP_LE: QL_CMP_GE,
	}
	if _, ok := flipped[node.Type]; !ok {
		return "", 0, table.Value{}, false
	}
	column, constant, op := node.Kids[0], node.Kids[1], node.Type
	if column.Type != QL_SYM {
		column, constant, op = constant, column, flipped[op]
	}
	if column.Type != QL_SYM || usesColumns(constant) {
		return "", 0, table.Value{}, false
	}
	col := columnName(string(column.Str))
	idx := slices.Index(tdef.Cols, col)
	if idx < 0 {
		return "", 0, table.Value{}, false
	}
	ctx := evalContext{}
	eval(&ctx, constant)
	if ctx.err != nil || ctx.out.Type != tdef.Types[idx] {
		return "", 0, table.Value{}, false
	}
	return col, op, ctx.out, true
}

func usesColumns(node QLNode) bool {
	if node.Type == QL_SYM {
		return true
	}
	return slices.ContainsFunc(node.Kids, usesColumns)
}

func toBtreeCmp(op uint32) int {
	return map[uint32]int{
		QL_CMP_GE: btree.CMP_GE, QL_CMP_GT: btree.CMP_GT,
		QL_CMP_LT: btree.CMP_LT, QL_CMP_LE: btree.CMP_LE,
	}[op]
}

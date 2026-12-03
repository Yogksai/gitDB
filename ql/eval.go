package ql

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/Yogksai/gitDB/table"
)

// Вычисление выражений
// env это текущая строка, из нее берутся значения колонок
// ошибка запоминается в контексте, дальше все просто выходит, чтобы не тащить err через каждый case
type evalContext struct {
	env table.Record
	out table.Value
	err error
}

func evalErr(ctx *evalContext, format string, args ...any) {
	if ctx.err == nil {
		ctx.err = fmt.Errorf(format, args...)
		ctx.out.Type = QL_UNINIT
	}
}

// булевых нет, как в си 0 это ложь, все остальное правда
func boolValue(b bool) table.Value {
	if b {
		return table.Value{Type: table.TYPE_INT64, I64: 1}
	}
	return table.Value{Type: table.TYPE_INT64, I64: 0}
}

func eval(ctx *evalContext, node QLNode) {
	if ctx.err != nil {
		return
	}
	switch node.Type {
	case QL_SYM:
		// users.name ищем как есть (так лежит excluded.name), потом просто name
		name := string(node.Str)
		val := ctx.env.Get(name)
		if val == nil {
			val = ctx.env.Get(columnName(name))
		}
		if val != nil {
			ctx.out = *val
		} else {
			evalErr(ctx, "column %q does not exist", name)
		}
	case QL_I64, QL_STR:
		ctx.out = node.Value
	case QL_NEG:
		eval(ctx, node.Kids[0])
		if ctx.out.Type == table.TYPE_INT64 {
			ctx.out.I64 = -ctx.out.I64
		} else {
			evalErr(ctx, "QL_NEG type error")
		}
	case QL_NOT:
		eval(ctx, node.Kids[0])
		if ctx.out.Type == table.TYPE_INT64 {
			ctx.out = boolValue(ctx.out.I64 == 0)
		} else {
			evalErr(ctx, "QL_NOT type error")
		}
	case QL_AND, QL_OR:
		evalLogic(ctx, node)
	case QL_ADD, QL_SUB, QL_MUL, QL_DIV, QL_MOD:
		evalArith(ctx, node)
	case QL_CONCAT:
		evalConcat(ctx, node)
	case QL_CMP_GE, QL_CMP_GT, QL_CMP_LT, QL_CMP_LE, QL_CMP_EQ, QL_CMP_NE:
		evalCmp(ctx, node)
	case QL_LIKE, QL_ILIKE:
		evalLike(ctx, node)
	case QL_CALL:
		// агрегаты до сюда не доходят, GROUP BY заранее заменяет их на готовые значения
		if slices.Contains(aggregateNames, string(node.Str)) {
			evalErr(ctx, "aggregate functions are not allowed here")
		} else {
			evalErr(ctx, "function %s() does not exist", node.Str)
		}
	case QL_TUP:
		evalErr(ctx, "a tuple is only allowed in comparisons")
	default:
		evalErr(ctx, "unknown expression")
	}
}

// сокращенно, если по левой части уже все ясно правую не считаем
// так 0 and (1 / 0) это 0 а не деление на ноль
func evalLogic(ctx *evalContext, node QLNode) {
	eval(ctx, node.Kids[0])
	if ctx.out.Type != table.TYPE_INT64 {
		evalErr(ctx, "QL_AND/QL_OR type error")
		return
	}
	left := ctx.out.I64 != 0
	if (node.Type == QL_AND && !left) || (node.Type == QL_OR && left) {
		ctx.out = boolValue(left)
		return
	}
	eval(ctx, node.Kids[1])
	if ctx.out.Type != table.TYPE_INT64 {
		evalErr(ctx, "QL_AND/QL_OR type error")
		return
	}
	ctx.out = boolValue(ctx.out.I64 != 0)
}

// склейка ||, как в postgres число приклеивается как текст ('a' || 1 = 'a1')
func evalConcat(ctx *evalContext, node QLNode) {
	eval(ctx, node.Kids[0])
	left := ctx.out
	eval(ctx, node.Kids[1])
	right := ctx.out
	if ctx.err != nil {
		return
	}
	text := func(val table.Value) []byte {
		if val.Type == table.TYPE_BYTES {
			return val.Str
		}
		return []byte(fmt.Sprint(val.I64))
	}
	joined := append(append([]byte{}, text(left)...), text(right)...)
	ctx.out = table.Value{Type: table.TYPE_BYTES, Str: joined}
}

// только числа, строки клеятся через ||
func evalArith(ctx *evalContext, node QLNode) {
	eval(ctx, node.Kids[0])
	left := ctx.out
	eval(ctx, node.Kids[1])
	right := ctx.out
	if ctx.err != nil {
		return
	}
	if left.Type != table.TYPE_INT64 || right.Type != table.TYPE_INT64 {
		evalErr(ctx, "operator %s needs integers on both sides", opNames[node.Type])
		return
	}
	a, b := left.I64, right.I64
	var result int64
	switch node.Type {
	case QL_ADD:
		result = a + b
	case QL_SUB:
		result = a - b
	case QL_MUL:
		result = a * b
	case QL_DIV, QL_MOD:
		if b == 0 {
			evalErr(ctx, "division by zero")
			return
		}
		if node.Type == QL_DIV {
			result = a / b
		} else {
			result = a % b
		}
	}
	ctx.out = table.Value{Type: table.TYPE_INT64, I64: result}
}

// кортежи сравниваются по порядку, как строки по буквам, (1, 'b') > (1, 'a')
func evalCmp(ctx *evalContext, node QLNode) {
	left, right := node.Kids[0], node.Kids[1]
	var lhs, rhs []QLNode
	switch {
	case left.Type == QL_TUP && right.Type == QL_TUP:
		lhs, rhs = left.Kids, right.Kids
		if len(lhs) != len(rhs) {
			evalErr(ctx, "tuple length mismatch")
			return
		}
	case left.Type == QL_TUP || right.Type == QL_TUP:
		evalErr(ctx, "cannot compare a tuple with a scalar")
		return
	default:
		lhs, rhs = []QLNode{left}, []QLNode{right}
	}
	result := 0
	for i := 0; i < len(lhs) && result == 0; i++ {
		eval(ctx, lhs[i])
		a := ctx.out
		eval(ctx, rhs[i])
		b := ctx.out
		if ctx.err != nil {
			return
		}
		if a.Type != b.Type {
			evalErr(ctx, "comparison type error")
			return
		}
		result = compareValues(a, b)
	}
	var ok bool
	switch node.Type {
	case QL_CMP_GE:
		ok = result >= 0
	case QL_CMP_GT:
		ok = result > 0
	case QL_CMP_LT:
		ok = result < 0
	case QL_CMP_LE:
		ok = result <= 0
	case QL_CMP_EQ:
		ok = result == 0
	case QL_CMP_NE:
		ok = result != 0
	}
	ctx.out = boolValue(ok)
}

// LIKE, % любой кусок (хоть пустой), _ ровно один символ, \ экранирует следующий
// ILIKE то же самое без учета регистра
func evalLike(ctx *evalContext, node QLNode) {
	eval(ctx, node.Kids[0])
	text := ctx.out
	eval(ctx, node.Kids[1])
	pattern := ctx.out
	if ctx.err != nil {
		return
	}
	if text.Type != table.TYPE_BYTES || pattern.Type != table.TYPE_BYTES {
		evalErr(ctx, "operator %s needs text on both sides", opNames[node.Type])
		return
	}
	textStr, patternStr := string(text.Str), string(pattern.Str)
	if node.Type == QL_ILIKE {
		textStr, patternStr = strings.ToLower(textStr), strings.ToLower(patternStr)
	}
	ctx.out = boolValue(likeMatch([]rune(textStr), []rune(patternStr)))
}

// по символам, а не по байтам, иначе _ съест половину русской буквы
// жадно идем вперед, а при несовпадении откатываемся к последнему % и пробуем отдать ему на символ больше
func likeMatch(text, pattern []rune) bool {
	textPos, patternPos := 0, 0
	starPattern, starText := -1, 0 // где был последний % и с какого места текста он начал
	for textPos < len(text) {
		if patternPos < len(pattern) {
			ch := pattern[patternPos]
			switch {
			case ch == '%':
				starPattern, starText = patternPos, textPos
				patternPos++
				continue
			case ch == '_':
				textPos++
				patternPos++
				continue
			case ch == '\\' && patternPos+1 < len(pattern):
				if pattern[patternPos+1] == text[textPos] {
					textPos++
					patternPos += 2
					continue
				}
			case ch == text[textPos]:
				textPos++
				patternPos++
				continue
			}
		}
		if starPattern < 0 {
			return false
		}
		starText++
		textPos, patternPos = starText, starPattern+1
	}
	for patternPos < len(pattern) && pattern[patternPos] == '%' {
		patternPos++
	}
	return patternPos == len(pattern)
}

func compareValues(a, b table.Value) int {
	if a.Type == table.TYPE_BYTES {
		return bytes.Compare(a.Str, b.Str)
	}
	return cmp.Compare(a.I64, b.I64)
}

func evalAll(env table.Record, exprs []QLNode) ([]table.Value, error) {
	vals := make([]table.Value, len(exprs))
	for i, expr := range exprs {
		ctx := evalContext{env: env}
		eval(&ctx, expr)
		if ctx.err != nil {
			return nil, ctx.err
		}
		vals[i] = ctx.out
	}
	return vals, nil
}

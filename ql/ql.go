package ql

import (
	"fmt"
	"strings"

	"github.com/Yogksai/gitDB/table"
)

// QLNode узел дерева выражения
// значение (число, строка, имя колонки) лежит прямо в Value, у операторов в Type код оператора,
// а операнды в Kids
// например a + b * c это (+ a (* b c))
type QLNode struct {
	table.Value
	Kids []QLNode
}

const (
	QL_UNINIT = 0
	// значения, совпадают с типами таблицы
	QL_STR = table.TYPE_BYTES
	QL_I64 = table.TYPE_INT64
	// сравнения
	QL_CMP_GE = 10 // >=
	QL_CMP_GT = 11 // >
	QL_CMP_LT = 12 // <
	QL_CMP_LE = 13 // <=
	QL_CMP_EQ = 14 // =
	QL_CMP_NE = 15 // != или <>
	QL_LIKE   = 16 // like, % любой кусок, _ один символ
	QL_ILIKE  = 17 // ilike, то же без учета регистра
	// арифметика
	QL_ADD = 20
	QL_SUB = 21
	QL_MUL = 22
	QL_DIV = 23
	QL_MOD = 24
	// строки
	QL_CONCAT = 25 // ||
	// логика
	QL_AND = 30
	QL_OR  = 31
	// унарные
	QL_NOT = 50
	QL_NEG = 51
	// всякое
	QL_SYM  = 100 // имя колонки, может быть с таблицей users.name
	QL_TUP  = 101 // (a, b)
	QL_STAR = 102 // select *, в Str алиас если u.*
	QL_CALL = 103 // вызов функции, имя в Str, аргументы в Kids, count(*) это (count *)
)

var opNames = map[uint32]string{
	QL_CMP_GE: ">=", QL_CMP_GT: ">", QL_CMP_LT: "<", QL_CMP_LE: "<=",
	QL_CMP_EQ: "=", QL_CMP_NE: "!=", QL_ADD: "+", QL_SUB: "-", QL_MUL: "*",
	QL_DIV: "/", QL_MOD: "%", QL_CONCAT: "||", QL_AND: "and", QL_OR: "or", QL_NOT: "not",
	QL_NEG: "-", QL_TUP: "tuple", QL_LIKE: "like", QL_ILIKE: "ilike",
}

// печатает дерево как в лиспе, чисто для тестов и отладки
func (node QLNode) String() string {
	switch node.Type {
	case QL_SYM:
		return string(node.Str)
	case QL_I64:
		return fmt.Sprint(node.I64)
	case QL_STR:
		return fmt.Sprintf("%q", node.Str)
	case QL_STAR:
		if len(node.Str) > 0 {
			return string(node.Str) + ".*"
		}
		return "*"
	case QL_UNINIT:
		return "<nil>"
	}
	parts := []string{opNames[node.Type]}
	if node.Type == QL_CALL {
		parts[0] = string(node.Str)
	}
	for _, kid := range node.Kids {
		parts = append(parts, kid.String())
	}
	return "(" + strings.Join(parts, " ") + ")"
}

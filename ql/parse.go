package ql

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"GitDB/btree"
	"GitDB/table"
)

// Язык запросов, похож на sql но проще
//
//	create table t (a int64, b string, index (b), primary key (a));
//	select a, b * 2 as x from t index by a > 1 and a < 5 filter b != 'x' limit 10;
//	insert into t (a, b) values (1, 'x'), (2, 'y');
//	upsert into t (a, b) values (1, 'z');
//	update t set b = 'q' index by a = 1;
//	delete from t filter b = 'q';
//
// INDEX BY это диапазон по индексу (идет в Scanner), FILTER проверяется на каждой строке
// где индекс а где фильтр решает юзер, оптимизатора нет и не будет

type QLScan struct {
	Table  string
	Key1   QLNode // INDEX BY первое сравнение
	Key2   QLNode // и второе, если есть
	Filter QLNode
	Offset int64
	Limit  int64
}

type QLSelect struct {
	QLScan
	Names  []string // имена колонок результата (expr AS name)
	Output []QLNode
}

type QLUpdate struct {
	QLScan
	Names  []string
	Values []QLNode
}

type QLDelete struct {
	QLScan
}

type QLInsert struct {
	Table  string
	Mode   int // btree.MODE_INSERT_ONLY или MODE_UPSERT
	Names  []string
	Values [][]QLNode // строка на каждую скобку после VALUES
}

type QLCreateTable struct {
	Def table.TableDef
}

// Парсер рекурсивным спуском, на каждое правило грамматики своя функция
// ошибка летит паникой и ловится в ParseStmt, иначе каждая функция возвращала бы err, заебешься

type Parser struct {
	input []byte
	pos   int
}

type parseError struct{ msg string }

func fail(p *Parser, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	panic(&parseError{fmt.Sprintf("parse error at %d: %s", p.pos, msg)})
}

func ParseStmt(sql string) (stmt any, err error) {
	p := &Parser{input: []byte(sql)}
	defer func() {
		if r := recover(); r != nil {
			parseErr, ok := r.(*parseError)
			if !ok {
				panic(r) // это уже не кривой sql а баг
			}
			stmt, err = nil, errors.New(parseErr.msg)
		}
	}()
	stmt = parseStatement(p)
	parseKeyword(p, ";") // ; в конце по желанию
	skipSpace(p)
	if p.pos < len(p.input) {
		fail(p, "unexpected trailing input")
	}
	return stmt, nil
}

func parseStatement(p *Parser) any {
	switch {
	case parseKeyword(p, "create", "table"):
		return parseCreateTable(p)
	case parseKeyword(p, "select"):
		return parseSelect(p)
	case parseKeyword(p, "insert", "into"):
		return parseInsert(p, btree.MODE_INSERT_ONLY)
	case parseKeyword(p, "upsert", "into"):
		return parseInsert(p, btree.MODE_UPSERT)
	case parseKeyword(p, "update"):
		return parseUpdate(p)
	case parseKeyword(p, "delete", "from"):
		return parseDelete(p)
	}
	fail(p, "unknown statement")
	return nil
}

// лексика, отдельного токенайзера нет, читаем прямо из строки

func skipSpace(p *Parser) {
	for p.pos < len(p.input) && strings.IndexByte(" \t\r\n", p.input[p.pos]) >= 0 {
		p.pos++
	}
}

func isNameStart(ch byte) bool {
	return ch == '_' || ch == '@' || ('a' <= ch && ch <= 'z') || ('A' <= ch && ch <= 'Z')
}

func isNameChar(ch byte) bool {
	return isNameStart(ch) || ('0' <= ch && ch <= '9')
}

// съесть слова подряд (регистр не важен), если хоть одно не совпало откатываемся
// слово должно кончаться, иначе "selectx" сматчится как "select"
func parseKeyword(p *Parser, words ...string) bool {
	saved := p.pos
	for _, word := range words {
		skipSpace(p)
		end := p.pos + len(word)
		if end > len(p.input) || !strings.EqualFold(string(p.input[p.pos:end]), word) {
			p.pos = saved
			return false
		}
		if isNameChar(word[len(word)-1]) && end < len(p.input) && isNameChar(p.input[end]) {
			p.pos = saved
			return false
		}
		p.pos = end
	}
	return true
}

func expect(p *Parser, word string, msg string) {
	if !parseKeyword(p, word) {
		fail(p, "%s", msg)
	}
}

var reserved = []string{
	"select", "from", "index", "by", "filter", "limit", "and", "or", "not",
	"as", "insert", "upsert", "into", "values", "update", "set", "delete",
	"create", "table", "primary", "key",
}

func parseName(p *Parser) (string, bool) {
	skipSpace(p)
	end := p.pos
	if end >= len(p.input) || !isNameStart(p.input[end]) {
		return "", false
	}
	for end < len(p.input) && isNameChar(p.input[end]) {
		end++
	}
	name := string(p.input[p.pos:end])
	if slices.Contains(reserved, strings.ToLower(name)) {
		return "", false
	}
	p.pos = end
	return name, true
}

func mustName(p *Parser) string {
	name, ok := parseName(p)
	if !ok {
		fail(p, "expect name")
	}
	return name
}

// минус тут не парсим, -5 это унарный минус от 5
func parseNumber(p *Parser) (int64, bool) {
	skipSpace(p)
	end := p.pos
	for end < len(p.input) && '0' <= p.input[end] && p.input[end] <= '9' {
		end++
	}
	if end == p.pos || (end < len(p.input) && isNameChar(p.input[end])) {
		return 0, false
	}
	num, err := strconv.ParseInt(string(p.input[p.pos:end]), 10, 64)
	if err != nil {
		fail(p, "bad number")
	}
	p.pos = end
	return num, true
}

func mustNumber(p *Parser) int64 {
	num, ok := parseNumber(p)
	if !ok {
		fail(p, "expect number")
	}
	return num
}

// строка в ” или "", внутри \n \t и \что_угодно
func parseString(p *Parser) ([]byte, bool) {
	skipSpace(p)
	if p.pos >= len(p.input) || (p.input[p.pos] != '\'' && p.input[p.pos] != '"') {
		return nil, false
	}
	quote := p.input[p.pos]
	var out []byte
	for i := p.pos + 1; i < len(p.input); i++ {
		ch := p.input[i]
		switch {
		case ch == quote:
			p.pos = i + 1
			return out, true
		case ch == '\\' && i+1 < len(p.input):
			i++
			switch p.input[i] {
			case 'n':
				out = append(out, '\n')
			case 't':
				out = append(out, '\t')
			default:
				out = append(out, p.input[i])
			}
		default:
			out = append(out, ch)
		}
	}
	fail(p, "unterminated string")
	return nil, false
}

// (a, b, c)
func parseNameList(p *Parser) []string {
	expect(p, "(", "expect (")
	names := []string{mustName(p)}
	for parseKeyword(p, ",") {
		names = append(names, mustName(p))
	}
	expect(p, ")", "expect )")
	return names
}

// Выражения, от слабого приоритета к сильному
//
//	or < and < not < сравнения < + - < * / % < унарный минус < атом
//
// каждый уровень зовет следующий, так приоритет получается сам собой

func binop(op uint32, left, right QLNode) QLNode {
	return QLNode{Value: table.Value{Type: op}, Kids: []QLNode{left, right}}
}

// a op b op c, левоассоциативно, то есть ((a op b) op c)
func parseBinopChain(p *Parser, next func(*Parser) QLNode, ops []string, codes []uint32) QLNode {
	left := next(p)
	for {
		matched := false
		for i, op := range ops {
			if parseKeyword(p, op) {
				left = binop(codes[i], left, next(p))
				matched = true
				break
			}
		}
		if !matched {
			return left
		}
	}
}

func parseOr(p *Parser) QLNode {
	return parseBinopChain(p, parseAnd, []string{"or"}, []uint32{QL_OR})
}

func parseAnd(p *Parser) QLNode {
	return parseBinopChain(p, parseNot, []string{"and"}, []uint32{QL_AND})
}

func parseNot(p *Parser) QLNode {
	if parseKeyword(p, "not") {
		return QLNode{Value: table.Value{Type: QL_NOT}, Kids: []QLNode{parseNot(p)}}
	}
	return parseCmp(p)
}

// сравнение не цепочка, a < b < c не бывает
// длинные операторы раньше коротких, а то от >= съестся только >
func parseCmp(p *Parser) QLNode {
	left := parseAdd(p)
	ops := []string{">=", "<=", "!=", "<>", "=", "<", ">"}
	codes := []uint32{QL_CMP_GE, QL_CMP_LE, QL_CMP_NE, QL_CMP_NE, QL_CMP_EQ, QL_CMP_LT, QL_CMP_GT}
	for i, op := range ops {
		if parseKeyword(p, op) {
			return binop(codes[i], left, parseAdd(p))
		}
	}
	return left
}

func parseAdd(p *Parser) QLNode {
	return parseBinopChain(p, parseMul, []string{"+", "-"}, []uint32{QL_ADD, QL_SUB})
}

func parseMul(p *Parser) QLNode {
	return parseBinopChain(p, parseUnary, []string{"*", "/", "%"}, []uint32{QL_MUL, QL_DIV, QL_MOD})
}

func parseUnary(p *Parser) QLNode {
	if parseKeyword(p, "-") {
		return QLNode{Value: table.Value{Type: QL_NEG}, Kids: []QLNode{parseUnary(p)}}
	}
	return parseAtom(p)
}

// (выражение), (кортеж, из, нескольких), число, строка, колонка
func parseAtom(p *Parser) QLNode {
	if parseKeyword(p, "(") {
		first := parseOr(p)
		if !parseKeyword(p, ",") {
			expect(p, ")", "expect )")
			return first
		}
		tuple := QLNode{Value: table.Value{Type: QL_TUP}, Kids: []QLNode{first, parseOr(p)}}
		for parseKeyword(p, ",") {
			tuple.Kids = append(tuple.Kids, parseOr(p))
		}
		expect(p, ")", "expect )")
		return tuple
	}
	if num, ok := parseNumber(p); ok {
		return QLNode{Value: table.Value{Type: QL_I64, I64: num}}
	}
	if str, ok := parseString(p); ok {
		return QLNode{Value: table.Value{Type: QL_STR, Str: str}}
	}
	if name, ok := parseName(p); ok {
		return QLNode{Value: table.Value{Type: QL_SYM, Str: []byte(name)}}
	}
	fail(p, "expect expression")
	return QLNode{}
}

// Операторы

// колонки, index (...) и primary key (...) в любом порядке, запятая в конце можно
// pk переставляем в начало, таблица так хочет
func parseCreateTable(p *Parser) *QLCreateTable {
	stmt := &QLCreateTable{}
	stmt.Def.Name = mustName(p)
	expect(p, "(", "expect (")
	var cols []string
	var types []uint32
	var pkey []string
	var indexes [][]string
	for !parseKeyword(p, ")") {
		switch {
		case parseKeyword(p, "primary", "key"):
			if pkey != nil {
				fail(p, "duplicated primary key")
			}
			pkey = parseNameList(p)
		case parseKeyword(p, "index"):
			indexes = append(indexes, parseNameList(p))
		default:
			cols = append(cols, mustName(p))
			switch typ := strings.ToLower(mustName(p)); typ {
			case "int64", "int":
				types = append(types, table.TYPE_INT64)
			case "bytes", "string":
				types = append(types, table.TYPE_BYTES)
			default:
				fail(p, "unknown type: %s", typ)
			}
		}
		if !parseKeyword(p, ",") {
			expect(p, ")", "expect , or )")
			break
		}
	}
	if pkey == nil {
		fail(p, "missing primary key")
	}
	for i, col := range pkey {
		j := slices.Index(cols, col)
		if j < 0 {
			fail(p, "unknown primary key column: %s", col)
		}
		cols[i], cols[j] = cols[j], cols[i]
		types[i], types[j] = types[j], types[i]
	}
	stmt.Def.Cols, stmt.Def.Types = cols, types
	stmt.Def.Indexes = append([][]string{pkey}, indexes...)
	return stmt
}

func parseSelect(p *Parser) *QLSelect {
	stmt := &QLSelect{}
	parseSelectExpr(p, stmt)
	for parseKeyword(p, ",") {
		parseSelectExpr(p, stmt)
	}
	expect(p, "from", "expect `FROM` table")
	stmt.Table = mustName(p)
	parseScan(p, &stmt.QLScan)
	return stmt
}

// без AS имя колонки это просто текст выражения
func parseSelectExpr(p *Parser, stmt *QLSelect) {
	if parseKeyword(p, "*") {
		stmt.Names = append(stmt.Names, "*")
		stmt.Output = append(stmt.Output, QLNode{Value: table.Value{Type: QL_STAR}})
		return
	}
	skipSpace(p)
	start := p.pos
	expr := parseOr(p)
	name := strings.TrimSpace(string(p.input[start:p.pos]))
	if parseKeyword(p, "as") {
		name = mustName(p)
	}
	stmt.Names = append(stmt.Names, name)
	stmt.Output = append(stmt.Output, expr)
}

// INDEX BY ... FILTER ... LIMIT ..., все по желанию
func parseScan(p *Parser, scan *QLScan) {
	if parseKeyword(p, "index", "by") {
		parseIndexBy(p, scan)
	}
	if parseKeyword(p, "filter") {
		scan.Filter = parseOr(p)
	}
	scan.Offset, scan.Limit = 0, math.MaxInt64
	if parseKeyword(p, "limit") {
		parseLimit(p, scan)
	}
}

// одно или два сравнения через and, тут and это разделитель а не логика,
// поэтому парсим с уровня сравнений а не parseOr
func parseIndexBy(p *Parser, scan *QLScan) {
	isCmp := func(node QLNode) bool { return QL_CMP_GE <= node.Type && node.Type <= QL_CMP_EQ }
	scan.Key1 = parseCmp(p)
	if !isCmp(scan.Key1) {
		fail(p, "bad `INDEX BY`: expect a comparison")
	}
	if parseKeyword(p, "and") {
		scan.Key2 = parseCmp(p)
		if !isCmp(scan.Key2) {
			fail(p, "bad `INDEX BY`: expect a comparison")
		}
	}
}

// LIMIT n или LIMIT offset, n как в mysql
func parseLimit(p *Parser, scan *QLScan) {
	num := mustNumber(p)
	if parseKeyword(p, ",") {
		scan.Offset, scan.Limit = num, mustNumber(p)
	} else {
		scan.Limit = num
	}
}

func parseInsert(p *Parser, mode int) *QLInsert {
	stmt := &QLInsert{Mode: mode}
	stmt.Table = mustName(p)
	stmt.Names = parseNameList(p)
	expect(p, "values", "expect VALUES")
	for {
		expect(p, "(", "expect (")
		row := []QLNode{parseOr(p)}
		for parseKeyword(p, ",") {
			row = append(row, parseOr(p))
		}
		expect(p, ")", "expect )")
		if len(row) != len(stmt.Names) {
			fail(p, "values do not match columns")
		}
		stmt.Values = append(stmt.Values, row)
		if !parseKeyword(p, ",") {
			return stmt
		}
	}
}

func parseUpdate(p *Parser) *QLUpdate {
	stmt := &QLUpdate{}
	stmt.Table = mustName(p)
	expect(p, "set", "expect SET")
	for {
		stmt.Names = append(stmt.Names, mustName(p))
		expect(p, "=", "expect =")
		stmt.Values = append(stmt.Values, parseOr(p))
		if !parseKeyword(p, ",") {
			break
		}
	}
	parseScan(p, &stmt.QLScan)
	return stmt
}

func parseDelete(p *Parser) *QLDelete {
	stmt := &QLDelete{}
	stmt.Table = mustName(p)
	parseScan(p, &stmt.QLScan)
	return stmt
}

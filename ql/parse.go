package ql

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/Yogksai/gitDB/table"
)

// SQL как в postgres, не весь конечно, я не ебанутый, только кусок который реально нужен
//
//	CREATE TABLE users (id bigint PRIMARY KEY, name text NOT NULL, age int);
//	CREATE INDEX ON users (age);
//	INSERT INTO users (id, name, age) VALUES (1, 'alice', 30), (2, 'bob', 25);
//	INSERT INTO users VALUES (1, 'alice', 31) ON CONFLICT (id) DO UPDATE SET age = EXCLUDED.age;
//	SELECT name, age * 2 AS double FROM users WHERE age > 20 ORDER BY age DESC LIMIT 10 OFFSET 5;
//	SELECT u.name, count(*) FROM users u JOIN orders o ON o.user_id = u.id
//	  WHERE u.name LIKE 'a%' GROUP BY u.name HAVING count(*) > 1;
//	CREATE TABLE orders (id bigint PRIMARY KEY, user_id bigint REFERENCES users, code text UNIQUE);
//	UPDATE users SET age = age + 1 WHERE id = 1;
//	DELETE FROM users WHERE age < 18;
//	BEGIN; ... COMMIT; / ROLLBACK;
//	EXPLAIN ANALYZE SELECT ...;   план, вывод свой, см explain.go
//	DROP TABLE IF EXISTS orders, users;
//	VACUUM;   переписать файл без мусора, только вне транзакции
//
// индекс по WHERE выбирается сам (см planScan), руками ничего указывать не надо
// чего нет, NULL (и поэтому LEFT/RIGHT JOIN), подзапросы, DISTINCT, обычные функции вроде lower()

type QLOrder struct {
	Expr QLNode
	Desc bool
}

// FROM a JOIN b ON ... JOIN c ON ...
type QLFrom struct {
	Table string
	Alias string // как таблицу звать в выражениях, по умолчанию ее имя
	On    QLNode // у первой таблицы, CROSS JOIN и через запятую пусто
	AsOf  *QLAsOf
	Call  bool          // gitdb_diff('books', 2, 5), таблица которую считает функция (virtual.go)
	Args  []table.Value // аргументы, только числа и строки
}

// FROM books AS OF 4 или AS OF 'a1b2c3', как в oracle (AS OF SCN) и dolt
// читаем таблицу как она была после коммита из gitdb_log
type QLAsOf struct {
	Commit int64  // id коммита, если задан числом
	Hash   string // или hash (можно начало), тогда Commit ищем по gitdb_log
}

type QLSelect struct {
	From    []QLFrom // пусто если без FROM, тогда одна строка (select 1 + 1)
	Names   []string
	Output  []QLNode
	Where   QLNode
	GroupBy []QLNode
	Having  QLNode
	OrderBy []QLOrder
	Offset  int64
	Limit   int64
}

type QLUpdate struct {
	Table  string
	Names  []string
	Values []QLNode
	Where  QLNode
}

type QLDelete struct {
	Table string
	Where QLNode
}

const (
	CONFLICT_ERROR   = 0 // как обычно, дубликат ключа это ошибка
	CONFLICT_NOTHING = 1 // ON CONFLICT DO NOTHING
	CONFLICT_UPDATE  = 2 // ON CONFLICT (...) DO UPDATE SET ...
)

type QLInsert struct {
	Table      string
	Names      []string   // nil значит все колонки по порядку
	Values     [][]QLNode // строка на каждую скобку после VALUES
	OnConflict int
	// для DO UPDATE, тут EXCLUDED.col это то что пытались вставить
	ConflictCols []string
	SetNames     []string
	SetValues    []QLNode
}

type QLCreateTable struct {
	Def table.TableDef
}

type QLCreateIndex struct {
	Table  string
	Cols   []string
	Unique bool
}

// DROP TABLE [IF EXISTS] a, b [RESTRICT], CASCADE нет
type QLDropTable struct {
	Tables   []string
	IfExists bool
}

// SET gitdb.keep_commits = 100, SET ... TO all, пока только эта настройка
// в postgres SET живет до конца сессии, а у нас пишется в базу, окно снимков одно на файл
type QLSet struct {
	Name  string
	Value string
}

// SHOW gitdb.keep_commits
type QLShow struct {
	Name string
}

// CREATE BRANCH test, от текущей ветки, переключиться это SET gitdb.branch = 'test'
type QLCreateBranch struct {
	Name string
}

// MERGE BRANCH test, влить test в текущую, пока только fast-forward
type QLMergeBranch struct {
	Name string
}

// CALL gitdb_commit('сообщение'), CALL gitdb_restore(57), как процедуры в Dolt
// COMMIT занят под транзакции, поэтому коммит в историю это процедура
type QLCall struct {
	Name string
	Args []table.Value
}

// DROP BRANCH [IF EXISTS] test
type QLDropBranch struct {
	Name     string
	IfExists bool
}

// VACUUM и VACUUM FULL одно и то же, файл переписывается целиком (как VACUUM FULL в postgres)
type QLVacuum struct{}

// EXPLAIN SELECT ..., EXPLAIN ANALYZE SELECT ..., EXPLAIN (ANALYZE) SELECT ...
type QLExplain struct {
	Analyze bool
	Stmt    any
}

type QLBegin struct{}
type QLCommit struct{}
type QLRollback struct{}

// Парсер рекурсивным спуском, на каждое правило грамматики своя функция
// ошибка летит паникой и ловится в ParseStmt, иначе каждая функция возвращала бы err, заебешься

type Parser struct {
	input []byte
	pos   int
}

type parseError struct{ msg string }

func fail(p *Parser, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	near := string(p.input[p.pos:min(p.pos+20, len(p.input))])
	panic(&parseError{fmt.Sprintf("syntax error at position %d near %q: %s", p.pos, near, msg)})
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
	parseKeyword(p, ";")
	skipSpace(p)
	if p.pos < len(p.input) {
		fail(p, "unexpected input after the statement")
	}
	return stmt, nil
}

func parseStatement(p *Parser) any {
	switch {
	case parseKeyword(p, "create", "table"):
		return parseCreateTable(p)
	case parseKeyword(p, "create", "branch"):
		return &QLCreateBranch{Name: parseBranchName(p)}
	case parseKeyword(p, "merge", "branch"):
		return &QLMergeBranch{Name: parseBranchName(p)}
	case parseKeyword(p, "call"):
		stmt := &QLCall{Name: mustIdent(p)}
		expect(p, "(", "expected ( after the procedure name")
		stmt.Args = parseCallArgs(p)
		return stmt
	case parseKeyword(p, "drop", "branch"):
		stmt := &QLDropBranch{IfExists: parseKeyword(p, "if", "exists")}
		stmt.Name = parseBranchName(p)
		return stmt
	case parseKeyword(p, "create", "index"):
		return parseCreateIndex(p)
	case parseKeyword(p, "create", "unique", "index"):
		stmt := parseCreateIndex(p)
		stmt.Unique = true
		return stmt
	case parseKeyword(p, "select"):
		return parseSelect(p)
	case parseKeyword(p, "insert", "into"):
		return parseInsert(p)
	case parseKeyword(p, "update"):
		return parseUpdate(p)
	case parseKeyword(p, "delete", "from"):
		return parseDelete(p)
	case parseKeyword(p, "drop", "table"):
		stmt := &QLDropTable{IfExists: parseKeyword(p, "if", "exists")}
		stmt.Tables = append(stmt.Tables, mustIdent(p))
		for parseKeyword(p, ",") {
			stmt.Tables = append(stmt.Tables, mustIdent(p))
		}
		if parseKeyword(p, "cascade") {
			fail(p, "CASCADE is not supported, drop the tables that reference it first")
		}
		parseKeyword(p, "restrict")
		return stmt
	case parseKeyword(p, "vacuum"):
		parseKeyword(p, "full")
		return &QLVacuum{}
	case parseKeyword(p, "explain"):
		analyze := parseKeyword(p, "analyze")
		if !analyze && parseKeyword(p, "(") {
			analyze = parseKeyword(p, "analyze")
			expect(p, ")", "expected ) after EXPLAIN options, only ANALYZE is supported")
		}
		stmt := parseStatement(p)
		if _, nested := stmt.(*QLExplain); nested {
			fail(p, "EXPLAIN inside EXPLAIN")
		}
		return &QLExplain{Analyze: analyze, Stmt: stmt}
	case parseKeyword(p, "begin"), parseKeyword(p, "start", "transaction"):
		parseKeyword(p, "transaction")
		parseKeyword(p, "work")
		return &QLBegin{}
	case parseKeyword(p, "commit"), parseKeyword(p, "end"):
		parseKeyword(p, "transaction")
		parseKeyword(p, "work")
		return &QLCommit{}
	case parseKeyword(p, "rollback"), parseKeyword(p, "abort"):
		parseKeyword(p, "transaction")
		parseKeyword(p, "work")
		return &QLRollback{}
	case parseKeyword(p, "set"):
		stmt := &QLSet{Name: parseSettingName(p)}
		if !parseKeyword(p, "=") {
			expect(p, "to", "expected = or TO")
		}
		stmt.Value = parseSettingValue(p)
		return stmt
	case parseKeyword(p, "show"):
		return &QLShow{Name: parseSettingName(p)}
	}
	fail(p, "unknown statement")
	return nil
}

// test или 'feature-1' (с дефисом без кавычек это был бы минус)
func parseBranchName(p *Parser) string {
	if name, ok := parseString(p); ok {
		return string(name)
	}
	return mustIdent(p)
}

// gitdb.keep_commits, имя с точкой как у своих настроек в postgres
func parseSettingName(p *Parser) string {
	name := mustIdent(p)
	for parseKeyword(p, ".") {
		name += "." + mustIdent(p)
	}
	return name
}

// 100, 'all', all, default
func parseSettingValue(p *Parser) string {
	if num, ok := parseNumber(p); ok {
		return strconv.FormatInt(num, 10)
	}
	if str, ok := parseString(p); ok {
		return string(str)
	}
	for _, word := range []string{"all", "default"} {
		if parseKeyword(p, word) {
			return word
		}
	}
	return mustIdent(p)
}

// лексика, отдельного токенайзера нет, читаем прямо из строки

// пробелы и комменты -- до конца строки
func skipSpace(p *Parser) {
	for p.pos < len(p.input) {
		switch {
		case strings.IndexByte(" \t\r\n", p.input[p.pos]) >= 0:
			p.pos++
		case p.pos+1 < len(p.input) && p.input[p.pos] == '-' && p.input[p.pos+1] == '-':
			for p.pos < len(p.input) && p.input[p.pos] != '\n' {
				p.pos++
			}
		default:
			return
		}
	}
}

func isNameStart(ch byte) bool {
	return ch == '_' || ('a' <= ch && ch <= 'z') || ('A' <= ch && ch <= 'Z')
}

func isNameChar(ch byte) bool {
	return isNameStart(ch) || ('0' <= ch && ch <= '9') || ch == '$'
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

// эти слова нельзя использовать как имена без кавычек
var reserved = []string{
	"all", "and", "as", "asc", "by", "create", "delete", "desc", "do", "false",
	"from", "index", "insert", "into", "limit", "not", "null", "offset", "on",
	"or", "order", "primary", "select", "set", "table", "true", "update",
	"values", "where", "conflict", "begin", "commit", "rollback",
	"join", "inner", "left", "right", "full", "outer", "cross", "group", "having",
	"like", "ilike", "unique", "references", "foreign", "constraint", "distinct",
}

// следующий символ ch, ничего не съедая
func peek(p *Parser, ch byte) bool {
	skipSpace(p)
	return p.pos < len(p.input) && p.input[p.pos] == ch
}

// имя как в postgres, без кавычек приводится к нижнему регистру (Users это users),
// в "двойных кавычках" остается как есть и может быть хоть зарезервированным словом
func parseIdent(p *Parser) (string, bool) {
	skipSpace(p)
	if p.pos < len(p.input) && p.input[p.pos] == '"' {
		var out []byte
		for i := p.pos + 1; i < len(p.input); i++ {
			if p.input[i] != '"' {
				out = append(out, p.input[i])
				continue
			}
			if i+1 < len(p.input) && p.input[i+1] == '"' { // "" внутри это одна кавычка
				out = append(out, '"')
				i++
				continue
			}
			if len(out) == 0 {
				fail(p, "empty quoted identifier")
			}
			p.pos = i + 1
			return string(out), true
		}
		fail(p, "unterminated quoted identifier")
	}
	end := p.pos
	if end >= len(p.input) || !isNameStart(p.input[end]) {
		return "", false
	}
	for end < len(p.input) && isNameChar(p.input[end]) {
		end++
	}
	name := strings.ToLower(string(p.input[p.pos:end]))
	if slices.Contains(reserved, name) {
		return "", false
	}
	p.pos = end
	return name, true
}

func mustIdent(p *Parser) string {
	name, ok := parseIdent(p)
	if !ok {
		fail(p, "expected a name")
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
		fail(p, "integer out of range")
	}
	p.pos = end
	return num, true
}

func mustNumber(p *Parser) int64 {
	num, ok := parseNumber(p)
	if !ok {
		fail(p, "expected a number")
	}
	return num
}

// строки только в 'одинарных', кавычка внутри пишется двумя одинарными подряд как в postgres
// бэкслеш это просто бэкслеш
func parseString(p *Parser) ([]byte, bool) {
	skipSpace(p)
	if p.pos >= len(p.input) || p.input[p.pos] != '\'' {
		return nil, false
	}
	out := []byte{}
	for i := p.pos + 1; i < len(p.input); i++ {
		if p.input[i] != '\'' {
			out = append(out, p.input[i])
			continue
		}
		if i+1 < len(p.input) && p.input[i+1] == '\'' {
			out = append(out, '\'')
			i++
			continue
		}
		p.pos = i + 1
		return out, true
	}
	fail(p, "unterminated quoted string")
	return nil, false
}

// (a, b, c)
func parseIdentList(p *Parser) []string {
	expect(p, "(", "expected (")
	names := []string{mustIdent(p)}
	for parseKeyword(p, ",") {
		names = append(names, mustIdent(p))
	}
	expect(p, ")", "expected )")
	return names
}

// Выражения, от слабого приоритета к сильному, как в postgres
//
//	or < and < not < сравнения < || < + - < * / % < унарный минус < атом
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

func parseExpr(p *Parser) QLNode {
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
	left := parseConcat(p)
	// a NOT LIKE b это просто NOT (a LIKE b)
	for _, like := range []struct {
		words []string
		code  uint32
		not   bool
	}{
		{[]string{"like"}, QL_LIKE, false}, {[]string{"not", "like"}, QL_LIKE, true},
		{[]string{"ilike"}, QL_ILIKE, false}, {[]string{"not", "ilike"}, QL_ILIKE, true},
	} {
		if parseKeyword(p, like.words...) {
			node := binop(like.code, left, parseConcat(p))
			if like.not {
				node = QLNode{Value: table.Value{Type: QL_NOT}, Kids: []QLNode{node}}
			}
			return node
		}
	}
	ops := []string{">=", "<=", "!=", "<>", "=", "<", ">"}
	codes := []uint32{QL_CMP_GE, QL_CMP_LE, QL_CMP_NE, QL_CMP_NE, QL_CMP_EQ, QL_CMP_LT, QL_CMP_GT}
	for i, op := range ops {
		if parseKeyword(p, op) {
			return binop(codes[i], left, parseConcat(p))
		}
	}
	return left
}

func parseConcat(p *Parser) QLNode {
	return parseBinopChain(p, parseAdd, []string{"||"}, []uint32{QL_CONCAT})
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
	parseKeyword(p, "+") // унарный плюс ничего не делает
	return parseAtom(p)
}

// (выражение), (кортеж, из, нескольких), число, строка, true/false, колонка или таблица.колонка
func parseAtom(p *Parser) QLNode {
	if parseKeyword(p, "(") {
		first := parseExpr(p)
		if !parseKeyword(p, ",") {
			expect(p, ")", "expected )")
			return first
		}
		tuple := QLNode{Value: table.Value{Type: QL_TUP}, Kids: []QLNode{first, parseExpr(p)}}
		for parseKeyword(p, ",") {
			tuple.Kids = append(tuple.Kids, parseExpr(p))
		}
		expect(p, ")", "expected )")
		return tuple
	}
	if num, ok := parseNumber(p); ok {
		return QLNode{Value: table.Value{Type: QL_I64, I64: num}}
	}
	if str, ok := parseString(p); ok {
		return QLNode{Value: table.Value{Type: QL_STR, Str: str}}
	}
	// булевых в таблицах нет, true это 1 а false это 0
	if parseKeyword(p, "true") {
		return QLNode{Value: table.Value{Type: QL_I64, I64: 1}}
	}
	if parseKeyword(p, "false") {
		return QLNode{Value: table.Value{Type: QL_I64, I64: 0}}
	}
	if parseKeyword(p, "null") {
		fail(p, "NULL is not supported")
	}
	if name, ok := parseIdent(p); ok {
		if peek(p, '(') {
			return parseCall(p, name)
		}
		if parseKeyword(p, ".") {
			name += "." + mustIdent(p)
		}
		return QLNode{Value: table.Value{Type: QL_SYM, Str: []byte(name)}}
	}
	fail(p, "expected an expression")
	return QLNode{}
}

// Операторы

// CREATE TABLE t (
//
//	id bigint PRIMARY KEY,
//	name text NOT NULL UNIQUE,
//	user_id bigint REFERENCES users,           -- внешний ключ на pk users
//	PRIMARY KEY (a, b),                         -- или так, отдельной строкой
//	UNIQUE (a, b),
//	FOREIGN KEY (x) REFERENCES t (id)
//
// )
//
// pk переставляем в начало, таблица хранит его первыми колонками
// UNIQUE становится вторичным индексом с флажком, под внешний ключ индекс добавит сама таблица
func parseCreateTable(p *Parser) *QLCreateTable {
	stmt := &QLCreateTable{}
	def := &stmt.Def
	def.Name = mustIdent(p)
	expect(p, "(", "expected (")
	var cols []string
	var types []uint32
	var pkey []string
	var uniques [][]string
	setPkey := func(names []string) {
		if pkey != nil {
			fail(p, "multiple primary keys are not allowed")
		}
		pkey = names
	}
	skipConstraintName := func() {
		if parseKeyword(p, "constraint") {
			mustIdent(p) // имя ограничения не храним, имена генерим сами как postgres
		}
	}
	for {
		skipConstraintName()
		switch {
		case parseKeyword(p, "primary", "key"):
			setPkey(parseIdentList(p))
		case parseKeyword(p, "unique"):
			uniques = append(uniques, parseIdentList(p))
		case parseKeyword(p, "foreign", "key"):
			fkCols := parseIdentList(p)
			expect(p, "references", "expected REFERENCES")
			def.ForeignKeys = append(def.ForeignKeys, parseReferences(p, fkCols))
		default:
			name := mustIdent(p)
			cols = append(cols, name)
			types = append(types, parseType(p))
			for more := true; more; {
				skipConstraintName()
				switch {
				case parseKeyword(p, "primary", "key"):
					setPkey([]string{name})
				case parseKeyword(p, "not", "null"):
					// и так все not null, NULL у нас нет
				case parseKeyword(p, "unique"):
					uniques = append(uniques, []string{name})
				case parseKeyword(p, "references"):
					def.ForeignKeys = append(def.ForeignKeys, parseReferences(p, []string{name}))
				default:
					more = false
				}
			}
		}
		if parseKeyword(p, ")") {
			break
		}
		expect(p, ",", "expected , or )")
	}
	if pkey == nil {
		fail(p, "a primary key is required")
	}
	for i, col := range pkey {
		j := slices.Index(cols, col)
		if j < 0 {
			fail(p, "column %q named in key does not exist", col)
		}
		cols[i], cols[j] = cols[j], cols[i]
		types[i], types[j] = types[j], types[i]
	}
	def.Cols, def.Types = cols, types
	def.Indexes = [][]string{pkey}
	for _, unique := range uniques {
		if !slices.Equal(unique, pkey) { // UNIQUE на pk ничего не добавляет
			def.Indexes = append(def.Indexes, unique)
		}
	}
	if len(def.Indexes) > 1 {
		def.UniqueCols = make([]int, len(def.Indexes))
		for i := 1; i < len(def.Indexes); i++ {
			def.UniqueCols[i] = len(def.Indexes[i])
		}
	}
	return stmt
}

// REFERENCES t [(cols)] [ON DELETE RESTRICT | NO ACTION]
// CASCADE и SET NULL не умеем, первому нужна цепочка удалений, второму NULL
func parseReferences(p *Parser, cols []string) table.ForeignKey {
	fk := table.ForeignKey{Cols: cols, Table: mustIdent(p)}
	if peek(p, '(') {
		fk.RefCols = parseIdentList(p)
	}
	for parseKeyword(p, "on") {
		if !parseKeyword(p, "delete") && !parseKeyword(p, "update") {
			fail(p, "expected DELETE or UPDATE")
		}
		if !parseKeyword(p, "restrict") && !parseKeyword(p, "no", "action") {
			fail(p, "only RESTRICT and NO ACTION are supported for foreign keys")
		}
	}
	return fk
}

// у нас всего два типа, все целые это int64, все строки это bytes
func parseType(p *Parser) uint32 {
	switch {
	case parseKeyword(p, "bigint"), parseKeyword(p, "integer"), parseKeyword(p, "int"),
		parseKeyword(p, "smallint"), parseKeyword(p, "int8"), parseKeyword(p, "int4"), parseKeyword(p, "int2"):
		return table.TYPE_INT64
	case parseKeyword(p, "text"), parseKeyword(p, "bytea"):
		return table.TYPE_BYTES
	case parseKeyword(p, "varchar"), parseKeyword(p, "character", "varying"), parseKeyword(p, "char"):
		if parseKeyword(p, "(") { // длину съедаем и забиваем на нее
			mustNumber(p)
			expect(p, ")", "expected )")
		}
		return table.TYPE_BYTES
	}
	fail(p, "unknown type")
	return 0
}

// CREATE INDEX [имя] ON t (cols), имя можно но мы его не храним
func parseCreateIndex(p *Parser) *QLCreateIndex {
	if !parseKeyword(p, "on") {
		mustIdent(p)
		expect(p, "on", "expected ON")
	}
	stmt := &QLCreateIndex{Table: mustIdent(p)}
	stmt.Cols = parseIdentList(p)
	return stmt
}

func parseSelect(p *Parser) *QLSelect {
	stmt := &QLSelect{Offset: 0, Limit: math.MaxInt64}
	parseSelectItem(p, stmt)
	for parseKeyword(p, ",") {
		parseSelectItem(p, stmt)
	}
	if parseKeyword(p, "from") {
		parseFrom(p, stmt)
	}
	if parseKeyword(p, "where") {
		stmt.Where = parseExpr(p)
	}
	if parseKeyword(p, "group", "by") {
		stmt.GroupBy = []QLNode{parseExpr(p)}
		for parseKeyword(p, ",") {
			stmt.GroupBy = append(stmt.GroupBy, parseExpr(p))
		}
	}
	if parseKeyword(p, "having") {
		stmt.Having = parseExpr(p)
	}
	if parseKeyword(p, "order", "by") {
		for {
			item := QLOrder{Expr: parseExpr(p)}
			if parseKeyword(p, "desc") {
				item.Desc = true
			} else {
				parseKeyword(p, "asc")
			}
			stmt.OrderBy = append(stmt.OrderBy, item)
			if !parseKeyword(p, ",") {
				break
			}
		}
	}
	parseLimitOffset(p, stmt)
	return stmt
}

// FROM a [AS] x JOIN b y ON ... , c CROSS JOIN d
// LEFT/RIGHT/FULL сразу нафиг, для строки без пары нужен NULL
func parseFrom(p *Parser, stmt *QLSelect) {
	stmt.From = []QLFrom{parseFromItem(p)}
	for {
		switch {
		case parseKeyword(p, ","), parseKeyword(p, "cross", "join"):
			stmt.From = append(stmt.From, parseFromItem(p))
		case parseKeyword(p, "join"), parseKeyword(p, "inner", "join"):
			item := parseFromItem(p)
			expect(p, "on", "expected ON")
			item.On = parseExpr(p)
			stmt.From = append(stmt.From, item)
		case parseKeyword(p, "left"), parseKeyword(p, "right"), parseKeyword(p, "full"):
			fail(p, "outer joins need NULL, and NULL is not supported")
		default:
			return
		}
	}
}

// аргументы после открывающей скобки до закрывающей, только числа и строки
func parseCallArgs(p *Parser) []table.Value {
	var args []table.Value
	for !parseKeyword(p, ")") {
		if len(args) > 0 {
			expect(p, ",", "expected , or )")
		}
		if num, ok := parseNumber(p); ok {
			args = append(args, table.Value{Type: table.TYPE_INT64, I64: num})
		} else if str, ok := parseString(p); ok {
			args = append(args, table.Value{Type: table.TYPE_BYTES, Str: str})
		} else {
			fail(p, "function arguments can only be numbers and strings")
		}
	}
	return args
}

func parseFromItem(p *Parser) QLFrom {
	item := QLFrom{Table: mustIdent(p)}
	item.Alias = item.Table
	if parseKeyword(p, "(") {
		item.Call = true
		item.Args = parseCallArgs(p)
	}
	if !item.Call && parseKeyword(p, "as", "of") {
		item.AsOf = &QLAsOf{}
		if num, ok := parseNumber(p); ok {
			item.AsOf.Commit = num
		} else if hash, ok := parseString(p); ok {
			item.AsOf.Hash = string(hash)
		} else {
			fail(p, "expected a commit id or hash after AS OF")
		}
	}
	if parseKeyword(p, "as") {
		item.Alias = mustIdent(p)
	} else if alias, ok := parseIdent(p); ok {
		item.Alias = alias
	}
	return item
}

// count(*), sum(x), max(a + b)
func parseCall(p *Parser, name string) QLNode {
	expect(p, "(", "expected (")
	call := QLNode{Value: table.Value{Type: QL_CALL, Str: []byte(name)}}
	switch {
	case parseKeyword(p, "*"):
		call.Kids = []QLNode{{Value: table.Value{Type: QL_STAR}}}
	case parseKeyword(p, "distinct"):
		fail(p, "DISTINCT in aggregates is not supported")
	case !peek(p, ')'):
		call.Kids = []QLNode{parseExpr(p)}
		for parseKeyword(p, ",") {
			call.Kids = append(call.Kids, parseExpr(p))
		}
	}
	expect(p, ")", "expected )")
	return call
}

// имя колонки результата как в postgres
//   - AS name или просто name после выражения
//   - иначе имя колонки если это колонка, имя функции если это вызов
//   - иначе ?column?
func parseSelectItem(p *Parser, stmt *QLSelect) {
	if parseKeyword(p, "*") {
		stmt.Names = append(stmt.Names, "*")
		stmt.Output = append(stmt.Output, QLNode{Value: table.Value{Type: QL_STAR}})
		return
	}
	// u.* все колонки одной таблицы
	saved := p.pos
	if alias, ok := parseIdent(p); ok && parseKeyword(p, ".") && parseKeyword(p, "*") {
		stmt.Names = append(stmt.Names, "*")
		stmt.Output = append(stmt.Output, QLNode{Value: table.Value{Type: QL_STAR, Str: []byte(alias)}})
		return
	}
	p.pos = saved

	expr := parseExpr(p)
	name := "?column?"
	switch expr.Type {
	case QL_SYM:
		name = columnName(string(expr.Str))
	case QL_CALL:
		name = string(expr.Str)
	}
	if parseKeyword(p, "as") {
		name = mustIdent(p)
	} else if alias, ok := parseIdent(p); ok {
		name = alias
	}
	stmt.Names = append(stmt.Names, name)
	stmt.Output = append(stmt.Output, expr)
}

// users.name -> name
func columnName(name string) string {
	if dot := strings.LastIndexByte(name, '.'); dot >= 0 {
		return name[dot+1:]
	}
	return name
}

// LIMIT и OFFSET в любом порядке
func parseLimitOffset(p *Parser, stmt *QLSelect) {
	for {
		switch {
		case parseKeyword(p, "limit"):
			if !parseKeyword(p, "all") {
				stmt.Limit = mustNumber(p)
			}
		case parseKeyword(p, "offset"):
			stmt.Offset = mustNumber(p)
			parseKeyword(p, "rows")
		default:
			return
		}
	}
}

func parseInsert(p *Parser) *QLInsert {
	stmt := &QLInsert{Table: mustIdent(p)}
	if peek(p, '(') {
		stmt.Names = parseIdentList(p)
	}
	expect(p, "values", "expected VALUES")
	for {
		expect(p, "(", "expected (")
		row := []QLNode{parseExpr(p)}
		for parseKeyword(p, ",") {
			row = append(row, parseExpr(p))
		}
		expect(p, ")", "expected )")
		if stmt.Names != nil && len(row) != len(stmt.Names) {
			fail(p, "VALUES lists must match the column list")
		}
		stmt.Values = append(stmt.Values, row)
		if !parseKeyword(p, ",") {
			break
		}
	}
	if parseKeyword(p, "on", "conflict") {
		if peek(p, '(') {
			stmt.ConflictCols = parseIdentList(p)
		}
		expect(p, "do", "expected DO")
		switch {
		case parseKeyword(p, "nothing"):
			stmt.OnConflict = CONFLICT_NOTHING
		case parseKeyword(p, "update", "set"):
			if stmt.ConflictCols == nil {
				fail(p, "ON CONFLICT DO UPDATE requires a conflict target, like ON CONFLICT (id)")
			}
			stmt.OnConflict = CONFLICT_UPDATE
			stmt.SetNames, stmt.SetValues = parseSetList(p)
		default:
			fail(p, "expected NOTHING or UPDATE")
		}
	}
	return stmt
}

// a = expr, b = expr
func parseSetList(p *Parser) ([]string, []QLNode) {
	var names []string
	var values []QLNode
	for {
		names = append(names, mustIdent(p))
		expect(p, "=", "expected =")
		values = append(values, parseExpr(p))
		if !parseKeyword(p, ",") {
			return names, values
		}
	}
}

func parseUpdate(p *Parser) *QLUpdate {
	stmt := &QLUpdate{Table: mustIdent(p)}
	expect(p, "set", "expected SET")
	stmt.Names, stmt.Values = parseSetList(p)
	if parseKeyword(p, "where") {
		stmt.Where = parseExpr(p)
	}
	return stmt
}

func parseDelete(p *Parser) *QLDelete {
	stmt := &QLDelete{Table: mustIdent(p)}
	if parseKeyword(p, "where") {
		stmt.Where = parseExpr(p)
	}
	return stmt
}

// SplitStatements режет текст по ; но не внутри 'строк', "имен" и -- комментов
// rest это недописанный хвост
func SplitStatements(text string) (stmts []string, rest string) {
	start := 0
	var quote byte
	for i := 0; i < len(text); i++ {
		ch := text[i]
		switch {
		case quote != 0:
			if ch == quote {
				quote = 0 // '' внутри строки это две кавычки подряд, закрылась и открылась, сработает само
			}
		case ch == '\'' || ch == '"':
			quote = ch
		case ch == '-' && i+1 < len(text) && text[i+1] == '-':
			for i < len(text) && text[i] != '\n' {
				i++
			}
		case ch == ';':
			if sql := text[start : i+1]; strings.Trim(sql, " \t\r\n;") != "" {
				stmts = append(stmts, sql)
			}
			start = i + 1
		}
	}
	rest = text[start:]
	if strings.TrimSpace(rest) == "" {
		rest = ""
	}
	return stmts, rest
}

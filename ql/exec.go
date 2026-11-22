package ql

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"

	"GitDB/btree"
	"GitDB/table"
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
		if val := ctx.env.Get(string(node.Str)); val != nil {
			ctx.out = *val
		} else {
			evalErr(ctx, "unknown column: %s", node.Str)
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
	case QL_CMP_GE, QL_CMP_GT, QL_CMP_LT, QL_CMP_LE, QL_CMP_EQ, QL_CMP_NE:
		evalCmp(ctx, node)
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

// строки можно складывать (склейка), остальное только с числами
func evalArith(ctx *evalContext, node QLNode) {
	eval(ctx, node.Kids[0])
	left := ctx.out
	eval(ctx, node.Kids[1])
	right := ctx.out
	if ctx.err != nil {
		return
	}
	if left.Type == table.TYPE_BYTES && right.Type == table.TYPE_BYTES && node.Type == QL_ADD {
		joined := append(append([]byte{}, left.Str...), right.Str...)
		ctx.out = table.Value{Type: table.TYPE_BYTES, Str: joined}
		return
	}
	if left.Type != table.TYPE_INT64 || right.Type != table.TYPE_INT64 {
		evalErr(ctx, "arithmetic type error")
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

// INDEX BY -> Scanner
// a > 1 and a < 5 это прям Key1 Cmp1 Key2 Cmp2
// если сравнение одно, вторую границу додумываем
//   - нет INDEX BY вообще, вся таблица (пустой ключ это минус/плюс бесконечность)
//   - a = 2, это a >= 2 и a <= 2 (неполный ключ, так что все (2, *))
//   - a > 1, это a > 1 и до конца
func scanInit(req *QLScan, sc *table.Scanner) (err error) {
	if sc.Key1, sc.Cmp1, err = evalScanKey(req.Key1); err != nil {
		return err
	}
	if sc.Key2, sc.Cmp2, err = evalScanKey(req.Key2); err != nil {
		return err
	}
	switch {
	case req.Key1.Type == 0 && req.Key2.Type == 0:
		sc.Cmp1, sc.Cmp2 = btree.CMP_GE, btree.CMP_LE
	case req.Key1.Type == QL_CMP_EQ && req.Key2.Type == 0:
		sc.Key2 = sc.Key1
		sc.Cmp1, sc.Cmp2 = btree.CMP_GE, btree.CMP_LE
	case req.Key1.Type != 0 && req.Key2.Type == 0:
		// Key2 пустой, а пустой ключ с <= это плюс бесконечность, с >= минус
		if sc.Cmp1 > 0 {
			sc.Cmp2 = btree.CMP_LE
		} else {
			sc.Cmp2 = btree.CMP_GE
		}
	case req.Key1.Type == QL_CMP_EQ || req.Key2.Type == QL_CMP_EQ:
		return fmt.Errorf("bad `INDEX BY`: `=` cannot be part of a range")
	}
	return nil
}

// a = 1 или (a, b) > (1, 2), слева колонки справа значения
func evalScanKey(node QLNode) (table.Record, int, error) {
	if node.Type == 0 {
		return table.Record{}, 0, nil
	}
	cmpCode := map[uint32]int{
		QL_CMP_GE: btree.CMP_GE, QL_CMP_GT: btree.CMP_GT, QL_CMP_LT: btree.CMP_LT,
		QL_CMP_LE: btree.CMP_LE, QL_CMP_EQ: btree.CMP_GE,
	}[node.Type]
	if cmpCode == 0 {
		return table.Record{}, 0, fmt.Errorf("bad `INDEX BY`: expect a comparison")
	}
	cols, vals := []QLNode{node.Kids[0]}, []QLNode{node.Kids[1]}
	if cols[0].Type == QL_TUP {
		cols = cols[0].Kids
	}
	if vals[0].Type == QL_TUP {
		vals = vals[0].Kids
	}
	if len(cols) != len(vals) {
		return table.Record{}, 0, fmt.Errorf("bad `INDEX BY`: columns and values mismatch")
	}
	var rec table.Record
	for i, col := range cols {
		if col.Type != QL_SYM {
			return table.Record{}, 0, fmt.Errorf("bad `INDEX BY`: expect a column name")
		}
		ctx := evalContext{}
		eval(&ctx, vals[i])
		if ctx.err != nil {
			return table.Record{}, 0, ctx.err
		}
		rec.Cols = append(rec.Cols, string(col.Str))
		rec.Vals = append(rec.Vals, ctx.out)
	}
	return rec, cmpCode, nil
}

// Итераторы результата, select это цепочка
//   scan (диапазон + filter + limit) -> select (считает выходные колонки)
// строки отдаются по одной, весь результат в памяти не копится

type RecordIter interface {
	Valid() bool
	Next()
	Deref(*table.Record) error
}

type selectIter struct {
	input RecordIter
	names []string
	exprs []QLNode
}

func (iter *selectIter) Valid() bool {
	return iter.input.Valid()
}

func (iter *selectIter) Next() {
	iter.input.Next()
}

// * разворачивается во все колонки, остальное считается по строке
func (iter *selectIter) Deref(rec *table.Record) error {
	if err := iter.input.Deref(rec); err != nil {
		return err
	}
	var names []string
	var vals []table.Value
	for i, expr := range iter.exprs {
		if expr.Type == QL_STAR {
			names = append(names, rec.Cols...)
			vals = append(vals, rec.Vals...)
			continue
		}
		out, err := evalAll(*rec, []QLNode{expr})
		if err != nil {
			return err
		}
		names = append(names, iter.names[i])
		vals = append(vals, out[0])
	}
	*rec = table.Record{Cols: names, Vals: vals}
	return nil
}

// идет по Scanner, пропускает то что не прошло FILTER и то что отрезал OFFSET,
// останавливается на LIMIT
type scanIter struct {
	req    *QLScan
	sc     table.Scanner
	passed int64 // сколько строк прошло фильтр, включая текущую
	end    bool
	rec    table.Record
	err    error
}

func scan(req *QLScan, tx *table.DBTX) (*scanIter, error) {
	iter := &scanIter{req: req}
	if err := scanInit(req, &iter.sc); err != nil {
		return nil, err
	}
	if err := tx.Scan(req.Table, &iter.sc); err != nil {
		return nil, err
	}
	iter.feed()
	return iter, nil
}

// крутим Scanner пока не найдем строку которую можно отдать
func (iter *scanIter) feed() {
	for {
		if iter.passed >= iter.req.Offset && iter.passed-iter.req.Offset >= iter.req.Limit {
			iter.end = true
			return
		}
		if !iter.sc.Valid() {
			iter.end = true
			return
		}
		if iter.err = iter.sc.Deref(&iter.rec); iter.err != nil {
			return // ошибку отдаст Deref
		}
		if iter.req.Filter.Type != 0 {
			ctx := evalContext{env: iter.rec}
			eval(&ctx, iter.req.Filter)
			if iter.err = ctx.err; iter.err != nil {
				return
			}
			if ctx.out.Type != table.TYPE_INT64 {
				iter.err = fmt.Errorf("filter is not a boolean")
				return
			}
			if ctx.out.I64 == 0 {
				iter.sc.Next()
				continue
			}
		}
		iter.passed++
		if iter.passed <= iter.req.Offset {
			iter.sc.Next()
			continue
		}
		return
	}
}

func (iter *scanIter) Valid() bool {
	return !iter.end
}

func (iter *scanIter) Next() {
	if iter.err != nil {
		iter.end = true
		return
	}
	iter.sc.Next()
	iter.feed()
}

func (iter *scanIter) Deref(rec *table.Record) error {
	if iter.err != nil {
		return iter.err
	}
	*rec = iter.rec
	return nil
}

// Выполнение операторов

func execSelect(req *QLSelect, tx *table.DBTX) (RecordIter, error) {
	input, err := scan(&req.QLScan, tx)
	if err != nil {
		return nil, err
	}
	return &selectIter{input: input, names: req.Names, exprs: req.Output}, nil
}

func execCreateTable(req *QLCreateTable, tx *table.DBTX) error {
	return tx.TableNew(&req.Def)
}

func execInsert(req *QLInsert, tx *table.DBTX) (int, error) {
	added := 0
	for _, row := range req.Values {
		vals, err := evalAll(table.Record{}, row)
		if err != nil {
			return 0, err
		}
		ok, err := tx.Set(req.Table, table.Record{Cols: req.Names, Vals: vals}, req.Mode)
		if err != nil {
			return 0, err
		}
		if ok {
			added++
		}
	}
	return added, nil
}

// сначала собираем все строки, потом меняем
// если менять прямо во время скана, можно наступить на только что измененную строку
// (например update по индексу age с age = age + 1 будет крутиться вечно)
func collect(req *QLScan, tx *table.DBTX) ([]table.Record, error) {
	iter, err := scan(req, tx)
	if err != nil {
		return nil, err
	}
	var rows []table.Record
	for ; iter.Valid(); iter.Next() {
		var rec table.Record
		if err := iter.Deref(&rec); err != nil {
			return nil, err
		}
		rows = append(rows, rec)
	}
	return rows, nil
}

// pk менять нельзя, это была бы уже другая строка (delete + insert)
func execUpdate(req *QLUpdate, tx *table.DBTX) (int, error) {
	tdef := table.GetTableDef(tx, req.Table)
	if tdef == nil {
		return 0, fmt.Errorf("table not found: %s", req.Table)
	}
	for _, name := range req.Names {
		if slices.Contains(tdef.Indexes[0], name) {
			return 0, fmt.Errorf("cannot update the primary key column: %s", name)
		}
	}
	rows, err := collect(&req.QLScan, tx)
	if err != nil {
		return 0, err
	}
	updated := 0
	for _, row := range rows {
		vals, err := evalAll(row, req.Values)
		if err != nil {
			return 0, err
		}
		newRow := table.Record{Cols: row.Cols, Vals: slices.Clone(row.Vals)}
		for i, name := range req.Names {
			idx := slices.Index(newRow.Cols, name)
			if idx < 0 {
				return 0, fmt.Errorf("unknown column: %s", name)
			}
			newRow.Vals[idx] = vals[i]
		}
		ok, err := tx.Update(req.Table, newRow)
		if err != nil {
			return 0, err
		}
		if ok {
			updated++
		}
	}
	return updated, nil
}

func execDelete(req *QLDelete, tx *table.DBTX) (int, error) {
	tdef := table.GetTableDef(tx, req.Table)
	if tdef == nil {
		return 0, fmt.Errorf("table not found: %s", req.Table)
	}
	rows, err := collect(&req.QLScan, tx)
	if err != nil {
		return 0, err
	}
	deleted := 0
	for _, row := range rows {
		pk := table.Record{Cols: row.Cols[:tdef.PKeys()], Vals: row.Vals[:tdef.PKeys()]}
		ok, err := tx.Delete(req.Table, pk)
		if err != nil {
			return 0, err
		}
		if ok {
			deleted++
		}
	}
	return deleted, nil
}

type QLResult struct {
	Names    []string        // select, имена колонок
	Rows     [][]table.Value // select, строки
	Affected int             // insert update delete, сколько строк задело
}

// выполнить запрос внутри уже открытой транзакции
func ExecTX(tx *table.DBTX, sql string) (*QLResult, error) {
	stmt, err := ParseStmt(sql)
	if err != nil {
		return nil, err
	}
	res := &QLResult{}
	switch req := stmt.(type) {
	case *QLSelect:
		iter, err := execSelect(req, tx)
		if err != nil {
			return nil, err
		}
		for ; iter.Valid(); iter.Next() {
			var rec table.Record
			if err := iter.Deref(&rec); err != nil {
				return nil, err
			}
			res.Names = rec.Cols
			res.Rows = append(res.Rows, rec.Vals)
		}
		if res.Names == nil {
			res.Names = req.Names // пустой результат, имена хотя бы как в запросе
		}
	case *QLCreateTable:
		err = execCreateTable(req, tx)
	case *QLInsert:
		res.Affected, err = execInsert(req, tx)
	case *QLUpdate:
		res.Affected, err = execUpdate(req, tx)
	case *QLDelete:
		res.Affected, err = execDelete(req, tx)
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

// один запрос = одна транзакция, ошибка посередине откатывает все
// (insert на 10 строк где 7-я кривая не оставит первые 6)
func Exec(db *table.DB, sql string) (*QLResult, error) {
	var tx table.DBTX
	db.Begin(&tx)
	res, err := ExecTX(&tx, sql)
	if err != nil {
		db.Abort(&tx)
		return nil, err
	}
	if err := db.Commit(&tx); err != nil {
		return nil, err
	}
	return res, nil
}

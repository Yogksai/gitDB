package table

import (
	"errors"
	"fmt"
	"slices"

	"github.com/Yogksai/gitDB/btree"
	"github.com/Yogksai/gitDB/kv"
)

// Scanner range запрос
// Key1 Cmp1 это откуда стартуем, Key2 Cmp2 где остановиться
// например age >= 30 и age <= 40, или наоборот age <= 40 и age >= 30 тогда идем назад
// колонки обоих ключей должны быть началом какого то индекса (pk или вторичного), его и берем
// колонок может быть меньше чем в индексе, тогда остальные считаются бесконечностью
// ключи могут быть разной длины, например (a, b) > (1, 1) и a <= 2
type Scanner struct {
	Cmp1 int // btree.CMP_*
	Cmp2 int
	Key1 Record
	Key2 Record

	tx     *DBTX
	tdef   *TableDef
	index  int              // по какому индексу идем, 0 это pk
	iter   *kv.CombinedIter // свои изменения + снимок
	keyEnd []byte           // закодированный Key2
}

func (sc *Scanner) Valid() bool {
	if !sc.iter.Valid() {
		return false
	}
	key, _ := sc.iter.Deref()
	return btree.CmpOK(key, sc.Cmp2, sc.keyEnd)
}

func (sc *Scanner) Next() {
	assert(sc.Valid())
	sc.iter.Next() // направление итератор уже знает
}

// по pk строка лежит прямо тут
// по вторичному индексу у нас только ключ, из него достаем pk и идем за строкой еще раз
func (sc *Scanner) Deref(rec *Record) error {
	assert(sc.Valid())
	tdef := sc.tdef
	key, val := sc.iter.Deref()
	if sc.index == 0 {
		values := make([]Value, len(tdef.Cols))
		for i := range values {
			values[i].Type = tdef.Types[i]
		}
		decodeKey(key, values[:tdef.PKeys()])
		rest := decodeValues(val, values[tdef.PKeys():])
		assert(len(rest) == 0)
		rec.Cols = tdef.Cols
		rec.Vals = values
		return nil
	}

	assert(len(val) == 0)
	index := tdef.Indexes[sc.index]
	indexVals := make([]Value, len(index))
	for i, col := range index {
		indexVals[i].Type = tdef.Types[slices.Index(tdef.Cols, col)]
	}
	decodeKey(key, indexVals)
	pk := Record{}
	for _, col := range tdef.Indexes[0] {
		pk.Cols = append(pk.Cols, col)
		pk.Vals = append(pk.Vals, indexVals[slices.Index(index, col)])
	}
	ok, err := dbGet(sc.tx, tdef, &pk)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("index points to a missing row") // индекс разъехался с данными, пиздец
	}
	*rec = pk
	return nil
}

func (tx *DBTX) Scan(table string, req *Scanner) error {
	tdef := GetTableDef(tx, table)
	if tdef == nil {
		return fmt.Errorf("table not found: %s", table)
	}
	return dbScan(tx, tdef, req)
}

func dbScan(tx *DBTX, tdef *TableDef, req *Scanner) error {
	// направления должны смотреть друг на друга, иначе диапазон бесконечный
	forward := req.Cmp1 > 0 && req.Cmp2 < 0
	backward := req.Cmp1 < 0 && req.Cmp2 > 0
	if !forward && !backward {
		return errors.New("bad range")
	}
	// первый индекс, который начинается с колонок обоих ключей
	startsWith := func(index []string, cols []string) bool {
		return len(index) >= len(cols) && slices.Equal(index[:len(cols)], cols)
	}
	req.index = slices.IndexFunc(tdef.Indexes, func(index []string) bool {
		return startsWith(index, req.Key1.Cols) && startsWith(index, req.Key2.Cols)
	})
	if req.index < 0 {
		return errors.New("no index")
	}

	start, err := scanKeyValues(tdef, req.Key1)
	if err != nil {
		return err
	}
	end, err := scanKeyValues(tdef, req.Key2)
	if err != nil {
		return err
	}
	req.tx, req.tdef = tx, tdef
	prefix := tdef.Prefixes[req.index]
	keyStart := encodeKeyPartial(nil, prefix, start, req.Cmp1)
	req.keyEnd = encodeKeyPartial(nil, prefix, end, req.Cmp2)
	req.iter = tx.kv.Seek(keyStart, req.Cmp1, req.keyEnd, req.Cmp2)
	return nil
}

// колонки ключа уже совпали с индексом, осталось проверить типы
func scanKeyValues(tdef *TableDef, rec Record) ([]Value, error) {
	if len(rec.Cols) != len(rec.Vals) {
		return nil, errors.New("bad record: columns and values mismatch")
	}
	for i, col := range rec.Cols {
		if rec.Vals[i].Type != tdef.Types[slices.Index(tdef.Cols, col)] {
			return nil, fmt.Errorf("bad column type: %s", col)
		}
	}
	return rec.Vals, nil
}

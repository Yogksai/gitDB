package table

import (
	"errors"
	"fmt"

	"GitDB/btree"
)

// Scanner range запрос по primary key
// Key1 Cmp1 это откуда стартуем, Key2 Cmp2 где остановиться
// например id >= 3 и id <= 6, или наоборот id <= 6 и id >= 3 тогда идем назад
type Scanner struct {
	Cmp1 int // btree.CMP_*
	Cmp2 int
	Key1 Record
	Key2 Record

	db     *DB
	tdef   *TableDef
	iter   *btree.BIter
	keyEnd []byte // закодированный Key2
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
	if sc.Cmp1 > 0 {
		sc.iter.Next()
	} else {
		sc.iter.Prev()
	}
}

func (sc *Scanner) Deref(rec *Record) {
	assert(sc.Valid())
	tdef := sc.tdef
	key, val := sc.iter.Deref()
	values := make([]Value, len(tdef.Cols))
	for i := range values {
		values[i].Type = tdef.Types[i]
	}
	decodeKey(key, values[:tdef.PKeys])
	rest := decodeValues(val, values[tdef.PKeys:])
	assert(len(rest) == 0)
	rec.Cols = tdef.Cols
	rec.Vals = values
}

func (db *DB) Scan(table string, req *Scanner) error {
	tdef := getTableDef(db, table)
	if tdef == nil {
		return fmt.Errorf("table not found: %s", table)
	}
	return dbScan(db, tdef, req)
}

func dbScan(db *DB, tdef *TableDef, req *Scanner) error {
	// направления должны смотреть друг на друга, иначе диапазон бесконечный
	forward := req.Cmp1 > 0 && req.Cmp2 < 0
	backward := req.Cmp1 < 0 && req.Cmp2 > 0
	if !forward && !backward {
		return errors.New("bad range")
	}
	start, err := checkRecord(tdef, req.Key1, tdef.PKeys)
	if err != nil {
		return err
	}
	end, err := checkRecord(tdef, req.Key2, tdef.PKeys)
	if err != nil {
		return err
	}
	req.db, req.tdef = db, tdef
	keyStart := encodeKey(nil, tdef.Prefix, start[:tdef.PKeys])
	req.keyEnd = encodeKey(nil, tdef.Prefix, end[:tdef.PKeys])
	req.iter = db.kv.Seek(keyStart, req.Cmp1)
	return nil
}

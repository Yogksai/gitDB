package kv

import "GitDB/btree"

// KVTX транзакция, пачка изменений которая пишется на диск целиком или никак
// с copy-on-write это почти бесплатно, все изменения это новое дерево,
// а старое живое пока мета не записана
// Begin запоминает мету, Commit пишет все одним updateFile, Abort возвращает старую мету в памяти
type KVTX struct {
	db   *KV
	meta []byte // состояние до транзакции, для отката
}

func (db *KV) Begin(tx *KVTX) {
	tx.db = db
	tx.meta = saveMeta(db)
}

func (db *KV) Commit(tx *KVTX) error {
	return updateOrRevert(tx.db, tx.meta)
}

// страницы которые насоздавали в транзакции просто выкидываем, на диск они не попали
func (db *KV) Abort(tx *KVTX) {
	revert(tx.db, tx.meta)
}

func (tx *KVTX) Get(key []byte) ([]byte, bool) {
	return tx.db.tree.Get(key)
}

func (tx *KVTX) Seek(key []byte, cmp int) *btree.BIter {
	return tx.db.tree.Seek(key, cmp)
}

func (tx *KVTX) Update(req *btree.UpdateReq) (bool, error) {
	if err := checkLimits(req.Key, req.Val); err != nil {
		return false, err
	}
	return tx.db.tree.Update(req), nil
}

func (tx *KVTX) Del(req *btree.DeleteReq) bool {
	return tx.db.tree.Del(req)
}

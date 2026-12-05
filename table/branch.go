package table

import (
	"errors"
	"fmt"

	"github.com/Yogksai/gitDB/btree"
	"github.com/Yogksai/gitDB/kv"
)

// Ветки, сами живут в kv (kv/branch.go), тут обертки и то что про таблицы
//
// у каждой ветки свое дерево, а в нем свои @table, @meta и gitdb_log
// поэтому история веток получается сама: хук коммита берет родителя из дерева текущей ветки,
// до точки ответвления лог общий, дальше у каждой свой. id коммитов общие на всю базу (версия kv),
// так что AS OF работает с коммитом любой ветки

func branchError(name string, err error) error {
	if errors.Is(err, kv.ErrNoBranch) {
		return fmt.Errorf("branch %q does not exist", name)
	}
	return err
}

func (db *DB) CreateBranch(name string) error {
	return db.kv.CreateBranch(name)
}

func (db *DB) DropBranch(name string) error {
	return branchError(name, db.kv.DropBranch(name))
}

// Checkout сделать ветку текущей
// если на той ветке DROP TABLE не довез мусор, довозим, как при Open
func (db *DB) Checkout(name string) error {
	if err := db.kv.Checkout(name); err != nil {
		return branchError(name, err)
	}
	return db.purgeDropped()
}

// Merge влить ветку в текущую, пока только fast-forward (kv/merge.go)
// после него дерево другое, недовезенный мусор DROP TABLE с той ветки довозим, как после checkout
// незакоммиченное ни в одной из двух веток быть не должно, как git на грязное дерево:
// fast-forward переносит закоммиченное, а подстановка корня перенесла бы и рабочую копию той ветки
func (db *DB) Merge(name string) (kv.MergeResult, error) {
	if !db.HasBranch(name) {
		return 0, branchError(name, kv.ErrNoBranch)
	}
	for _, branch := range []string{db.CurrentBranch(), name} {
		dirty, err := db.isDirty(branch)
		if err != nil {
			return 0, err
		}
		if dirty {
			return 0, fmt.Errorf("branch %q has uncommitted changes, CALL gitdb_commit('message') or CALL gitdb_restore() there first", branch)
		}
	}
	res, err := db.kv.MergeFF(name)
	if err != nil {
		return 0, branchError(name, err)
	}
	if res == kv.MERGE_FAST_FORWARD {
		err = db.purgeDropped()
	}
	return res, err
}

func (db *DB) CurrentBranch() string {
	return db.kv.CurrentBranch()
}

func (db *DB) HasBranch(name string) bool {
	for _, branch := range db.kv.Branches() {
		if branch.Name == name {
			return true
		}
	}
	return false
}

type BranchInfo struct {
	Name    string
	Current bool
	Head    int64 // последний коммит в gitdb_log этой ветки, 0 если пусто
	Fork    int64 // точка ответвления, 0 у исходной ветки
}

func (db *DB) Branches() ([]BranchInfo, error) {
	var list []BranchInfo
	for _, branch := range db.kv.Branches() {
		var tx DBTX
		if err := db.BeginBranch(&tx, branch.Name); err != nil {
			return nil, err
		}
		head, err := lastLogID(&tx)
		db.Abort(&tx)
		if err != nil {
			return nil, err
		}
		fork := int64(branch.Pin)
		if fork > 0 {
			fork-- // pin это версия коммита CREATE BRANCH, а разошлись после предыдущего
		}
		list = append(list, BranchInfo{Name: branch.Name, Current: branch.Current, Head: head, Fork: fork})
	}
	return list, nil
}

// BeginBranch транзакция только на чтение, голова ветки
func (db *DB) BeginBranch(tx *DBTX, name string) error {
	*tx = DBTX{db: db, tables: map[string]*TableDef{}}
	return branchError(name, db.kv.BeginBranch(&tx.kv, name))
}

// последний коммит в логе того дерева, которое видит транзакция
func lastLogID(tx *DBTX) (int64, error) {
	sc := Scanner{Cmp1: btree.CMP_LE, Cmp2: btree.CMP_GE} // с конца
	if err := dbScan(tx, TDEF_COMMIT, &sc); err != nil {
		return 0, err
	}
	if !sc.Valid() {
		return 0, nil
	}
	var rec Record
	if err := sc.Deref(&rec); err != nil {
		return 0, err
	}
	return rec.Get("id").I64, nil
}

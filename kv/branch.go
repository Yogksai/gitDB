package kv

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Yogksai/gitDB/btree"
)

// Ветки
//
// ветка это просто еще один корень, текущая лежит в tree.Root (мета), остальные в каталоге
// в каждый момент активна одна ветка на всю базу, как рабочая копия в git
// checkout подставляет другой корень, одна запись меты, атомарно
//
// главная проблема это free list. после ответвления обе ветки делят страницы:
//   - main освобождает общую страницу, а test на нее еще ссылается
//   - коммит в test освобождает общую страницу, а main ее еще держит
//
// решение то же что у снимков, ветка это вечный читатель, только от точки ответвления (pin):
// пока живы хотя бы две ветки, free list не отдает ничего освобожденного после самого старого pin
// почему хватает: страница освобожденная ДО точки ответвления к этому моменту уже ничья,
// общей она быть не может. опасны только освобожденные после, их и держим
//
// почему не голова ветки: main с головой 8 может ссылаться на общую страницу, которую test
// освободил в версии 7, проверка 8 < 7 не сработает и страницу отдадут
//
// ветка от ветки наследует pin родителя, если он есть: test2 от test делит страницы и с main,
// а их общая точка это pin test
//
// цена, все честно в README_beyond_book:
//   - пока живы две ветки, файл растет как с keep_commits = all от точки ответвления
//   - страницы которые были только у удаленной ветки утекают до VACUUM, COW их уже не освободит
//   - снимки удаленной ветки еще в окне, поэтому ее pin живет призраком (ghost), пока они не выпадут

type branchRef struct {
	root uint64
	pin  uint64
	snap uint64 // снимок последнего коммита ветки, 0 коммитов нет
}

type ghostPin struct {
	until uint64 // последняя версия когда ветка была жива, ее снимки не новее
	pin   uint64
}

var ErrNoBranch = errors.New("branch does not exist")
var ErrCheckoutBusy = errors.New("cannot switch branch while transactions are open, COMMIT or ROLLBACK them first")

func branchKey(name string) []byte {
	return append([]byte{CATALOG_BRANCH}, name...)
}

func ghostKey(until uint64) []byte {
	return append([]byte{CATALOG_GHOST}, snapKey(until)...)
}

// самая старая точка ответвления среди живых веток, 0 если ветка одна
func (db *KV) branchesPin() uint64 {
	if len(db.branches) == 0 {
		return 0
	}
	oldest := db.branchPin
	for _, ref := range db.branches {
		if ref.pin != 0 && (oldest == 0 || versionBefore(ref.pin, oldest)) {
			oldest = ref.pin
		}
	}
	return oldest
}

func checkBranchName(name string) error {
	// HEAD занят: так в gitdb_diff и gitdb_restore зовут последний коммит текущей ветки
	if name == "" || len(name) > 100 || strings.ContainsAny(name, " \t\n'\"\x00") || strings.EqualFold(name, "HEAD") {
		return fmt.Errorf("bad branch name %q", name)
	}
	return nil
}

func (db *KV) hasBranch(name string) bool {
	_, ok := db.branches[name]
	return ok || name == db.branch
}

// CreateBranch новая ветка от текущей, как она закоммичена сейчас
func (db *KV) CreateBranch(name string) error {
	if err := checkBranchName(name); err != nil {
		return err
	}
	db.mutex.Lock()
	defer db.mutex.Unlock()
	if db.hasBranch(name) {
		return fmt.Errorf("branch %q already exists", name)
	}
	// pin это версия самого коммита CREATE BRANCH: он освобождает только страницы каталога,
	// общие страницы данных освободят не раньше следующего, то есть строго после pin
	// (db.version тут не годится: на свежей базе это 0, а 0 значит "нет pin")
	pin := db.branchPin
	if pin == 0 {
		pin = db.version + 1
	}
	return db.catalogCommit(func() {
		db.putBranch(name, branchRef{root: db.tree.Root, pin: pin, snap: db.headSnap})
		db.forkBases(name)
	})
}

// DropBranch удалить не текущую ветку
// ее pin живет призраком, пока ее снимки в окне (см trimCatalog)
func (db *KV) DropBranch(name string) error {
	db.mutex.Lock()
	defer db.mutex.Unlock()
	if name == db.branch {
		return fmt.Errorf("cannot drop the current branch %q, switch to another one first", name)
	}
	ref, ok := db.branches[name]
	if !ok {
		return ErrNoBranch
	}
	return db.catalogCommit(func() {
		delete(db.branches, name)
		db.catalog.Delete(branchKey(name))
		db.dropBases(name)
		if ref.pin != 0 {
			db.ghosts = append(db.ghosts, ghostPin{until: db.version, pin: ref.pin})
			db.catalog.Insert(ghostKey(db.version), putU64s(ref.pin))
		}
	})
}

// Checkout сделать ветку текущей
// открытых транзакций быть не должно: писатель начал на одной ветке, а закоммитил бы в другую
func (db *KV) Checkout(name string) error {
	db.mutex.Lock()
	defer db.mutex.Unlock()
	if name == db.branch {
		return nil
	}
	target, ok := db.branches[name]
	if !ok {
		return ErrNoBranch
	}
	if len(db.ongoing) > 0 {
		return ErrCheckoutBusy
	}
	return db.catalogCommit(func() {
		db.putBranch(db.branch, branchRef{root: db.tree.Root, pin: db.branchPin, snap: db.headSnap})
		delete(db.branches, name)
		db.catalog.Delete(branchKey(name))
		db.branch, db.branchPin = name, target.pin
		db.catalog.Insert([]byte{CATALOG_HEAD}, append(putU64s(target.pin), name...))
		db.setHeadSnap(target.snap)
		db.tree.Root = target.root
	})
}

// не текущая ветка, в память и в каталог
func (db *KV) putBranch(name string, ref branchRef) {
	db.branches[name] = ref
	db.catalog.Insert(branchKey(name), putU64s(ref.root, ref.pin, ref.snap))
}

func (db *KV) setHeadSnap(version uint64) {
	db.headSnap = version
	if version == 0 {
		db.catalog.Delete([]byte{CATALOG_HEAD_SNAP})
	} else {
		db.catalog.Insert([]byte{CATALOG_HEAD_SNAP}, putU64s(version))
	}
}

// HeadSnapshot снимок последнего коммита ветки (версия, от нее считается что не закоммичено), 0 если коммитов нет
func (db *KV) HeadSnapshot(name string) (uint64, error) {
	db.mutex.Lock()
	defer db.mutex.Unlock()
	if name == db.branch {
		return db.headSnap, nil
	}
	ref, ok := db.branches[name]
	if !ok {
		return 0, ErrNoBranch
	}
	return ref.snap, nil
}

type BranchInfo struct {
	Name    string
	Current bool
	Pin     uint64 // точка ответвления, 0 у исходной
}

// Branches все ветки по имени
func (db *KV) Branches() []BranchInfo {
	db.mutex.Lock()
	defer db.mutex.Unlock()
	list := []BranchInfo{{Name: db.branch, Current: true, Pin: db.branchPin}}
	for name, ref := range db.branches {
		list = append(list, BranchInfo{Name: name, Pin: ref.pin})
	}
	slices.SortFunc(list, func(a, b BranchInfo) int { return strings.Compare(a.Name, b.Name) })
	return list
}

func (db *KV) CurrentBranch() string {
	db.mutex.Lock()
	defer db.mutex.Unlock()
	return db.branch
}

// BeginBranch транзакция только на чтение, видит голову ветки
// версия читателя это pin ветки: пока он открыт, страницы ветки не отдадут, даже если ее удалят
func (db *KV) BeginBranch(tx *KVTX, name string) error {
	db.mutex.Lock()
	defer db.mutex.Unlock()
	root, version := db.tree.Root, db.version
	if name != db.branch {
		ref, ok := db.branches[name]
		if !ok {
			return ErrNoBranch
		}
		root = ref.root
		if ref.pin != 0 {
			version = ref.pin
		}
	}
	db.begin(tx, root, version)
	tx.readOnly = true
	return nil
}

// DiffTX что поменялось между закоммиченными деревьями двух транзакций в ключах с префиксом
// pending не смотрим: откат пишет в транзакцию прямо по ходу обхода, а сравнивает то, что было на Begin
// транзакции открыты, значит их страницы живы все время обхода
func DiffTX(a, b *KVTX, prefixA, prefixB []byte, fn func(key, oldVal, newVal []byte) error) (btree.DiffStats, error) {
	return btree.Diff(&a.snapshot, &b.snapshot, prefixA, prefixB, fn)
}

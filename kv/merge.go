package kv

import (
	"errors"
	"fmt"
	"strings"
)

// Merge, пока только fast-forward
//
// fast-forward: в текущей ветке с момента ответвления ничего не поменялось,
// значит вторая ветка это текущая плюс свои коммиты, и merge это просто взять ее корень
// так же в git: `git merge test` пишет Fast-forward и двигает указатель main, нового коммита нет
//
// общая точка (base) хранится на каждую пару веток, как merge-base в git: корень, от которого
// произошли обе. текущая не менялась, если ее корень все еще равен base: любой коммит с изменениями
// дает новый корень (copy-on-write), а коммит без изменений корень не трогает
//   - CREATE BRANCH x от c: base(x, c) = корень сейчас, base(x, y) = base(c, y) для остальных
//     (x сейчас ровно c, значит и общее с остальными у них одно)
//   - merge x в c: c берет корень x, base(c, x) = этот корень, base(c, y) = base(x, y)
//   - DROP BRANCH x: все пары с x выкидываем
//
// почему равенство номеров страниц тут честное: страницы base освобождают позже его версии,
// а free list не отдает освобожденное после самого старого pin (branch.go). pin общий только растет
// (новая ветка берет pin родителя или текущую версию, удаление может только поднять минимум),
// так что если сейчас версия base >= pin, то и раньше его страницы никто не трогал, и номер base
// не мог достаться другому корню. base старше pin ничего не доказывает, его не используем
//
// почему это безопасно для free list: страницы текущей, которых нет во второй ветке, вторая ветка
// уже освободила своими коммитами (когда переписывала их), их держал pin. после merge их держат
// только pin и снимки, как и любые старые страницы. ничего не освобождаем и ничего не утекает

var ErrDiverged = errors.New("cannot fast-forward: both branches have changes since they split, three-way merge is not supported yet")
var ErrMergeBusy = errors.New("cannot merge while transactions are open, COMMIT or ROLLBACK them first")

type MergeResult int

const (
	MERGE_UP_TO_DATE   MergeResult = iota // в текущей уже все есть
	MERGE_FAST_FORWARD                    // текущая взяла корень второй
)

func (res MergeResult) String() string {
	if res == MERGE_FAST_FORWARD {
		return "fast-forward"
	}
	return "already up to date"
}

// пара веток без порядка, a < b
type branchPair struct {
	a, b string
}

type mergeBase struct {
	root    uint64
	version uint64 // версия коммита каталога, который ее записал, страницы корня освободят только позже
}

func pairOf(x, y string) branchPair {
	if x > y {
		x, y = y, x
	}
	return branchPair{x, y}
}

// fb a 00 b, в именах веток нулевого байта нет (checkBranchName)
func (pair branchPair) key() []byte {
	key := append([]byte{CATALOG_BASE}, pair.a...)
	return append(append(key, 0), pair.b...)
}

func pairOfKey(key []byte) branchPair {
	a, b, _ := strings.Cut(string(key[1:]), "\x00")
	return branchPair{a, b}
}

func (db *KV) setBase(pair branchPair, base mergeBase) {
	db.bases[pair] = base
	db.catalog.Insert(pair.key(), putU64s(base.root, base.version))
}

func (db *KV) delBase(pair branchPair) {
	if _, ok := db.bases[pair]; ok {
		delete(db.bases, pair)
		db.catalog.Delete(pair.key())
	}
}

func (db *KV) branchNames() []string {
	names := []string{db.branch}
	for name := range db.branches {
		names = append(names, name)
	}
	return names
}

// новая ветка name только что ответвилась от текущей
func (db *KV) forkBases(name string) {
	db.setBase(pairOf(name, db.branch), mergeBase{root: db.tree.Root, version: db.version + 1})
	for _, other := range db.branchNames() {
		if other == name || other == db.branch {
			continue
		}
		if base, ok := db.bases[pairOf(db.branch, other)]; ok {
			db.setBase(pairOf(name, other), base)
		}
	}
}

func (db *KV) dropBases(name string) {
	for pair := range db.bases {
		if pair.a == name || pair.b == name {
			db.delBase(pair)
		}
	}
}

// общая точка текущей и name, если ей еще можно верить
func (db *KV) mergeBase(name string) (mergeBase, bool) {
	base, ok := db.bases[pairOf(db.branch, name)]
	pin := db.branchesPin()
	return base, ok && pin != 0 && !versionBefore(base.version, pin)
}

// MergeFF влить ветку name в текущую
// открытых транзакций быть не должно: писатель начал на старом корне, а влил бы свое поверх нового,
// и проверка конфликтов про merge ничего не знает
func (db *KV) MergeFF(name string) (MergeResult, error) {
	db.mutex.Lock()
	defer db.mutex.Unlock()
	if name == db.branch {
		return 0, fmt.Errorf("cannot merge branch %q into itself", name)
	}
	other, ok := db.branches[name]
	if !ok {
		return 0, ErrNoBranch
	}
	base, trusted := db.mergeBase(name)
	switch {
	case other.root == db.tree.Root:
		return MERGE_UP_TO_DATE, nil
	case trusted && other.root == base.root:
		return MERGE_UP_TO_DATE, nil // name с общей точки не менялась, все ее уже здесь
	case !trusted || db.tree.Root != base.root:
		return 0, ErrDiverged
	}
	if len(db.ongoing) > 0 {
		return 0, ErrMergeBusy
	}
	err := db.catalogCommit(func() {
		db.tree.Root = other.root
		db.setHeadSnap(other.snap)
		db.setBase(pairOf(db.branch, name), mergeBase{root: other.root, version: db.version + 1})
		// текущая теперь ровно name, общее с остальными у них одно
		for _, y := range db.branchNames() {
			if y == db.branch || y == name {
				continue
			}
			if base, ok := db.bases[pairOf(name, y)]; ok {
				db.setBase(pairOf(db.branch, y), base)
			} else {
				db.delBase(pairOf(db.branch, y))
			}
		}
	})
	if err != nil {
		return 0, err
	}
	return MERGE_FAST_FORWARD, nil
}

package kv

import (
	"encoding/binary"

	"github.com/Yogksai/gitDB/btree"
)

// Free list, список страниц которые можно переиспользовать
// это связный список прямо на диске, каждая нода это страница с кучей номеров
//
//	| next | (pointer, version) * n |
//	|  8B  |        n * 16B         |
//
// версия это когда страницу освободили, пока есть читатель старше нее, страницу не трогаем
//
// работает как очередь, берем с головы, кладем в хвост
// ноды списка меняются на месте (не copy-on-write), но это ок
// мета хранит head и tail, и пока новая мета не записана, старая голова все равно валидна

type LNode []byte

const FREE_LIST_HEADER = 8
const FREE_LIST_CAP = (btree.BTREE_PAGE_SIZE - FREE_LIST_HEADER) / 16 // 255 штук на страницу

func (node LNode) getNext() uint64 {
	return binary.LittleEndian.Uint64(node[0:8])
}

func (node LNode) setNext(next uint64) {
	binary.LittleEndian.PutUint64(node[0:8], next)
}

func (node LNode) getItem(idx int) (ptr uint64, version uint64) {
	assert(0 <= idx && idx < FREE_LIST_CAP)
	offset := FREE_LIST_HEADER + 16*idx
	return binary.LittleEndian.Uint64(node[offset:]), binary.LittleEndian.Uint64(node[offset+8:])
}

func (node LNode) setItem(idx int, ptr uint64, version uint64) {
	assert(0 <= idx && idx < FREE_LIST_CAP)
	offset := FREE_LIST_HEADER + 16*idx
	binary.LittleEndian.PutUint64(node[offset:], ptr)
	binary.LittleEndian.PutUint64(node[offset+8:], version)
}

// позиция в списке это не индекс, а seq который только растет
// индекс в ноде это seq % CAP, так голова и хвост могут быть в одной ноде и не путаться
type FreeList struct {
	get func(uint64) []byte // прочитать страницу
	new func([]byte) uint64 // дописать новую страницу
	set func(uint64) []byte // взять страницу на изменение (на месте)

	headPage uint64
	headSeq  uint64
	tailPage uint64
	tailSeq  uint64

	// дальше этого seq голову не двигаем
	// то что освободили в текущем обновлении еще нужно старой версии дерева на диске,
	// если сейчас отдать эти страницы и упасть, старое дерево будет перезаписано
	maxSeq uint64

	oldestReader uint64 // версия самого старого читателя, его страницы трогать нельзя
	curVersion   uint64 // версия коммита, ею помечаем освобожденное
}

// через функцию, если версии когда нибудь переполнятся будет одно место где чинить
func versionBefore(a, b uint64) bool {
	return a < b
}

func seqToIndex(seq uint64) int {
	return int(seq % FREE_LIST_CAP)
}

// вызываем когда обновление уже на диске, освобожденное до этого можно брать
func (fl *FreeList) SetMaxSeq() {
	fl.maxSeq = fl.tailSeq
}

// достает номер с головы, если голова кончилась возвращает и ее (head), ее тоже надо куда то деть
func popHead(fl *FreeList) (ptr uint64, head uint64) {
	if fl.headSeq == fl.maxSeq {
		return 0, 0
	}
	node := LNode(fl.get(fl.headPage))
	ptr, version := node.getItem(seqToIndex(fl.headSeq))
	if versionBefore(fl.oldestReader, version) {
		return 0, 0 // кто то еще читает дерево где эта страница живая
	}
	fl.headSeq++
	if seqToIndex(fl.headSeq) == 0 {
		// нода головы закончилась, переходим на следующую
		head, fl.headPage = fl.headPage, node.getNext()
		assert(fl.headPage != 0)
	}
	return
}

// 0 значит пусто, страница 0 это мета, ее никто не освобождает
func (fl *FreeList) PopHead() uint64 {
	ptr, head := popHead(fl)
	if head != 0 {
		fl.PushTail(head) // пустая нода головы сама становится свободной
	}
	return ptr
}

func (fl *FreeList) PushTail(ptr uint64) {
	LNode(fl.set(fl.tailPage)).setItem(seqToIndex(fl.tailSeq), ptr, fl.curVersion)
	fl.tailSeq++
	if seqToIndex(fl.tailSeq) != 0 {
		return
	}
	// хвост заполнился, нужна новая нода
	// сначала пробуем взять страницу из самого списка, и только потом дописываем в файл
	next, head := popHead(fl)
	if next == 0 {
		next = fl.new(make([]byte, btree.BTREE_PAGE_SIZE))
	}
	LNode(fl.set(fl.tailPage)).setNext(next)
	fl.tailPage = next
	if head != 0 {
		// если popHead выкинул старую голову, кладем ее в новый хвост
		// через PushTail нельзя, будет рекурсия
		LNode(fl.set(fl.tailPage)).setItem(0, head, fl.curVersion)
		fl.tailSeq++
	}
}

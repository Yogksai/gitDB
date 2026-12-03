package kv

import (
	"testing"

	"github.com/Yogksai/gitDB/btree"
)

func TestLNode(t *testing.T) {
	node := LNode(make([]byte, btree.BTREE_PAGE_SIZE))
	node.setNext(42)
	node.setItem(0, 7, 1)
	node.setItem(FREE_LIST_CAP-1, 9, 2) // последний слот тоже влезает
	firstPtr, firstVer := node.getItem(0)
	lastPtr, lastVer := node.getItem(FREE_LIST_CAP - 1)
	if node.getNext() != 42 || firstPtr != 7 || firstVer != 1 || lastPtr != 9 || lastVer != 2 {
		t.Fatal("LNode читает не то что записали")
	}
}

// free list на мапе, без файла
func memFreeList() (*FreeList, map[uint64][]byte) {
	pages := map[uint64][]byte{1: make([]byte, btree.BTREE_PAGE_SIZE)}
	next := uint64(2)
	free := &FreeList{
		get: func(ptr uint64) []byte { return pages[ptr] },
		new: func(node []byte) uint64 {
			pages[next] = node
			next++
			return next - 1
		},
		set:      func(ptr uint64) []byte { return pages[ptr] },
		headPage: 1,
		tailPage: 1,
	}
	return free, pages
}

func TestFreeList(t *testing.T) {
	free, pages := memFreeList()
	const count = 3 * FREE_LIST_CAP // на несколько нод
	for i := 0; i < count; i++ {
		free.PushTail(uint64(1000 + i))
	}
	if free.PopHead() != 0 {
		t.Fatal("отдал страницу которую освободили в этом же обновлении")
	}

	free.SetMaxSeq()
	popped := 0
	for {
		ptr := free.PopHead()
		if ptr == 0 {
			break
		}
		if ptr < 1000 {
			continue // это ноды самого списка, они тоже освобождаются
		}
		if ptr != uint64(1000+popped) {
			t.Fatalf("порядок сломался, достали %d а ждали %d", ptr, 1000+popped)
		}
		popped++
	}
	if popped != count {
		t.Fatalf("достали %d из %d", popped, count)
	}

	// гоняем туда сюда, список не должен пухнуть
	free.SetMaxSeq()
	before := len(pages)
	for round := 0; round < 10; round++ {
		for i := 0; i < count; i++ {
			free.PushTail(uint64(5000 + i))
		}
		free.SetMaxSeq()
		for free.PopHead() != 0 {
		}
		free.SetMaxSeq()
	}
	if len(pages) > before+5 {
		t.Fatalf("список пухнет %d -> %d страниц", before, len(pages))
	}
}

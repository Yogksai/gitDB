package btree

import (
	"bytes"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"unsafe"
)

// стенд для тестов
// дереву похую где страницы, так что держим их в мапе
// номер страницы это просто адрес слайса в памяти
// expected это то, что должно лежать в дереве, сверяемся с ним после каждого шага
type testTree struct {
	tree     BTree
	expected map[string]string
	pages    map[uint64]BNode
}

func newTestTree() *testTree {
	pages := map[uint64]BNode{}
	return &testTree{
		tree: BTree{
			GetNode: func(ptr uint64) []byte {
				node, ok := pages[ptr]
				assert(ok)
				return node
			},
			NewNode: func(node []byte) uint64 {
				assert(BNode(node).nbytes() <= BTREE_PAGE_SIZE)
				ptr := uint64(uintptr(unsafe.Pointer(&node[0])))
				assert(pages[ptr] == nil)
				pages[ptr] = node
				return ptr
			},
			DelNode: func(ptr uint64) {
				assert(pages[ptr] != nil) // два раза освобождать нельзя
				delete(pages, ptr)
			},
		},
		expected: map[string]string{},
		pages:    pages,
	}
}

func (tt *testTree) add(key, val string) {
	tt.tree.Insert([]byte(key), []byte(val))
	tt.expected[key] = val
}

func (tt *testTree) del(key string) bool {
	delete(tt.expected, key)
	return tt.tree.Delete([]byte(key))
}

// verify обходит все дерево и проверяет
//   - ключи отсортированы и ноды влезают в страницу
//   - все листья на одной глубине
//   - ключ в родителе = первый ключ щегла
//   - страниц выделено ровно столько, сколько нод достижимо (нет утечек)
//   - данные совпадают с expected
func (tt *testTree) verify(t *testing.T) {
	t.Helper()
	if tt.tree.Root == 0 {
		if len(tt.expected) != 0 || len(tt.pages) != 0 {
			t.Fatal("дерево пустое а данные остались")
		}
		return
	}

	var keys, vals []string
	leafDepth := -1
	reachable := 0
	var walk func(ptr uint64, depth int, parentKey []byte)
	walk = func(ptr uint64, depth int, parentKey []byte) {
		node := BNode(tt.tree.GetNode(ptr))
		reachable++
		if node.nbytes() > BTREE_PAGE_SIZE {
			t.Fatal("нода больше страницы")
		}
		if parentKey != nil && !bytes.Equal(node.getKey(0), parentKey) {
			t.Fatalf("в родителе %q а у щегла первый %q", parentKey, node.getKey(0))
		}
		for i := uint16(1); i < node.nkeys(); i++ {
			if bytes.Compare(node.getKey(i-1), node.getKey(i)) >= 0 {
				t.Fatal("ключи не по порядку")
			}
		}
		switch node.btype() {
		case BNODE_LEAF:
			if leafDepth == -1 {
				leafDepth = depth
			} else if leafDepth != depth {
				t.Fatal("листья на разной глубине")
			}
			for i := uint16(0); i < node.nkeys(); i++ {
				keys = append(keys, string(node.getKey(i)))
				vals = append(vals, string(node.getVal(i)))
			}
		case BNODE_NODE:
			for i := uint16(0); i < node.nkeys(); i++ {
				walk(node.getPtr(i), depth+1, node.getKey(i))
			}
		default:
			t.Fatal("непонятный тип ноды")
		}
	}
	walk(tt.tree.Root, 0, nil)

	if reachable != len(tt.pages) {
		t.Fatalf("утечка страниц, достижимо %d а выделено %d", reachable, len(tt.pages))
	}
	if len(keys) == 0 || keys[0] != "" {
		t.Fatal("пустышка пропала")
	}
	keys, vals = keys[1:], vals[1:]

	wantKeys := make([]string, 0, len(tt.expected))
	for key := range tt.expected {
		wantKeys = append(wantKeys, key)
	}
	sort.Strings(wantKeys)
	if len(keys) != len(wantKeys) {
		t.Fatalf("в дереве %d ключей а надо %d", len(keys), len(wantKeys))
	}
	for i, key := range wantKeys {
		if keys[i] != key || vals[i] != tt.expected[key] {
			t.Fatalf("на %d лежит %q=%q а надо %q=%q", i, keys[i], vals[i], key, tt.expected[key])
		}
		if val, ok := tt.tree.Get([]byte(key)); !ok || string(val) != tt.expected[key] {
			t.Fatalf("Get(%q) вернул %q %v", key, val, ok)
		}
	}
}

func TestBTreeBasic(t *testing.T) {
	tt := newTestTree()
	tt.add("k", "v")
	tt.verify(t)
	tt.add("k", "v2")
	tt.verify(t)
	if !tt.del("k") || tt.del("k") {
		t.Fatal("Delete врет")
	}
	tt.verify(t)
}

// рандомно вставляем, обновляем и удаляем, сверяемся пачками
func TestBTreeRandom(t *testing.T) {
	tt := newTestTree()
	rng := rand.New(rand.NewSource(1))
	for round := 0; round < 20; round++ {
		for i := 0; i < 500; i++ {
			key := fmt.Sprintf("k%d", rng.Intn(3000))
			if rng.Intn(3) == 0 {
				tt.del(key)
			} else {
				tt.add(key, strings.Repeat("v", rng.Intn(100)))
			}
		}
		tt.verify(t)
	}
}

// жирные пары, чтобы split на 3 и merge почти полных нод реально срабатывали
func TestBTreeBigKV(t *testing.T) {
	tt := newTestTree()
	rng := rand.New(rand.NewSource(2))
	for i := 0; i < 400; i++ {
		key := fmt.Sprintf("%04d", rng.Intn(500)) + strings.Repeat("k", rng.Intn(BTREE_MAX_KEY_SIZE-4))
		tt.add(key, strings.Repeat("v", rng.Intn(BTREE_MAX_VAL_SIZE)))
		if i%7 == 0 {
			for key := range tt.expected {
				tt.del(key)
				break
			}
		}
	}
	tt.verify(t)
	for key := range tt.expected {
		tt.del(key)
	}
	tt.verify(t)
}

// удаляем короткий первый ключ листа, и длинный сосед становится ключом в родителе
// родитель от этого может распухнуть больше страницы, поэтому в nodeDelete буфер на 2 страницы
func TestBTreeSeparatorGrows(t *testing.T) {
	tt := newTestTree()
	for i := 0; i < 2000; i++ {
		tt.add(fmt.Sprintf("%05d", i), "")
		tt.add(fmt.Sprintf("%05d", i)+strings.Repeat("x", 900), "")
	}
	tt.verify(t)
	for i := 0; i < 2000; i++ {
		tt.del(fmt.Sprintf("%05d", i))
		if i%100 == 0 {
			tt.verify(t)
		}
	}
	tt.verify(t)
}

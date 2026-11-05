package btree

import (
	"fmt"
	"strings"
	"testing"
)

// собирает лист из готовых пар, первый ключ пусть будет пустышкой как в дереве
func makeLeaf(keys, vals []string) BNode {
	node := BNode(make([]byte, BTREE_PAGE_SIZE))
	node.setHeader(BNODE_LEAF, uint16(len(keys)))
	for i := range keys {
		nodeAppendKV(node, uint16(i), 0, []byte(keys[i]), []byte(vals[i]))
	}
	return node
}

// все пары листа строкой, чтобы сравнивать одной строчкой
func dumpLeaf(node BNode) string {
	var pairs []string
	for i := uint16(0); i < node.nkeys(); i++ {
		pairs = append(pairs, string(node.getKey(i))+"="+string(node.getVal(i)))
	}
	return fmt.Sprint(pairs)
}

func TestNodeFormat(t *testing.T) {
	node := makeLeaf([]string{"", "b", "d"}, []string{"", "1", "22"})
	if node.btype() != BNODE_LEAF || node.nkeys() != 3 {
		t.Fatal("заголовок сломан")
	}
	if string(node.getKey(1)) != "b" || string(node.getVal(2)) != "22" {
		t.Fatal("пары читаются криво")
	}
	// хедер 4 + пойнтеры 3*8 + оффсеты 3*2 + пары 4 + 6 + 7
	if node.nbytes() != 4+24+6+4+6+7 {
		t.Fatal("nbytes =", node.nbytes())
	}

	want := map[string]uint16{"a": 0, "b": 1, "c": 1, "d": 2, "z": 2}
	for key, idx := range want {
		if got := nodeLookupLE(node, []byte(key)); got != idx {
			t.Errorf("lookup %q = %d а надо %d", key, got, idx)
		}
	}
}

func TestLeafEdit(t *testing.T) {
	old := makeLeaf([]string{"", "b", "d"}, []string{"", "1", "2"})

	inserted := BNode(make([]byte, BTREE_PAGE_SIZE))
	leafInsert(inserted, old, 2, []byte("c"), []byte("x"))
	if got := dumpLeaf(inserted); got != "[= b=1 c=x d=2]" {
		t.Fatal(got)
	}

	updated := BNode(make([]byte, BTREE_PAGE_SIZE))
	leafUpdate(updated, inserted, 1, []byte("b"), []byte("new"))
	if got := dumpLeaf(updated); got != "[= b=new c=x d=2]" {
		t.Fatal(got)
	}

	deleted := BNode(make([]byte, BTREE_PAGE_SIZE))
	leafDelete(deleted, updated, 1)
	if got := dumpLeaf(deleted); got != "[= c=x d=2]" {
		t.Fatal(got)
	}

	// copy-on-write старый лист никто не трогал
	if got := dumpLeaf(old); got != "[= b=1 d=2]" {
		t.Fatal("старый лист поменялся", got)
	}
}

func TestNodeSplit(t *testing.T) {
	check := func(keys, vals []string, wantParts uint16) {
		t.Helper()
		big := BNode(make([]byte, 2*BTREE_PAGE_SIZE))
		big.setHeader(BNODE_LEAF, uint16(len(keys)))
		for i := range keys {
			nodeAppendKV(big, uint16(i), 0, []byte(keys[i]), []byte(vals[i]))
		}
		count, parts := nodeSplit3(big)
		if count != wantParts {
			t.Fatalf("поделилось на %d а ждали %d", count, wantParts)
		}
		var all []string
		for _, part := range parts[:count] {
			if part.nbytes() > BTREE_PAGE_SIZE {
				t.Fatal("кусок не влез в страницу")
			}
			all = append(all, strings.Trim(dumpLeaf(part), "[]"))
		}
		if "["+strings.Join(all, " ")+"]" != dumpLeaf(big) {
			t.Fatal("ключи потерялись или перемешались")
		}
	}

	// 6 значений по 1000 байт это ~6кб, на 2 куска
	vals := make([]string, 6)
	for i := range vals {
		vals[i] = strings.Repeat("x", 1000)
	}
	check([]string{"a", "b", "c", "d", "e", "f"}, vals, 2)

	// жирная пара посередине и никуда не лезет, значит 3 куска
	check([]string{"a", "b", "c"}, []string{
		strings.Repeat("x", 2000), strings.Repeat("y", 3000), strings.Repeat("z", 2000),
	}, 3)
}

func TestNodeMerge(t *testing.T) {
	left := makeLeaf([]string{"", "c"}, []string{"", "2"})
	right := makeLeaf([]string{"x", "y"}, []string{"8", "9"})
	merged := BNode(make([]byte, BTREE_PAGE_SIZE))
	nodeMerge(merged, left, right)
	if got := dumpLeaf(merged); got != "[= c=2 x=8 y=9]" {
		t.Fatal(got)
	}
}

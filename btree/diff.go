package btree

import "bytes"

// Diff двух деревьев, что поменялось между двумя версиями
//
// в лоб это пройти оба дерева целиком и сравнить ключи, то есть прочитать всю таблицу
// но у copy-on-write старая и новая версия делят все страницы кроме путей до изменений,
// а одинаковый номер страницы значит одинаковое поддерево, его можно не читать вообще
// так стоимость растет с числом изменений, а не с размером таблицы (как в git одинаковый хеш tree)
//
// как обходим. у каждой стороны стек того что еще не сравнили, по порядку ключей
// элемент стека это либо поддерево (номер страницы), либо уже пара ключ-значение
//   - сверху у обоих одна и та же страница, выкидываем обе не читая
//   - сверху поддеревья, раскрываем то что выше (у него дети могут совпасть с поддеревом другой стороны),
//     одной высоты раскрываем оба
//   - поддерево против пары, раскрываем поддерево
//   - две пары, сравниваем ключи как в merge из mergesort
//
// раскрываем только детей которые пересекают диапазон префикса, остальное дерево не трогаем
// номера страниц сравниваем только при одинаковых префиксах: при разных у одной и той же страницы
// с каждой стороны берутся разные ключи
//
// оба дерева должны быть живыми все время обхода (снимки или текущее), иначе номер страницы
// мог уже уйти под другое и одинаковый номер ничего не значит

// DiffStats сколько страниц пришлось прочитать, для тестов и чтобы видеть что одинаковое не читаем
type DiffStats struct {
	Pages int
}

type diffItem struct {
	ptr    uint64 // поддерево, 0 значит это пара
	height int    // лист 1, пара 0
	key    []byte
	val    []byte
}

type diffSide struct {
	tree   *BTree
	prefix []byte
	end    []byte     // первый ключ после префикса, nil если префикс из одних 0xff
	stack  []diffItem // следующий по порядку на конце
	stats  *DiffStats
}

// fn получает ключ и старое/новое значение, nil значит ключа на этой стороне нет
// ключи с разными префиксами сравниваются по хвосту после префикса
func Diff(a, b *BTree, prefixA, prefixB []byte, fn func(key, oldVal, newVal []byte) error) (DiffStats, error) {
	var stats DiffStats
	sides := [2]*diffSide{
		newDiffSide(a, prefixA, &stats),
		newDiffSide(b, prefixB, &stats),
	}
	old, cur := sides[0], sides[1]
	samePrefix := bytes.Equal(prefixA, prefixB)
	for len(old.stack) > 0 && len(cur.stack) > 0 {
		x, y := old.top(), cur.top()
		switch {
		case x.ptr != 0 && x.ptr == y.ptr && samePrefix:
			old.pop()
			cur.pop()
		case x.ptr != 0 && y.ptr != 0:
			if x.height >= y.height {
				old.expand()
			}
			if y.height >= x.height {
				cur.expand()
			}
		case x.ptr != 0:
			old.expand()
		case y.ptr != 0:
			cur.expand()
		default:
			order := bytes.Compare(x.key[len(old.prefix):], y.key[len(cur.prefix):])
			var err error
			switch {
			case order < 0:
				old.pop()
				err = fn(x.key, x.val, nil)
			case order > 0:
				cur.pop()
				err = fn(y.key, nil, y.val)
			default:
				old.pop()
				cur.pop()
				if !bytes.Equal(x.val, y.val) {
					err = fn(y.key, x.val, y.val)
				}
			}
			if err != nil {
				return stats, err
			}
		}
	}
	// одна сторона кончилась, все что осталось на другой это добавили или удалили
	for _, side := range sides {
		for len(side.stack) > 0 {
			if side.top().ptr != 0 {
				side.expand()
				continue
			}
			item := side.pop()
			var err error
			if side == old {
				err = fn(item.key, item.val, nil)
			} else {
				err = fn(item.key, nil, item.val)
			}
			if err != nil {
				return stats, err
			}
		}
	}
	return stats, nil
}

func newDiffSide(tree *BTree, prefix []byte, stats *DiffStats) *diffSide {
	side := &diffSide{tree: tree, prefix: prefix, end: prefixEnd(prefix), stats: stats}
	if tree.Root != 0 {
		side.stack = append(side.stack, diffItem{ptr: tree.Root, height: treeHeight(tree)})
	}
	return side
}

// 01 02 ff -> 01 03, все ключи с префиксом меньше
func prefixEnd(prefix []byte) []byte {
	end := bytes.Clone(prefix)
	for i := len(end) - 1; i >= 0; i-- {
		if end[i] != 0xff {
			end[i]++
			return end[:i+1]
		}
	}
	return nil
}

// высота это сколько уровней до листа, считаем по левому краю
func treeHeight(tree *BTree) int {
	height := 1
	for node := BNode(tree.GetNode(tree.Root)); node.btype() == BNODE_NODE; height++ {
		node = BNode(tree.GetNode(node.getPtr(0)))
	}
	return height
}

func (side *diffSide) top() diffItem {
	return side.stack[len(side.stack)-1]
}

func (side *diffSide) pop() diffItem {
	item := side.top()
	side.stack = side.stack[:len(side.stack)-1]
	return item
}

func (side *diffSide) inRange(key []byte) bool {
	return bytes.HasPrefix(key, side.prefix)
}

// вместо поддерева сверху кладем его детей (или пары листа), только те что пересекают префикс
// кладем с конца, чтобы первый по порядку оказался наверху
func (side *diffSide) expand() {
	item := side.pop()
	node := BNode(side.tree.GetNode(item.ptr))
	side.stats.Pages++
	n := node.nkeys()
	if node.btype() == BNODE_LEAF {
		for i := int(n) - 1; i >= 0; i-- {
			key := node.getKey(uint16(i))
			if len(key) > 0 && side.inRange(key) { // пустой ключ это пустышка в начале дерева
				side.stack = append(side.stack, diffItem{key: key, val: node.getVal(uint16(i))})
			}
		}
		return
	}
	// ребенок i держит ключи [key_i, key_i+1)
	for i := int(n) - 1; i >= 0; i-- {
		first := node.getKey(uint16(i))
		startsBeforeEnd := side.end == nil || bytes.Compare(first, side.end) < 0
		endsAfterStart := i == int(n)-1 || bytes.Compare(node.getKey(uint16(i+1)), side.prefix) > 0
		if startsBeforeEnd && endsAfterStart {
			side.stack = append(side.stack, diffItem{ptr: node.getPtr(uint16(i)), height: item.height - 1})
		}
	}
}

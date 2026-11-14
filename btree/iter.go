package btree

import "bytes"

// BIter итератор по дереву
// хранит весь путь от корня до листа, потому что сосед листа это не "следующий указатель",
// чтобы к нему перейти надо подняться к родителю и спуститься в соседнего щегла
// в листьях нет ссылок на соседей, иначе copy-on-write пришлось бы копировать полдерева
type BIter struct {
	tree *BTree
	path []BNode  // ноды от корня до листа
	pos  []uint16 // где стоим в каждой ноде
}

// если дальше некуда, ставим позицию за последним ключом, Valid станет false
func (iter *BIter) Next() {
	if !iterNext(iter, len(iter.path)-1) {
		last := len(iter.path) - 1
		iter.pos[last] = iter.path[last].nkeys()
	}
}

// сдвиг на уровне level, если нода кончилась то рекурсивно двигаем родителя
func iterNext(iter *BIter, level int) bool {
	if iter.pos[level]+1 < iter.path[level].nkeys() {
		iter.pos[level]++
	} else if level > 0 {
		if !iterNext(iter, level-1) {
			return false
		}
	} else {
		return false // дальше конец дерева
	}
	if level+1 < len(iter.pos) {
		// родитель сдвинулся, спускаемся в нового щегла в самое начало
		kid := BNode(iter.tree.GetNode(iter.path[level].getPtr(iter.pos[level])))
		iter.path[level+1] = kid
		iter.pos[level+1] = 0
	}
	return true
}

// в книге Prev не показан, он зеркальный
// назад упираемся в пустышку, а она невалидна, так что отдельно конец не нужен
func (iter *BIter) Prev() {
	iterPrev(iter, len(iter.path)-1)
}

func iterPrev(iter *BIter, level int) bool {
	if iter.pos[level] > 0 {
		iter.pos[level]--
	} else if level > 0 {
		if !iterPrev(iter, level-1) {
			return false
		}
	} else {
		return false
	}
	if level+1 < len(iter.pos) {
		kid := BNode(iter.tree.GetNode(iter.path[level].getPtr(iter.pos[level])))
		iter.path[level+1] = kid
		iter.pos[level+1] = kid.nkeys() - 1 // в щегле с конца
	}
	return true
}

func (iter *BIter) Deref() ([]byte, []byte) {
	last := len(iter.path) - 1
	leaf, pos := iter.path[last], iter.pos[last]
	return leaf.getKey(pos), leaf.getVal(pos)
}

// невалидно если дерево пустое, вылезли за конец или стоим на пустышке
func (iter *BIter) Valid() bool {
	if len(iter.path) == 0 {
		return false
	}
	last := len(iter.path) - 1
	leaf, pos := iter.path[last], iter.pos[last]
	return pos < leaf.nkeys() && len(leaf.getKey(pos)) > 0
}

// встать на последний ключ <= key, тот же спуск что в Get только путь запоминаем
func (tree *BTree) SeekLE(key []byte) *BIter {
	iter := &BIter{tree: tree}
	for ptr := tree.Root; ptr != 0; {
		node := BNode(tree.GetNode(ptr))
		idx := nodeLookupLE(node, key)
		iter.path = append(iter.path, node)
		iter.pos = append(iter.pos, idx)
		if node.btype() == BNODE_NODE {
			ptr = node.getPtr(idx)
		} else {
			ptr = 0
		}
	}
	return iter
}

// операторы сравнения для Seek, знак это направление (+ вперед, - назад)
const (
	CMP_GE = +3 // >=
	CMP_GT = +2 // >
	CMP_LT = -2 // <
	CMP_LE = -3 // <=
)

// key cmp ref правда или нет
func CmpOK(key []byte, cmp int, ref []byte) bool {
	result := bytes.Compare(key, ref)
	switch cmp {
	case CMP_GE:
		return result >= 0
	case CMP_GT:
		return result > 0
	case CMP_LT:
		return result < 0
	case CMP_LE:
		return result <= 0
	default:
		panic("what?")
	}
}

// встать на первый ключ, для которого key cmp ref правда
// SeekLE промахивается максимум на один шаг, поэтому один Next или Prev и все
func (tree *BTree) Seek(key []byte, cmp int) *BIter {
	iter := tree.SeekLE(key)
	if len(iter.path) == 0 {
		return iter
	}
	if cmp != CMP_LE {
		current, _ := iter.Deref()
		if !CmpOK(current, cmp, key) {
			if cmp > 0 {
				iter.Next()
			} else {
				iter.Prev()
			}
		}
	}
	return iter
}

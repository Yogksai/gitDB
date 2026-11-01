package btree

import "bytes"

// Три операции над нодами:
//   - leafInsert / leafUpdate меняют лист
//   - nodeReplaceKidN меняет внутренний узел
//   - nodeSplit3 делит переполненный узел

// Вставка рекурсивная: спускаемся от корня до листа через nodeLookupLE,
// меняем лист, а на обратном пути каждый уровень заменяет ссылку на
// измененного щегла (и делит его, если тот вырос)
//   - treeInsert возвращает новый узел, который МОЖЕТ быть больше страницы
//   - вызывающий (родитель) делит его, выделяет страницы и освобождает
//     старый узел через tree.DelNode

// treeInsert вставляет KV в поддерево с корнем node и возвращает новый
// корень этого поддерева (возможно, больше страницы).
func treeInsert(tree *BTree, node BNode, key []byte, val []byte) BNode {
	new := BNode(make([]byte, 2*BTREE_PAGE_SIZE))

	// куда вставить ключ
	idx := nodeLookupLE(node, key)
	switch node.btype() {
	case BNODE_LEAF:
		if bytes.Equal(key, node.getKey(idx)) {
			leafUpdate(new, node, idx, key, val)
		} else {
			leafInsert(new, node, idx+1, key, val)
		}
	case BNODE_NODE:
		nodeInsert(tree, new, node, idx, key, val)
	default:
		panic("плохая нода, айайай!")
	}
	return new
}

// nodeInsert это часть treeInsert для внутреннего узла
func nodeInsert(
	tree *BTree, new BNode, node BNode, idx uint16,
	key []byte, val []byte,
) {
	kptr := node.getPtr(idx)
	// Рекурсивная вставка в щегла(бля звучит пиздец стремно)
	knode := treeInsert(tree, tree.GetNode(kptr), key, val)
	// Поделить
	nsplit, split := nodeSplit3(knode)
	// Стираем ноду щегла
	tree.DelNode(kptr)
	// Обновляем пойнтеры
	nodeReplaceKidN(tree, new, node, idx, split[:nsplit]...)
}

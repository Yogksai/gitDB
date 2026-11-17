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

func checkKV(key []byte, val []byte) {
	assert(len(key) > 0 && len(key) <= BTREE_MAX_KEY_SIZE)
	assert(len(val) <= BTREE_MAX_VAL_SIZE)
}

// Insert вставляет новый ключ или обновляет существующий.
//
// По сравнению с treeInsert добавлена работа с корнем:
//   - если дерево пустое, создаём корень;
//   - если корень разделился, над ним появляется новый корень,
//     и дерево становится на уровень выше. Это ЕДИНСТВЕННЫЙ способ, которым
//     B+tree растёт в высоту, поэтому все листья всегда на одной глубине.
func (tree *BTree) Insert(key []byte, val []byte) {
	checkKV(key, val)
	if tree.Root == 0 {
		root := BNode(make([]byte, BTREE_PAGE_SIZE))
		root.setHeader(BNODE_LEAF, 2)

		nodeAppendKV(root, 0, 0, nil, nil)
		nodeAppendKV(root, 1, 0, key, val)
		tree.Root = tree.NewNode(root)
		return
	}

	node := treeInsert(tree, tree.GetNode(tree.Root), key, val)
	tree.DelNode(tree.Root)
	tree.storeRoot(node)
}

// storeRoot сохраняет новый корень. Если он больше страницы, делит его
// и добавляет над частями новый уровень

func (tree *BTree) storeRoot(node BNode) {
	nsplit, split := nodeSplit3(node)
	if nsplit > 1 {
		// Дерево становится глубже
		root := BNode(make([]byte, BTREE_PAGE_SIZE))
		root.setHeader(BNODE_NODE, nsplit)
		for i, knode := range split[:nsplit] {
			ptr, key := tree.NewNode(knode), knode.getKey(0)
			nodeAppendKV(root, uint16(i), ptr, key, nil)
		}
		tree.Root = tree.NewNode(root)
	} else {
		tree.Root = tree.NewNode(split[0])
	}
}

// Sentinel(пустышка) при создании первого корня мы вставили пустой ключ

// Get поиск по ключу
// Это тот же спуск, что и при вставке nodeLookupLE на каждом уровне,
// пока не дойдём до листа

func (tree *BTree) Get(key []byte) ([]byte, bool) {
	if tree.Root == 0 || len(key) == 0 {
		return nil, false
	}
	node := BNode(tree.GetNode(tree.Root))
	for {
		idx := nodeLookupLE(node, key)
		switch node.btype() {
		case BNODE_LEAF:
			if bytes.Equal(key, node.getKey(idx)) {
				return node.getVal(idx), true
			}
			return nil, false
		case BNODE_NODE:
			node = tree.GetNode(node.getPtr(idx))
		default:
			panic("bad node!")
		}
	}
}

// Удаление устроено как вставка, только вместо split делается мерж.

// Delete удаляет ключ и сообщает, был ли он в дереве
func (tree *BTree) Delete(key []byte) bool {
	if tree.Root == 0 || len(key) == 0 {
		return false // пустой ключ sentinel, его удалять не надо
	}
	updated := treeDelete(tree, tree.GetNode(tree.Root), key)
	if len(updated) == 0 {
		return false // not found
	}
	tree.DelNode(tree.Root)
	switch {
	case updated.btype() == BNODE_NODE && updated.nkeys() == 1:
		tree.Root = updated.getPtr(0) // урезать уровень дерева
	case updated.btype() == BNODE_NODE && updated.nkeys() == 0:
		tree.Root = 0
	default:
		tree.storeRoot(updated)
	}
	return true
}

func treeDelete(tree *BTree, node BNode, key []byte) BNode {
	idx := nodeLookupLE(node, key)
	switch node.btype() {
	case BNODE_LEAF:
		if !bytes.Equal(key, node.getKey(idx)) {
			return BNode{} // not found
		}
		new := BNode(make([]byte, BTREE_PAGE_SIZE))
		leafDelete(new, node, idx)
		return new
	case BNODE_NODE:
		return nodeDelete(tree, node, idx, key)
	default:
		panic("bad node!")
	}
}

func nodeDelete(tree *BTree, node BNode, idx uint16, key []byte) BNode {
	kptr := node.getPtr(idx)
	updated := treeDelete(tree, tree.GetNode(kptr), key)
	if len(updated) == 0 {
		return BNode{} // not found
	}
	tree.DelNode(kptr)

	new := BNode(make([]byte, 2*BTREE_PAGE_SIZE))
	// check for merging
	mergeDir, sibling := shouldMerge(tree, node, idx, updated)
	switch {
	case mergeDir < 0: // left
		merged := BNode(make([]byte, BTREE_PAGE_SIZE))
		nodeMerge(merged, sibling, updated)
		tree.DelNode(node.getPtr(idx - 1))
		nodeReplace2Kid(new, node, idx-1, tree.NewNode(merged), merged.getKey(0))
	case mergeDir > 0: // right
		merged := BNode(make([]byte, BTREE_PAGE_SIZE))
		nodeMerge(merged, updated, sibling)
		tree.DelNode(node.getPtr(idx + 1))
		nodeReplace2Kid(new, node, idx, tree.NewNode(merged), merged.getKey(0))
	case mergeDir == 0 && updated.nkeys() == 0:

		assert(node.nkeys() == 1 && idx == 0) // 1 empty child but no sibling
		new.setHeader(BNODE_NODE, 0)          // the parent becomes empty too
	case mergeDir == 0 && updated.nkeys() > 0: // no merge
		nsplit, split := nodeSplit3(updated)
		nodeReplaceKidN(tree, new, node, idx, split[:nsplit]...)
	}
	return new
}

// Режимы обновления, в sql три команды по разному относятся к уже существующей строке
//   - INSERT только добавляет
//   - UPDATE только меняет существующее
//   - UPSERT и то и то
const (
	MODE_UPSERT      = 0
	MODE_UPDATE_ONLY = 1
	MODE_INSERT_ONLY = 2
)

type UpdateReq struct {
	// что пришло
	Key  []byte
	Val  []byte
	Mode int
	// что получилось
	Added   bool   // ключа не было и его добавили
	Updated bool   // дерево поменялось (добавили или поменяли значение)
	Old     []byte // старое значение, нужно чтобы снести старые ключи индексов
}

// Update это Insert с режимом, возвращает поменялось ли дерево
// в книге предлагают протащить режим внутрь treeInsert, мне лень,
// поэтому сначала Get а потом обычный Insert, два спуска вместо одного но и хуй с ним
// если значение то же самое, дерево вообще не трогаем, нечего копировать ноды зря
func (tree *BTree) Update(req *UpdateReq) bool {
	old, exists := tree.Get(req.Key)
	switch {
	case req.Mode == MODE_UPDATE_ONLY && !exists:
		return false
	case req.Mode == MODE_INSERT_ONLY && exists:
		return false
	case exists && bytes.Equal(old, req.Val):
		return false
	}
	// копия обязательна, old смотрит в страницу которую Insert освободит
	if exists {
		req.Old = append([]byte{}, old...)
	}
	tree.Insert(req.Key, req.Val)
	req.Added = !exists
	req.Updated = true
	return true
}

// DeleteReq то же самое для удаления, старое значение нужно для индексов
type DeleteReq struct {
	Key []byte
	Old []byte
}

// Delete(key) оставил для тестов дерева, а это версия которая отдает старое значение
func (tree *BTree) Del(req *DeleteReq) bool {
	old, ok := tree.Get(req.Key)
	if !ok {
		return false
	}
	req.Old = append([]byte{}, old...)
	return tree.Delete(req.Key)
}

package btree

// для тех кто ходит по страницам снаружи, например VACUUM в kv копирует дерево в другой файл
// у листа детей нет, у внутренней ноды по ребенку на каждый ключ

func Kids(node []byte) []uint64 {
	switch BNode(node).btype() {
	case BNODE_LEAF:
		return nil
	case BNODE_NODE:
		kids := make([]uint64, BNode(node).nkeys())
		for i := range kids {
			kids[i] = BNode(node).getPtr(uint16(i))
		}
		return kids
	}
	panic("bad node!")
}

func SetKid(node []byte, idx int, ptr uint64) {
	BNode(node).setPtr(uint16(idx), ptr)
}

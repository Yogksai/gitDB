package btree

import (
	"bytes"
	"encoding/binary"
)

// Структура ноды (альцгеймер настигает)
//	| type | nkeys |  pointers  |  offsets   | key-values | unused |
//	|  2B  |  2B   | nkeys * 8B | nkeys * 2B |    ...     |        |

const (
	BNODE_NODE = 1 // Внутренние ноды чисто ключ:указатель
	BNODE_LEAF = 2 // Листья ключ:значения
)

func (node BNode) btype() uint16 {
	return binary.LittleEndian.Uint16(node[0:2])
}

func (node BNode) nkeys() uint16 {
	return binary.LittleEndian.Uint16(node[2:4])
}

func (node BNode) setHeader(btype uint16, nkeys uint16) {
	binary.LittleEndian.PutUint16(node[0:2], btype)
	binary.LittleEndian.PutUint16(node[2:4], nkeys)
}

// пойнтеры на щеглов
// i-й пойнтер лежит сразу за заголовком HEADER + 8*i.

func (node BNode) getPtr(idx uint16) uint64 {
	assert(idx < node.nkeys())
	pos := HEADER + 8*idx
	return binary.LittleEndian.Uint64(node[pos:])
}

func (node BNode) setPtr(idx uint16, val uint64) {
	assert(idx < node.nkeys())
	pos := HEADER + 8*idx
	binary.LittleEndian.PutUint64(node[pos:], val)
}

// Пиздатая идея, поскольку пары KV лежат вплотную, и найти
// n-ю пару можно посчитав оффсет относительно начала
//
// offset[i] это КОНЕЦ i-й пары (точнее, начало (i+1) ну ты понял короче)

func offsetPos(node BNode, idx uint16) uint16 {
	assert(1 <= idx && idx <= node.nkeys())
	return HEADER + 8*node.nkeys() + 2*(idx-1)
}

func (node BNode) getOffset(idx uint16) uint16 {
	if idx == 0 {
		return 0
		// Начало нулевой пары всегда 0, его хранить не надо
	}
	return binary.LittleEndian.Uint16(node[offsetPos(node, idx):])
}

func (node BNode) setOffset(idx uint16, offset uint16) {
	binary.LittleEndian.PutUint16(node[offsetPos(node, idx):], offset)
}

// kvPos позиция конкретной пары относительно начала узла
func (node BNode) kvPos(idx uint16) uint16 {
	assert(idx <= node.nkeys())
	return HEADER + 8*node.nkeys() + 2*node.nkeys() + node.getOffset(idx)
}

func (node BNode) getKey(idx uint16) []byte {
	assert(idx < node.nkeys())
	pos := node.kvPos(idx)
	klen := binary.LittleEndian.Uint16(node[pos:])
	return node[pos+4:][:klen]
}

// Значение лежит сразу после ключа
func (node BNode) getVal(idx uint16) []byte {
	assert(idx < node.nkeys())
	pos := node.kvPos(idx)
	klen := binary.LittleEndian.Uint16(node[pos+0:])
	vlen := binary.LittleEndian.Uint16(node[pos+2:])
	return node[pos+4+klen:][:vlen]
}

// nbytesсколько байт узла занято.
func (node BNode) nbytes() uint16 {
	return node.kvPos(node.nkeys())
}

// nodeLookupLE возвращает индекс последнего ключа, который <= ключа
// Для внутреннего узла это щегол, в чьем диапазоне лежит key
// Для листа это либо сам ключ, либо позиция, после которой его надо вставить

// Ключ 0 всегда <= key во внутреннем узле он скопирован из родителя,
// а в самом левом листе это пустышка(ну будет).

// сам поиск будет бинарным
func nodeLookupLE(node BNode, key []byte) uint16 {

	left, right := 0, int(node.nkeys())
	for left < right {
		middle := left + (right-left)/2
		if bytes.Compare(node.getKey(uint16(middle)), key) <= 0 {
			left = middle + 1
		} else {
			right = middle
		}
	}

	assert(left > 0) // ключ 0 всегда <= key
	return uint16(left - 1)
}

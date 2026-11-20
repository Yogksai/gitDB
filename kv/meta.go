package kv

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"GitDB/btree"
)

// мета страница, нулевая в файле
//
//	| sig | root_ptr | page_used | head_page | head_seq | tail_page | tail_seq | version |
//	| 16B |    8B    |    8B     |    8B     |    8B    |    8B     |    8B    |   8B    |
//
// 72 байта пишутся одним pwrite, это меньше сектора, так что запись атомарная
// (ну типа, большинство дисков так умеют)
const DB_SIG = "GitDBmetaPage003" // старые форматы не читаем

const META_SIZE = 72

func saveMeta(db *KV) []byte {
	var data [META_SIZE]byte
	copy(data[:16], DB_SIG)
	binary.LittleEndian.PutUint64(data[16:], db.tree.Root)
	binary.LittleEndian.PutUint64(data[24:], db.page.flushed)
	binary.LittleEndian.PutUint64(data[32:], db.free.headPage)
	binary.LittleEndian.PutUint64(data[40:], db.free.headSeq)
	binary.LittleEndian.PutUint64(data[48:], db.free.tailPage)
	binary.LittleEndian.PutUint64(data[56:], db.free.tailSeq)
	binary.LittleEndian.PutUint64(data[64:], db.version)
	return data[:]
}

func loadMeta(db *KV, data []byte) {
	db.tree.Root = binary.LittleEndian.Uint64(data[16:])
	db.page.flushed = binary.LittleEndian.Uint64(data[24:])
	db.free.headPage = binary.LittleEndian.Uint64(data[32:])
	db.free.headSeq = binary.LittleEndian.Uint64(data[40:])
	db.free.tailPage = binary.LittleEndian.Uint64(data[48:])
	db.free.tailSeq = binary.LittleEndian.Uint64(data[56:])
	db.version = binary.LittleEndian.Uint64(data[64:])
}

func readRoot(db *KV, fileSize int64) error {
	empty := fileSize == 0
	if !empty {
		if fileSize < btree.BTREE_PAGE_SIZE {
			return errors.New("bad meta page: file is too small")
		}
		// файл есть а мету ни разу не записали, упали на самом первом обновлении
		empty = bytes.Equal(db.mmap.chunks[0][:META_SIZE], make([]byte, META_SIZE))
	}
	if empty {
		// в списке всегда есть хотя бы одна нода, иначе куча крайних случаев
		// так что пустая база это мета + страница 1 под free list
		db.page.flushed = 1
		node := db.pageAppend(make([]byte, btree.BTREE_PAGE_SIZE))
		db.free.headPage = node
		db.free.tailPage = node
		return updateFile(db)
	}

	data := db.mmap.chunks[0][:META_SIZE]
	if string(data[:16]) != DB_SIG {
		return errors.New("bad signature: not a database file")
	}
	loadMeta(db, data)

	// мете тоже не доверяем на слово
	maxPages := uint64(fileSize / btree.BTREE_PAGE_SIZE)
	free := &db.free
	switch {
	case db.page.flushed < 2 || db.page.flushed > maxPages:
		return fmt.Errorf("bad meta page: %d pages used, file has %d", db.page.flushed, maxPages)
	case db.tree.Root >= db.page.flushed:
		return errors.New("bad meta page: root pointer out of range")
	case free.headPage == 0 || free.headPage >= db.page.flushed ||
		free.tailPage == 0 || free.tailPage >= db.page.flushed ||
		free.headSeq > free.tailSeq:
		return errors.New("bad meta page: invalid free list")
	}
	return nil
}

func updateRoot(db *KV) error {
	if err := pwriteFull(db.fd, saveMeta(db), 0); err != nil {
		return fmt.Errorf("write meta page: %w", err)
	}
	return nil
}

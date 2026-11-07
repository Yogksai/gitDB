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
//	| sig | root_ptr | page_used |
//	| 16B |    8B    |    8B     |
//
// 32 байта пишутся одним pwrite, а это меньше сектора, так что запись атомарная
// (ну типа, большинство дисков так умеют)
const DB_SIG = "GitDBmetaPage001"

func saveMeta(db *KV) []byte {
	var data [32]byte
	copy(data[:16], DB_SIG)
	binary.LittleEndian.PutUint64(data[16:], db.tree.Root)
	binary.LittleEndian.PutUint64(data[24:], db.page.flushed)
	return data[:]
}

func loadMeta(db *KV, data []byte) {
	db.tree.Root = binary.LittleEndian.Uint64(data[16:])
	db.page.flushed = binary.LittleEndian.Uint64(data[24:])
}

func readRoot(db *KV, fileSize int64) error {
	if fileSize == 0 {
		db.page.flushed = 1 // мету запишем при первом Set
		return nil
	}
	if fileSize < btree.BTREE_PAGE_SIZE {
		return errors.New("bad meta page: file is too small")
	}
	data := db.mmap.chunks[0][:32]
	if bytes.Equal(data, make([]byte, 32)) {
		// файл есть а мету ни разу не записали, упали на первом Set
		db.page.flushed = 1
		return nil
	}
	if string(data[:16]) != DB_SIG {
		return errors.New("bad signature: not a database file")
	}
	loadMeta(db, data)

	// мете тоже не доверяем на слово
	maxPages := uint64(fileSize / btree.BTREE_PAGE_SIZE)
	if db.page.flushed < 1 || db.page.flushed > maxPages {
		return fmt.Errorf("bad meta page: %d pages used, file has %d", db.page.flushed, maxPages)
	}
	if db.tree.Root >= db.page.flushed {
		return errors.New("bad meta page: root pointer out of range")
	}
	return nil
}

func updateRoot(db *KV) error {
	if err := pwriteFull(db.fd, saveMeta(db), 0); err != nil {
		return fmt.Errorf("write meta page: %w", err)
	}
	return nil
}

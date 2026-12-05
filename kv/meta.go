package kv

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/Yogksai/gitDB/btree"
)

// мета страница, нулевая в файле
//
//	| sig | root_ptr | page_used | head_page | head_seq | tail_page | tail_seq | version | snap_root |
//	| 16B |    8B    |    8B     |    8B     |    8B    |    8B     |    8B    |   8B    |    8B     |
//
// 80 байт пишутся одним pwrite, это меньше сектора, так что запись атомарная
// (ну типа, большинство дисков так умеют)
//
// snap_root (корень каталога: снимки, ветки, см catalog.go) появился в 004
// файлы 003 читаем, там снимков просто нет, а пишем уже 004
// подняли чтобы старый бинарник не открыл новый файл: про снимки он не знает,
// раздаст их страницы под свое и AS OF потом прочитает мусор
const DB_SIG = "GitDBmetaPage004"
const DB_SIG_003 = "GitDBmetaPage003"

const META_SIZE = 80

func saveMeta(db *KV) []byte {
	free := &db.free
	return encodeMeta(db.tree.Root, db.page.flushed, free.headPage, free.headSeq, free.tailPage, free.tailSeq, db.version, db.catalog.Root)
}

func encodeMeta(root, used, headPage, headSeq, tailPage, tailSeq, version, snapRoot uint64) []byte {
	var data [META_SIZE]byte
	copy(data[:16], DB_SIG)
	for i, field := range []uint64{root, used, headPage, headSeq, tailPage, tailSeq, version, snapRoot} {
		binary.LittleEndian.PutUint64(data[16+8*i:], field)
	}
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
	db.catalog.Root = 0
	if string(data[:16]) == DB_SIG {
		db.catalog.Root = binary.LittleEndian.Uint64(data[72:])
	}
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
	if sig := string(data[:16]); sig != DB_SIG && sig != DB_SIG_003 {
		return errors.New("bad signature: not a database file")
	}
	loadMeta(db, data)

	// мете тоже не доверяем на слово
	maxPages := uint64(fileSize / btree.BTREE_PAGE_SIZE)
	free := &db.free
	switch {
	case db.page.flushed < 2 || db.page.flushed > maxPages:
		return fmt.Errorf("bad meta page: %d pages used, file has %d", db.page.flushed, maxPages)
	case db.tree.Root >= db.page.flushed || db.catalog.Root >= db.page.flushed:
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

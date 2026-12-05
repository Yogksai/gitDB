package kv

import (
	"errors"
	"fmt"
	"os"
	"path"
	"syscall"

	"github.com/Yogksai/gitDB/btree"
)

// VACUUM, переписать базу в новый файл без мусора
//
// файл сам не уменьшается никогда, освобожденные страницы идут в free list и переиспользуются
// только внутри файла, после большого DROP TABLE файл так и остается толстым
//
// что нужно и что нет
//   - нужно все до чего можно дойти от корней: текущее дерево, другие ветки и снимки в окне (catalog.go)
//     общая страница копируется один раз (moved: старый номер -> новый), так история не раздуется
//   - открытая транзакция читает свой снимок, его страницы могут быть уже в free list
//     поэтому как в sqlite, пока открыта хоть одна транзакция VACUUM отказывает
//   - все остальное (free list и то что в нем, недостижимые страницы) в новый файл не идет
//
// порядок как у обычной записи
//  1. страницы в path.vacuum, fsync, мета, fsync
//  2. rename поверх старого файла, fsync папки
//
// вырубили свет до rename, старый файл целый, недописанный .vacuum удалит следующий Open
// после rename новый файл уже целиком на диске
// пока идет VACUUM мьютекс держим, новые транзакции ждут

var ErrVacuumBusy = errors.New("cannot VACUUM while other transactions are open, COMMIT or ROLLBACK them first")

type VacuumStats struct {
	PagesBefore uint64
	PagesAfter  uint64
}

func vacuumPath(dbPath string) string {
	return dbPath + ".vacuum"
}

func (db *KV) Vacuum() (VacuumStats, error) {
	db.mutex.Lock()
	defer db.mutex.Unlock()
	if len(db.ongoing) > 0 {
		return VacuumStats{}, ErrVacuumBusy
	}
	stats := VacuumStats{PagesBefore: db.page.flushed}

	tmp := vacuumPath(db.Path)
	os.Remove(tmp) // хвост от прошлого упавшего VACUUM
	fd, err := createFileSync(tmp)
	if err != nil {
		return stats, err
	}
	done := false
	defer func() {
		if !done {
			syscall.Close(fd)
			os.Remove(tmp)
		}
	}()
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return stats, fmt.Errorf("lock vacuum file: %w", err)
	}

	// 0 мета, 1 пустая нода free list (в списке всегда есть хоть одна нода, см readRoot), дальше дерево
	const FREE_LIST_PAGE = 1
	copier := pageCopier{read: db.pageRead, fd: fd, next: 2, moved: make([]uint64, db.page.flushed)}
	root, err := copier.copyRoot(db.tree.Root)
	if err != nil {
		return stats, err
	}
	snapRoot, err := vacuumCatalog(db, &copier)
	if err != nil {
		return stats, err
	}
	if err := pwriteFull(fd, make([]byte, btree.BTREE_PAGE_SIZE), FREE_LIST_PAGE*btree.BTREE_PAGE_SIZE); err != nil {
		return stats, err
	}
	if err := syscall.Fsync(fd); err != nil {
		return stats, err
	}
	meta := encodeMeta(root, copier.next, FREE_LIST_PAGE, 0, FREE_LIST_PAGE, 0, db.version, snapRoot)
	if err := pwriteFull(fd, meta, 0); err != nil {
		return stats, err
	}
	if err := syscall.Fsync(fd); err != nil {
		return stats, err
	}

	// мапим новый файл до rename, не вышло, значит ничего еще не поменяли
	// extendMmap мапит db.fd, поэтому fd переключаем до него (иначе замапится старый файл)
	oldMmap, oldFd := db.mmap, db.fd
	undo := func() {
		for _, chunk := range db.mmap.chunks {
			syscall.Munmap(chunk)
		}
		db.mmap, db.fd = oldMmap, oldFd
	}
	db.mmap.chunks, db.mmap.total = nil, 0
	db.fd = fd
	if err := extendMmap(db, int(copier.next*btree.BTREE_PAGE_SIZE)); err != nil {
		undo()
		return stats, err
	}
	if err := renameSync(tmp, db.Path); err != nil {
		undo()
		return stats, err
	}
	done = true

	// дальше только переключаемся, старый файл уже удален из папки
	// открытых транзакций нет, а строки из страниц таблицы копируют, так что старый mmap никто не держит
	for _, chunk := range oldMmap.chunks {
		syscall.Munmap(chunk)
	}
	syscall.Close(oldFd) // заодно отпускает flock старого файла, новый уже залочен
	loadMeta(db, meta)
	loadCatalog(db) // корни веток и общих точек в памяти еще со старыми номерами
	db.page.nappend = 0
	clear(db.page.updates)
	clear(db.page.fresh)
	db.page.reuse = db.page.reuse[:0]
	db.failed = false
	db.history = nil // конфликтовать не с кем, все транзакции закрыты
	db.free.SetMaxSeq()
	stats.PagesAfter = db.page.flushed
	return stats, nil
}

// снимки и ветки переезжают вместе с деревом, общие страницы копируются один раз (moved)
// каталог строим заново в памяти уже с новыми корнями и пишем следом
// старый копировать нельзя, там могут остаться снимки которые выпали из окна (trimCatalog
// уберет их только на следующем коммите), а их страницы давно отданы под другое
func vacuumCatalog(db *KV, copier *pageCopier) (uint64, error) {
	entries, err := catalogEntries(db, copier.copyRoot, func(ptr uint64) uint64 { return copier.moved[ptr] })
	if err != nil {
		return 0, err
	}
	var pages [][]byte
	catalog := btree.BTree{
		GetNode: func(ptr uint64) []byte { return pages[ptr-1] },
		NewNode: func(node []byte) uint64 {
			pages = append(pages, node)
			return uint64(len(pages))
		},
		DelNode: func(ptr uint64) { pages[ptr-1] = nil },
	}
	for _, entry := range entries {
		catalog.Insert(entry[0], entry[1])
	}
	// номера в памяти свои (с 1), поэтому и moved свой, а файл и счетчик общие
	memCopier := pageCopier{
		read: func(ptr uint64) []byte { return pages[ptr-1] },
		fd:   copier.fd, next: copier.next, moved: make([]uint64, len(pages)+1),
	}
	root, err := memCopier.copyRoot(catalog.Root)
	copier.next = memCopier.next
	return root, err
}

// копия дерева, номера новые и идут подряд
// родитель получает номер раньше детей, так при обходе по порядку ключей диск идет почти подряд
// moved это слайс по старым номерам, а не мапа: 8 байт на страницу файла против ~50 у мапы
// на 10гб файле это ~20мб вместо ~130мб, 0 значит еще не копировали (новые номера с 2)
type pageCopier struct {
	read  func(uint64) []byte
	fd    int
	next  uint64
	moved []uint64
}

// пустое дерево (корень 0) так и остается пустым
func (copier *pageCopier) copyRoot(ptr uint64) (uint64, error) {
	if ptr == 0 {
		return 0, nil
	}
	return copier.copy(ptr)
}

func (copier *pageCopier) copy(ptr uint64) (uint64, error) {
	if moved := copier.moved[ptr]; moved != 0 {
		return moved, nil
	}
	node := make([]byte, btree.BTREE_PAGE_SIZE)
	copy(node, copier.read(ptr))
	newPtr := copier.next
	copier.next++
	copier.moved[ptr] = newPtr
	for i, kid := range btree.Kids(node) {
		newKid, err := copier.copy(kid)
		if err != nil {
			return 0, err
		}
		btree.SetKid(node, i, newKid)
	}
	return newPtr, pwriteFull(copier.fd, node, int64(newPtr*btree.BTREE_PAGE_SIZE))
}

// rename атомарный, но сама запись о нем в папке тоже должна дойти до диска
func renameSync(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	dirFd, err := syscall.Open(path.Dir(to), os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return fmt.Errorf("open directory: %w", err)
	}
	defer syscall.Close(dirFd)
	return syscall.Fsync(dirFd)
}

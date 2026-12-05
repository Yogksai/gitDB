package kv

import (
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"sync"
	"syscall"

	"github.com/Yogksai/gitDB/btree"
)

// KV это ключ-значение поверх btree, которое живет в одном файле
// освобожденные страницы уходят в free list и потом переиспользуются
type KV struct {
	Path string
	fd   int
	tree btree.BTree
	free FreeList
	// файл замаплен кусками, старые куски не трогаем никогда (см extendMmap)
	mmap struct {
		total  int      // сколько замаплено, может быть больше файла
		chunks [][]byte // куски mmap
	}
	// страницы текущего обновления, которые еще не записаны
	page struct {
		flushed uint64            // сколько страниц уже в файле
		nappend uint64            // сколько из updates дописываются в конец
		updates map[uint64][]byte // все измененные страницы
		fresh   map[uint64]bool   // страницы дерева выданные в этом обновлении, на диске их еще никто не видел
		reuse   []uint64          // fresh страницы которые дерево уже выкинуло, их можно отдать сразу
	}
	failed bool // прошлое обновление упало, мету надо переписать

	// для параллельных транзакций
	version uint64        // растет на каждый коммит, лежит в мете
	ongoing []uint64      // версии транзакций которые сейчас открыты
	history []CommittedTX // что меняли недавние коммиты, для поиска конфликтов
	mutex   sync.Mutex    // Begin Commit Abort по одному

	// каталог, маленькое дерево рядом с основным, корень в мете (см catalog.go)
	// снимки для AS OF, ветки, окно снимков
	catalog   btree.BTree
	snapshots []uint64                 // версии в окне по возрастанию (snapshot.go)
	keep      int                      // сколько последних снимков хранить, KEEP_ALL все
	keepSaved bool                     // окно лежит в каталоге, а не просто стоит по умолчанию
	branch    string                   // текущая ветка, ее корень это tree.Root (branch.go)
	branchPin uint64                   // точка ответвления текущей, 0 значит ни с кем не делит страницы
	bases     map[branchPair]mergeBase // общая точка каждой пары веток (merge.go)
	headSnap  uint64                   // снимок последнего коммита текущей ветки, держим всегда
	settings  map[string]uint64        // настройки сверху (catalog.go)
	branches  map[string]branchRef     // остальные ветки
	ghosts    []ghostPin               // точки ответвления удаленных веток, пока их снимки в окне
}

var errKeyEmpty = errors.New("key must not be empty")
var errKeyTooLong = errors.New("key too long")
var errValTooLong = errors.New("value too long")

// в дереве кривой ключ это assert и паника, а юзеру надо нормальную ошибку
func checkLimits(key []byte, val []byte) error {
	switch {
	case len(key) == 0:
		return errKeyEmpty
	case len(key) > btree.BTREE_MAX_KEY_SIZE:
		return errKeyTooLong
	case len(val) > btree.BTREE_MAX_VAL_SIZE-1: // -1 под флаг в pending дереве транзакции
		return errValTooLong
	}
	return nil
}

// Раскладка файла, это просто массив страниц по 4кб
// нулевая страница это мета, там указатель на корень и сколько страниц занято
//
//	| meta | pages... | root | pages... | конец файла
//
// размер файла брать нельзя, после вырубания света размер (метаданные фс)
// может не совпасть с тем что реально записано, поэтому flushed храним в мете

// открывает или создает файл и делает fsync папки
// если файл только что создан, запись о нем в папке тоже надо скинуть на диск
func createFileSync(file string) (int, error) {
	dirFd, err := syscall.Open(path.Dir(file), os.O_RDONLY|syscall.O_DIRECTORY, 0o644)
	if err != nil {
		return -1, fmt.Errorf("open directory: %w", err)
	}
	defer syscall.Close(dirFd)

	fd, err := syscall.Open(file, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return -1, fmt.Errorf("open file: %w", err)
	}
	if err = syscall.Fsync(dirFd); err != nil {
		_ = syscall.Close(fd)
		return -1, fmt.Errorf("fsync directory: %w", err)
	}
	return fd, nil
}

func (db *KV) Open() (err error) {
	db.tree.GetNode = db.pageRead
	db.tree.NewNode = db.pageAlloc
	db.tree.DelNode = db.pageFree
	db.catalog.GetNode = db.pageRead
	db.catalog.NewNode = db.pageAlloc
	db.catalog.DelNode = db.pageFree
	db.free.get = db.pageRead
	db.free.new = db.pageAppend
	db.free.set = db.pageWrite
	db.page.updates = map[uint64][]byte{}
	db.page.fresh = map[uint64]bool{}

	fd, err := createFileSync(db.Path)
	if err != nil {
		return err
	}
	db.fd = fd
	defer func() {
		if err != nil {
			db.Close()
		}
	}()

	// в книге этого нет, но два процесса в одном файле его разъебут
	// LOCK_NB не ждем, сразу ошибка если занято
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("lock database: %w", err)
	}
	os.Remove(vacuumPath(db.Path)) // VACUUM упал до rename, старый файл целый, а это мусор

	var stat syscall.Stat_t
	if err := syscall.Fstat(fd, &stat); err != nil {
		return fmt.Errorf("stat: %w", err)
	}
	if err := extendMmap(db, int(stat.Size)); err != nil {
		return err
	}
	if err := readRoot(db, stat.Size); err != nil {
		return err
	}
	db.keep = KEEP_ALL // пока сверху не сказали сколько, ничего не выкидываем
	loadCatalog(db)
	db.free.SetMaxSeq() // освобожденное в прошлые разы уже можно брать
	return nil
}

// после Close слайсы из mmap читать нельзя, будет segfault, поэтому Get отдает копию
func (db *KV) Close() error {
	var err error
	for _, chunk := range db.mmap.chunks {
		err = errors.Join(err, syscall.Munmap(chunk))
	}
	db.mmap.chunks, db.mmap.total = nil, 0
	return errors.Join(err, syscall.Close(db.fd))
}

// простые операции, одна операция = одна транзакция

func (db *KV) Get(key []byte) ([]byte, bool) {
	var tx KVTX
	db.Begin(&tx)
	defer db.Abort(&tx)
	val, ok := tx.Get(key)
	if !ok {
		return nil, false
	}
	return append([]byte{}, val...), true
}

func (db *KV) Set(key []byte, val []byte) error {
	_, err := db.Update(&btree.UpdateReq{Key: key, Val: val, Mode: btree.MODE_UPSERT})
	return err
}

// возвращает поменялось ли что то, если нет то и писать на диск нечего
func (db *KV) Update(req *btree.UpdateReq) (bool, error) {
	var tx KVTX
	db.Begin(&tx)
	updated, err := tx.Update(req)
	if err != nil || !updated {
		db.Abort(&tx)
		return false, err
	}
	if err := db.Commit(&tx); err != nil {
		return false, err
	}
	return true, nil
}

func (db *KV) Del(req *btree.DeleteReq) (bool, error) {
	var tx KVTX
	db.Begin(&tx)
	if !tx.Del(req) {
		db.Abort(&tx)
		return false, nil
	}
	if err := db.Commit(&tx); err != nil {
		return false, err
	}
	return true, nil
}

// если запись упала, в памяти возвращаем старый корень, старое дерево на диске целое
// но на диске хз какая мета, поэтому перед следующей записью переписываем последнюю нормальную
func updateOrRevert(db *KV, meta []byte) error {
	if db.failed {
		if err := pwriteFull(db.fd, meta, 0); err != nil {
			revert(db, meta)
			return fmt.Errorf("rewrite meta page: %w", err)
		}
		if err := syscall.Fsync(db.fd); err != nil {
			revert(db, meta)
			return fmt.Errorf("fsync meta page: %w", err)
		}
		db.failed = false
	}
	err := updateFile(db)
	if err != nil {
		db.failed = true
		revert(db, meta)
	}
	return err
}

func revert(db *KV, meta []byte) {
	loadMeta(db, meta)
	db.page.nappend = 0
	clear(db.page.updates)
	clear(db.page.fresh)
	db.page.reuse = db.page.reuse[:0]
}

// две фазы, сначала ноды + fsync, потом мета + fsync
// иначе корень может попасть на диск раньше нод и после сбоя указывать на мусор
func updateFile(db *KV) error {
	if err := writePages(db); err != nil {
		return err
	}
	if err := syscall.Fsync(db.fd); err != nil {
		return err
	}
	if err := updateRoot(db); err != nil {
		return err
	}
	if err := syscall.Fsync(db.fd); err != nil {
		return err
	}
	// новая версия на диске, освобожденное в этом обновлении больше никому не нужно
	db.free.SetMaxSeq()
	return nil
}

// читаем через mmap, пишем через pwrite
// mremap может переехать по другому адресу и все старые слайсы станут мусором,
// поэтому на новую часть файла просто делаем еще один mmap, каждый вдвое больше

// страницу могли уже поменять в этом обновлении, поэтому сначала смотрим в updates
func (db *KV) pageRead(ptr uint64) []byte {
	if node, ok := db.page.updates[ptr]; ok {
		return node
	}
	return db.pageReadFile(ptr)
}

func (db *KV) pageReadFile(ptr uint64) []byte {
	assert(ptr < db.page.flushed)
	return mmapRead(ptr, db.mmap.chunks)
}

// читатель ходит со своей копией chunks, писатель в это время может добавить новый кусок
func mmapRead(ptr uint64, chunks [][]byte) []byte {
	start := uint64(0)
	for _, chunk := range chunks {
		end := start + uint64(len(chunk))/btree.BTREE_PAGE_SIZE
		if ptr < end {
			offset := btree.BTREE_PAGE_SIZE * (ptr - start)
			return chunk[offset : offset+btree.BTREE_PAGE_SIZE]
		}
		start = end
	}
	panic("bad ptr")
}

// домапить файл так, чтобы покрыть первые size байт
func extendMmap(db *KV, size int) error {
	if size <= db.mmap.total {
		return nil
	}
	alloc := max(db.mmap.total, 64<<20) // удваиваем
	for db.mmap.total+alloc < size {
		alloc *= 2
	}
	chunk, err := syscall.Mmap(
		db.fd, int64(db.mmap.total), alloc,
		syscall.PROT_READ, syscall.MAP_SHARED, // только читаем
	)
	if err != nil {
		return fmt.Errorf("mmap: %w", err)
	}
	db.mmap.total += alloc
	db.mmap.chunks = append(db.mmap.chunks, chunk)
	return nil
}

// новая страница получает номер сразу за концом файла, пока лежит в памяти
func (db *KV) pageAppend(node []byte) uint64 {
	ptr := db.page.flushed + db.page.nappend
	db.page.nappend++
	db.page.updates[ptr] = node
	return ptr
}

// для дерева, сначала то что выкинули в этом же обновлении, потом free list и только потом дописываем
func (db *KV) pageAlloc(node []byte) uint64 {
	var ptr uint64
	if last := len(db.page.reuse) - 1; last >= 0 {
		ptr, db.page.reuse = db.page.reuse[last], db.page.reuse[:last]
	} else if ptr = db.free.PopHead(); ptr == 0 {
		ptr = db.pageAppend(node)
	}
	db.page.updates[ptr] = node
	db.page.fresh[ptr] = true
	return ptr
}

// copy-on-write на каждое изменение делает новые копии узлов до корня, а старые выкидывает
// если старая копия родилась в этом же обновлении, ее никто кроме нас не видел,
// ни в одном закоммиченном дереве ее нет, значит можно сразу отдать под следующую копию
// раньше она шла в free list как все и ждала конца коммита, миллион изменений это миллионы
// страниц в памяти и в файле (см bigtx_test.go)
// то что уже лежит на диске идет в free list как раньше, его может читать старая транзакция
func (db *KV) pageFree(ptr uint64) {
	if !db.page.fresh[ptr] {
		db.free.PushTail(ptr)
		return
	}
	delete(db.page.fresh, ptr)
	db.page.reuse = append(db.page.reuse, ptr)
}

// fresh страницы которые так и не понадобились, отдаем в free list
// в updates они остались, так что запишутся вместе со всеми и номера в конце файла не будет дыр
func (db *KV) releaseReuse() {
	for _, ptr := range db.page.reuse {
		db.free.PushTail(ptr)
	}
	db.page.reuse = db.page.reuse[:0]
}

// для free list, ее ноды меняются на месте
// mmap только на чтение, поэтому копируем страницу в память и меняем копию
func (db *KV) pageWrite(ptr uint64) []byte {
	if node, ok := db.page.updates[ptr]; ok {
		return node
	}
	node := make([]byte, btree.BTREE_PAGE_SIZE)
	copy(node, db.pageReadFile(ptr))
	db.page.updates[ptr] = node
	return node
}

// пишем по возрастанию номеров, диску так приятнее
func writePages(db *KV) error {
	size := int(db.page.flushed+db.page.nappend) * btree.BTREE_PAGE_SIZE
	if err := extendMmap(db, size); err != nil {
		return err
	}
	ptrs := make([]uint64, 0, len(db.page.updates))
	for ptr := range db.page.updates {
		ptrs = append(ptrs, ptr)
	}
	slices.Sort(ptrs)
	for _, ptr := range ptrs {
		offset := int64(ptr * btree.BTREE_PAGE_SIZE)
		if err := pwriteFull(db.fd, db.page.updates[ptr], offset); err != nil {
			return err
		}
	}
	db.page.flushed += db.page.nappend
	db.page.nappend = 0
	clear(db.page.updates)
	clear(db.page.fresh)
	return nil
}

// pwrite может записать не все за раз, дописываем остаток
func pwriteFull(fd int, data []byte, offset int64) error {
	for len(data) > 0 {
		written, err := syscall.Pwrite(fd, data, offset)
		if err != nil {
			return err
		}
		data, offset = data[written:], offset+int64(written)
	}
	return nil
}

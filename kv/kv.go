package kv

import (
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"syscall"

	"GitDB/btree"
)

// KV это ключ-значение поверх btree, которое живет в одном файле
// две цели
//   - durability, после Set данные переживут вырубание света
//   - atomicity, после сбоя видно либо старую версию либо новую, без каши
//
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
	// раньше тут был просто список дописанных, но теперь страницы
	// переиспользуются по старым номерам, поэтому мапа номер -> содержимое
	page struct {
		flushed uint64            // сколько страниц уже в файле
		nappend uint64            // сколько из updates дописываются в конец
		updates map[uint64][]byte // все измененные страницы
	}
	failed bool // прошлое обновление упало, мету надо переписать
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
	case len(val) > btree.BTREE_MAX_VAL_SIZE:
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
	db.tree.DelNode = db.free.PushTail
	db.free.get = db.pageRead
	db.free.new = db.pageAppend
	db.free.set = db.pageWrite
	db.page.updates = map[uint64][]byte{}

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

func (db *KV) Get(key []byte) ([]byte, bool) {
	val, ok := db.tree.Get(key)
	if !ok {
		return nil, false
	}
	return append([]byte{}, val...), true
}

func (db *KV) Set(key []byte, val []byte) error {
	if err := checkLimits(key, val); err != nil {
		return err
	}
	meta := saveMeta(db) // запомнили состояние до, чтобы откатиться
	db.tree.Insert(key, val)
	return updateOrRevert(db, meta)
}

// Set с режимом, возвращает поменялось ли что то
func (db *KV) Update(key []byte, val []byte, mode int) (bool, error) {
	if err := checkLimits(key, val); err != nil {
		return false, err
	}
	meta := saveMeta(db)
	req := btree.UpdateReq{Key: key, Val: val, Mode: mode}
	if !db.tree.Update(&req) {
		return false, nil // ничего не поменялось, писать нечего
	}
	err := updateOrRevert(db, meta)
	return err == nil, err
}

// если ключа не было дерево не менялось, писать на диск нечего
func (db *KV) Del(key []byte) (bool, error) {
	meta := saveMeta(db)
	if !db.tree.Delete(key) {
		return false, nil
	}
	err := updateOrRevert(db, meta)
	return err == nil, err
}

// итератор по дереву для range запросов
func (db *KV) Seek(key []byte, cmp int) *btree.BIter {
	return db.tree.Seek(key, cmp)
}

// Что делать после ошибки записи или fsync
//
// читать дальше можно, просто делаем вид что обновления не было
// у нас copy-on-write, старое дерево лежит в старых страницах целое,
// так что хватает вернуть в памяти старый корень
//
// писать дальше опасно, если упал fsync меты то на диске хз какая мета, старая или новая
// следующий Set начнет писать страницы поверх хвоста упавшей попытки,
// а новая мета может ссылаться как раз на них, и сбой посередине все похерит
// поэтому перед следующим обновлением еще раз пишем последнюю нормальную мету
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
}

// Двухфазная запись
// новый корень ссылается на новые ноды, и если корень попадет на диск раньше нод,
// после сбоя он будет указывать на мусор
// порядок write() на диске НЕ совпадает с порядком вызовов, только fsync его навязывает
//
//  1. пишем новые ноды
//  2. fsync, ноды точно на диске
//  3. пишем мету с новым корнем
//  4. fsync, теперь можно говорить успех
//
// упали до 3, на диске старый корень, новые ноды просто мусор в конце файла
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

// Страницы читаем через mmap, а пишем через pwrite, это один и тот же page cache
//
// файл растет и mmap нужно больше, mremap может перетащить все по другому адресу,
// и все слайсы в старый кусок станут мусором. Поэтому старое не трогаем,
// а на новую часть файла делаем еще один mmap
// каждый новый кусок не меньше всех прошлых вместе, так кусков будет O(log размера)

// страницу могли уже поменять в этом обновлении, поэтому сначала смотрим в updates
func (db *KV) pageRead(ptr uint64) []byte {
	if node, ok := db.page.updates[ptr]; ok {
		return node
	}
	return db.pageReadFile(ptr)
}

func (db *KV) pageReadFile(ptr uint64) []byte {
	assert(ptr < db.page.flushed)
	start := uint64(0)
	for _, chunk := range db.mmap.chunks {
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

// для дерева, сначала пробуем free list и только если пусто дописываем
func (db *KV) pageAlloc(node []byte) uint64 {
	if ptr := db.free.PopHead(); ptr != 0 {
		db.page.updates[ptr] = node
		return ptr
	}
	return db.pageAppend(node)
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

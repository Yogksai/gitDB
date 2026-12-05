package kv

import (
	"bytes"
	"errors"
	"slices"
	"sort"

	"github.com/Yogksai/gitDB/btree"
)

// Параллельные транзакции
//
// читатели, каждая транзакция видит снимок базы на момент Begin
// с copy-on-write снимок это просто старый корень, его никто не меняет
// единственное, страницы старого дерева нельзя отдавать в free list, пока снимок кто то читает
//
// писатели, свои изменения транзакция копит в отдельном дереве в памяти (pending)
// на Commit под мьютексом проверяем конфликты и вливаем pending в основное дерево
// конфликт это когда кто то закоммитил ключ, который мы читали, уже после нашего Begin
// тогда наша транзакция могла принять решение по старым данным, валим ее, пусть повторит

type KVTX struct {
	db       *KV
	snapshot btree.BTree // основное дерево на момент Begin, только читаем
	version  uint64
	// изменения этой транзакции, ключ -> флаг + значение
	// флаг нужен чтобы помнить удаления, удаленный ключ это ключ с FLAG_DELETED
	pending btree.BTree
	done    bool
	reads   []KeyRange // что читали, для поиска конфликтов
	// OnCommit, вызывается в Commit под мьютексом, см SetCommitHook
	onCommit CommitHook
	readOnly bool // BeginAt, старая версия, писать некуда
}

// CommitHook получает номер версии которую сейчас закоммитят и основное дерево как оно есть
// (все прошлые коммиты уже внутри, параллельных нет, мьютекс держим мы)
// возвращает еще одну пару ключ-значение, она ляжет в дерево вместе с остальными изменениями
// дерево только читать, и долго тут не сидеть, пока хук работает все коммиты базы стоят
type CommitHook func(version uint64, committed *btree.BTree) (key []byte, val []byte, err error)

// нужно для gitdb_log, номер коммита и ссылка на прошлый коммит без чтения в транзакции,
// иначе любые две параллельные записи конфликтовали бы на последнем коммите
func (tx *KVTX) SetCommitHook(hook CommitHook) {
	tx.onCommit = hook
}

// диапазон ключей включительно, одиночный ключ это start == stop
type KeyRange struct {
	start []byte
	stop  []byte
}

type CommittedTX struct {
	version uint64
	writes  []KeyRange // по порядку
}

var ErrConflict = errors.New("transaction conflict, retry")

const (
	FLAG_DELETED = byte(1)
	FLAG_UPDATED = byte(2)
)

func (db *KV) Begin(tx *KVTX) {
	db.mutex.Lock()
	defer db.mutex.Unlock()
	db.begin(tx, db.tree.Root, db.version)
}

// под мьютексом, root и version это какое дерево видит транзакция (текущее или снимок)
func (db *KV) begin(tx *KVTX, root uint64, version uint64) {
	*tx = KVTX{db: db}

	tx.snapshot.Root = root
	chunks := db.mmap.chunks // копия слайса, писатель может дописать новый кусок, нам похуй
	tx.snapshot.GetNode = func(ptr uint64) []byte { return mmapRead(ptr, chunks) }
	tx.version = version
	db.ongoing = append(db.ongoing, tx.version)

	// pending живет просто в памяти, номер страницы это индекс+1 (0 значит пустое дерево)
	// старую копию узла обнуляем, иначе слайс держит каждую копию до конца транзакции
	// и миллион изменений это десятки гигов (см bigtx_test.go)
	// номера не переиспользуем, кто полезет по старому номеру получит nil и панику, а не чужой узел
	// поэтому писать в транзакцию пока по ней идет итератор нельзя, итератор ходит по старым номерам
	pages := [][]byte(nil)
	tx.pending.GetNode = func(ptr uint64) []byte {
		node := pages[ptr-1]
		assert(node != nil)
		return node
	}
	tx.pending.NewNode = func(node []byte) uint64 {
		pages = append(pages, node)
		return uint64(len(pages))
	}
	tx.pending.DelNode = func(ptr uint64) { pages[ptr-1] = nil }
}

func (db *KV) Commit(tx *KVTX) error {
	db.mutex.Lock()
	defer db.mutex.Unlock()
	if tx.pending.Root == 0 && tx.onCommit == nil {
		db.txDone(tx) // ничего не меняли
		return nil
	}
	// pending пустой, но хук есть: ручной коммит (gitdb_commit), данные уже в дереве, он кладет только строку лога
	if tx.readOnly {
		db.txDone(tx)
		return ErrReadOnly
	}
	if detectConflicts(db, tx) {
		db.txDone(tx)
		return ErrConflict
	}
	if err := runCommitHook(db, tx); err != nil {
		db.txDone(tx)
		return err
	}
	snapshot := tx.onCommit != nil // коммит попал в gitdb_log, его можно будет открыть через AS OF
	db.txDone(tx)

	meta := saveMeta(db)
	db.free.curVersion = db.version + 1
	db.free.oldestReader = db.oldestVersion()
	var writes []KeyRange
	for iter := tx.pending.Seek(nil, btree.CMP_GT); iter.Valid(); iter.Next() {
		key, val := iter.Deref()
		writes = append(writes, KeyRange{key, key})
		switch val[0] {
		case FLAG_DELETED:
			db.tree.Delete(key)
		case FLAG_UPDATED:
			db.tree.Insert(key, val[1:])
		default:
			panic("unreachable")
		}
	}
	if snapshot {
		addSnapshot(db, db.version+1)
	}
	trimCatalog(db)
	db.releaseReuse() // до записи, free list тоже меняется и должен попасть на диск
	db.version++
	if err := updateOrRevert(db, meta); err != nil {
		loadCatalog(db) // мета откатилась вместе с корнем каталога, память тоже назад
		return err
	}
	db.history = append(db.history, CommittedTX{db.version, writes})
	return nil
}

// пару от хука кладем в pending, дальше она едет в дерево как обычная запись
// итераторов по pending тут уже нет, так что писать в него можно
func runCommitHook(db *KV, tx *KVTX) error {
	if tx.onCommit == nil {
		return nil
	}
	key, val, err := tx.onCommit(db.version+1, &db.tree)
	if err != nil {
		return err
	}
	if err := checkLimits(key, val); err != nil {
		return err
	}
	tx.pending.Insert(key, append([]byte{FLAG_UPDATED}, val...))
	return nil
}

// pending просто выкидываем, основное дерево мы не трогали
func (db *KV) Abort(tx *KVTX) {
	db.mutex.Lock()
	defer db.mutex.Unlock()
	db.txDone(tx)
}

// убрать транзакцию из открытых и подрезать историю,
// коммиты старше самой старой открытой транзакции уже никому не помешают
func (db *KV) txDone(tx *KVTX) {
	assert(!tx.done)
	tx.done = true
	idx := slices.Index(db.ongoing, tx.version)
	assert(idx >= 0)
	db.ongoing = slices.Delete(db.ongoing, idx, idx+1)
	if len(db.ongoing) == 0 {
		db.history = db.history[:0]
		return
	}
	oldest := db.oldestTx()
	cut := 0
	for cut < len(db.history) && !versionBefore(oldest, db.history[cut].version) {
		cut++
	}
	db.history = slices.Delete(db.history, 0, cut)
}

// смотрим только коммиты после нашего Begin, история по версиям, идем с конца
func detectConflicts(db *KV, tx *KVTX) bool {
	for i := len(db.history) - 1; i >= 0; i-- {
		if !versionBefore(tx.version, db.history[i].version) {
			break
		}
		if rangesOverlap(tx.reads, db.history[i].writes) {
			return true
		}
	}
	return false
}

// writes отсортированы, так что для каждого чтения бинпоиском первый write который не левее
func rangesOverlap(reads []KeyRange, writes []KeyRange) bool {
	for _, read := range reads {
		i := sort.Search(len(writes), func(i int) bool {
			return bytes.Compare(writes[i].stop, read.start) >= 0
		})
		if i < len(writes) && bytes.Compare(writes[i].start, read.stop) <= 0 {
			return true
		}
	}
	return false
}

// ReadAll считать что транзакция прочитала все ключи: любой чужой коммит после ее Begin даст ErrConflict
// для операций над всей базой (ручной коммит, откат), им нужно чтобы под ними ничего не поменялось
func (tx *KVTX) ReadAll() {
	tx.reads = append(tx.reads, KeyRange{[]byte{}, bytes.Repeat([]byte{0xff}, 16)})
}

// самая старая открытая транзакция, историю коммитов для конфликтов режем по ней
func (db *KV) oldestTx() uint64 {
	oldest := db.version
	for _, version := range db.ongoing {
		if versionBefore(version, oldest) {
			oldest = version
		}
	}
	return oldest
}

// самый старый читатель для free list: транзакции, хранимые снимки, точки ответвления веток
// снимки и ветки в историю конфликтов не идут, иначе она бы не резалась никогда и жрала память
func (db *KV) oldestVersion() uint64 {
	oldest := db.oldestTx()
	pins := []uint64{db.branchesPin()}
	if len(db.snapshots) > 0 {
		pins = append(pins, db.snapshots[0])
	}
	for _, ghost := range db.ghosts {
		pins = append(pins, ghost.pin)
	}
	for _, pin := range pins {
		if pin != 0 && versionBefore(pin, oldest) {
			oldest = pin
		}
	}
	return oldest
}

// сначала свои изменения, потом снимок
func (tx *KVTX) Get(key []byte) ([]byte, bool) {
	tx.reads = append(tx.reads, KeyRange{key, key})
	val, ok := tx.pending.Get(key)
	switch {
	case ok && val[0] == FLAG_UPDATED:
		return val[1:], true
	case ok && val[0] == FLAG_DELETED:
		return nil, false
	case !ok:
		return tx.snapshot.Get(key)
	default:
		panic("unreachable")
	}
}

// то же что BTree.Update, только смотрит через tx.Get и пишет в pending
func (tx *KVTX) Update(req *btree.UpdateReq) (bool, error) {
	if err := checkLimits(req.Key, req.Val); err != nil {
		return false, err
	}
	old, exists := tx.Get(req.Key)
	switch {
	case req.Mode == btree.MODE_UPDATE_ONLY && !exists:
		return false, nil
	case req.Mode == btree.MODE_INSERT_ONLY && exists:
		return false, nil
	case exists && bytes.Equal(old, req.Val):
		return false, nil
	}
	if exists {
		req.Old = append([]byte{}, old...)
	}
	tx.pending.Insert(req.Key, append([]byte{FLAG_UPDATED}, req.Val...))
	req.Added = !exists
	req.Updated = true
	return true, nil
}

func (tx *KVTX) Del(req *btree.DeleteReq) bool {
	old, exists := tx.Get(req.Key)
	if !exists {
		return false
	}
	req.Old = append([]byte{}, old...)
	tx.pending.Insert(req.Key, []byte{FLAG_DELETED})
	return true
}

// range чтение, весь диапазон идет в reads, иначе фантомы
// (кто то вставил новый ключ в диапазон который мы сканили, а мы не заметили)
func (tx *KVTX) Seek(key1 []byte, cmp1 int, key2 []byte, cmp2 int) *CombinedIter {
	low, high := key1, key2
	if bytes.Compare(low, high) > 0 {
		low, high = high, low
	}
	tx.reads = append(tx.reads, KeyRange{low, high})
	dir := +1
	if cmp1 < 0 {
		dir = -1
	}
	iter := &CombinedIter{
		top: tx.pending.Seek(key1, cmp1),
		bot: tx.snapshot.Seek(key1, cmp1),
		dir: dir,
	}
	iter.settle()
	return iter
}

// CombinedIter идет по двум деревьям сразу как merge в mergesort
// top это pending (свои изменения), bot это снимок
// на одинаковом ключе top главнее, удаленные в top ключи пропускаем
type CombinedIter struct {
	top *btree.BIter
	bot *btree.BIter
	dir int // +1 вперед, -1 назад
	cur int // где текущий ключ, битами, 0 нигде, 1 top, 2 bot, 3 оба (ключи равны)
}

func (iter *CombinedIter) pick() int {
	topValid, botValid := iter.top.Valid(), iter.bot.Valid()
	switch {
	case !topValid && !botValid:
		return 0
	case topValid && !botValid:
		return 1
	case !topValid && botValid:
		return 2
	}
	topKey, _ := iter.top.Deref()
	botKey, _ := iter.bot.Deref()
	switch result := bytes.Compare(topKey, botKey) * iter.dir; {
	case result < 0:
		return 1
	case result > 0:
		return 2
	default:
		return 3
	}
}

// выбрать текущий ключ, удаленные пропустить
func (iter *CombinedIter) settle() {
	for {
		iter.cur = iter.pick()
		if iter.cur&1 == 0 {
			return
		}
		if _, val := iter.top.Deref(); val[0] != FLAG_DELETED {
			return
		}
		iter.advance()
	}
}

func (iter *CombinedIter) advance() {
	step := func(it *btree.BIter) {
		if iter.dir > 0 {
			it.Next()
		} else {
			it.Prev()
		}
	}
	if iter.cur&1 != 0 {
		step(iter.top)
	}
	if iter.cur&2 != 0 {
		step(iter.bot)
	}
}

func (iter *CombinedIter) Valid() bool {
	return iter.cur != 0
}

// Next двигается в ту сторону куда смотрит итератор, Prev не нужен
func (iter *CombinedIter) Next() {
	iter.advance()
	iter.settle()
}

func (iter *CombinedIter) Deref() ([]byte, []byte) {
	if iter.cur&1 != 0 {
		key, val := iter.top.Deref()
		return key, val[1:] // без флага
	}
	return iter.bot.Deref()
}

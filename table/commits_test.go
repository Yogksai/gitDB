package table

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Yogksai/gitDB/btree"
)

type commitRow struct {
	id, parent              int64
	hash, message, changes  string
	added, updated, deleted int64
}

func readLog(t *testing.T, db *DB) []commitRow {
	t.Helper()
	var tx DBTX
	db.Begin(&tx)
	defer db.Abort(&tx)
	sc := Scanner{Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE}
	if err := tx.Scan("gitdb_log", &sc); err != nil {
		t.Fatal(err)
	}
	var log []commitRow
	for ; sc.Valid(); sc.Next() {
		var rec Record
		if err := sc.Deref(&rec); err != nil {
			t.Fatal(err)
		}
		log = append(log, commitRow{
			id: rec.Get("id").I64, parent: rec.Get("parent").I64,
			hash: string(rec.Get("hash").Str), message: string(rec.Get("message").Str),
			changes: string(rec.Get("changes").Str),
			added:   rec.Get("rows_added").I64, updated: rec.Get("rows_updated").I64,
			deleted: rec.Get("rows_deleted").I64,
		})
	}
	return log
}

// каждый коммит ссылается на прошлый, id растут, хеши разные
func checkChain(t *testing.T, log []commitRow) {
	t.Helper()
	hashes := map[string]bool{}
	for i, row := range log {
		wantParent := int64(0)
		if i > 0 {
			wantParent = log[i-1].id
		}
		if row.parent != wantParent || row.id <= wantParent {
			t.Fatalf("коммит %d: parent %d, ждали %d", row.id, row.parent, wantParent)
		}
		if len(row.hash) != 16 || hashes[row.hash] {
			t.Fatalf("коммит %d: кривой или повторный hash %q", row.id, row.hash)
		}
		hashes[row.hash] = true
	}
}

func TestCommitLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openDB(t, path)

	if err := db.TableNew(usersDef()); err != nil {
		t.Fatal(err)
	}
	var tx DBTX
	db.Begin(&tx)
	tx.AddMessage("insert three\n")
	for i := int64(1); i <= 3; i++ {
		tx.Insert("users", user(i, "u", 20))
	}
	if err := db.Commit(&tx); err != nil {
		t.Fatal(err)
	}
	// тот же tx заново, прошлые счетчики не должны протечь (так делает csv импорт)
	db.Begin(&tx)
	tx.Update("users", user(1, "new", 30))
	tx.Delete("users", *(&Record{}).AddInt64("id", 2))
	if err := db.Commit(&tx); err != nil {
		t.Fatal(err)
	}
	if err := db.IndexNew("users", []string{"age"}, false); err != nil {
		t.Fatal(err)
	}
	if err := db.TableDrop("users"); err != nil {
		t.Fatal(err)
	}

	want := []commitRow{
		{changes: "users: create table"},
		{changes: "users: +3", added: 3, message: "insert three"},
		{changes: "users: ~1 -1", updated: 1, deleted: 1},
		{changes: "users: create index (age)"},
		{changes: "users: drop table"},
	}
	check := func(log []commitRow) {
		t.Helper()
		if len(log) != len(want) {
			t.Fatalf("в логе %d коммитов, ждали %d: %+v", len(log), len(want), log)
		}
		for i, row := range log {
			w := want[i]
			if row.changes != w.changes || row.added != w.added || row.updated != w.updated ||
				row.deleted != w.deleted || row.message != w.message {
				t.Fatalf("коммит %d: %+v, ждали %+v", i, row, w)
			}
		}
		checkChain(t, log)
	}
	check(readLog(t, db))

	// после переоткрытия лог на месте и новый коммит цепляется к последнему
	db.Close()
	db = openDB(t, path)
	defer db.Close()
	if err := db.TableNew(usersDef()); err != nil {
		t.Fatal(err)
	}
	want = append(want, commitRow{changes: "users: create table"})
	check(readLog(t, db))
}

// откат, только чтение и вставка дубля коммитов не оставляют
func TestCommitLogNothingChanged(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	db.TableNew(usersDef())
	db.Insert("users", user(1, "a", 1))
	before := len(readLog(t, db))

	var tx DBTX
	db.Begin(&tx)
	tx.Insert("users", user(2, "b", 2))
	db.Abort(&tx)

	db.Begin(&tx)
	tx.Get("users", (&Record{}).AddInt64("id", 1))
	if err := db.Commit(&tx); err != nil {
		t.Fatal(err)
	}
	if ok, _ := db.Insert("users", user(1, "dup", 1)); ok {
		t.Fatal("дубль вставился")
	}
	if after := len(readLog(t, db)); after != before {
		t.Fatalf("коммитов было %d, стало %d", before, after)
	}
}

func TestCommitLogReadOnly(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	db.TableNew(usersDef())

	row := *(&Record{}).AddInt64("id", 1).AddInt64("parent", 0)
	if _, err := db.Insert("gitdb_log", row); err == nil {
		t.Fatal("вставка в gitdb_log прошла")
	}
	if _, err := db.Update("gitdb_log", row); err == nil {
		t.Fatal("изменение gitdb_log прошло") // удалять можно, это чистка истории (ql TestTruncateLog)
	}
	if err := db.IndexNew("gitdb_log", []string{"time"}, false); err == nil {
		t.Fatal("индекс на gitdb_log создался")
	}
	if err := db.TableDrop("gitdb_log"); err == nil {
		t.Fatal("gitdb_log удалился")
	}
	tdef := usersDef()
	tdef.Name = "gitdb_mine"
	if err := db.TableNew(tdef); err == nil {
		t.Fatal("создалась таблица с системным префиксом gitdb_")
	}
}

// параллельные записи в разные строки не конфликтуют из за лога, цепочка не рвется
func TestCommitLogConcurrent(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	db.TableNew(usersDef())

	const writers = 20
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := db.Insert("users", user(int64(i), "w", 1)); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	log := readLog(t, db)
	if len(log) != writers+1 {
		t.Fatalf("в логе %d коммитов, ждали %d", len(log), writers+1)
	}
	checkChain(t, log)
}

func TestCommitLogClip(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	db.TableNew(usersDef())
	var tx DBTX
	db.Begin(&tx)
	tx.AddMessage(strings.Repeat("ы", MAX_MESSAGE)) // по 2 байта, точно не влезет
	tx.Insert("users", user(1, "a", 1))
	if err := db.Commit(&tx); err != nil {
		t.Fatal(err)
	}
	log := readLog(t, db)
	message := log[len(log)-1].message
	if len(message) > MAX_MESSAGE || !strings.HasSuffix(message, "ы...") {
		t.Fatalf("сообщение не обрезалось нормально: %d байт", len(message))
	}
}

// длинный BEGIN блок не копит текст всех запросов в памяти
func TestCommitMessageBounded(t *testing.T) {
	var tx DBTX
	for range 100000 {
		tx.AddMessage("insert into users values (1, 'aaaaaaaaaaaaaaaaaaaa', 1);")
	}
	tx.AddMessage(strings.Repeat("x", 16<<20))
	if len(tx.message) > MAX_MESSAGE {
		t.Fatalf("сообщение выросло до %d байт", len(tx.message))
	}
}

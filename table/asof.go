package table

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Yogksai/gitDB/btree"
	"github.com/Yogksai/gitDB/kv"
)

// AS OF, чтение базы как она была после коммита из gitdb_log
//
// снимок держит kv (kv/snapshot.go), тут только обертка:
//   - транзакция на снимке видит и схемы того времени, @table читается из того же дерева,
//     так что таблица которую потом удалили видна, а индекс созданный потом нет
//   - сколько последних коммитов хранить, лежит в @meta keep_commits, kv узнает при Open

const KEEP_KEY = "keep_commits"

// по умолчанию последние 100 коммитов, это ~16кб на коммит из одной строки,
// но большой DELETE держит все свои страницы пока не пройдут еще 100 коммитов
const KEEP_DEFAULT = 100

// FormatKeep 100, 0 или all
func FormatKeep(keep int) string {
	if keep == kv.KEEP_ALL {
		return "all"
	}
	return strconv.Itoa(keep)
}

// ParseKeep число >= 0, all (хранить все) или default
func ParseKeep(text string) (int, error) {
	switch strings.ToLower(text) {
	case "all":
		return kv.KEEP_ALL, nil
	case "default":
		return KEEP_DEFAULT, nil
	}
	keep, err := strconv.Atoi(text)
	if err != nil || keep < 0 {
		return 0, fmt.Errorf("invalid value for gitdb.keep_commits: %q, expected a number >= 0 or all", text)
	}
	return keep, nil
}

// при Open, до любого коммита (снос после DROP TABLE тоже коммитит и режет окно)
func (db *DB) loadKeep() error {
	keep, err := db.KeepCommits()
	if err != nil {
		return err
	}
	db.kv.SetKeep(keep)
	return nil
}

func (db *DB) KeepCommits() (int, error) {
	var tx DBTX
	db.Begin(&tx)
	defer db.Abort(&tx)
	rec := (&Record{}).AddStr("key", []byte(KEEP_KEY))
	ok, err := dbGet(&tx, TDEF_META, rec)
	if err != nil || !ok {
		return KEEP_DEFAULT, err
	}
	return int(int64(binary.LittleEndian.Uint64(rec.Get("val").Str))), nil
}

// SetKeepCommits сохраняет окно и сразу отдает его kv
// уменьшили, значит выпавшие снимки пропадают сразу, их страницы пойдут в дело
func (db *DB) SetKeepCommits(keep int) error {
	if keep < 0 && keep != kv.KEEP_ALL {
		return fmt.Errorf("bad keep_commits: %d", keep)
	}
	rec := (&Record{}).
		AddStr("key", []byte(KEEP_KEY)).
		AddStr("val", binary.LittleEndian.AppendUint64(nil, uint64(int64(keep))))
	_, err := db.update(func(tx *DBTX) (bool, error) {
		return dbUpdate(tx, TDEF_META, *rec, btree.MODE_UPSERT)
	})
	if err != nil {
		return err
	}
	db.kv.SetKeep(keep)
	return nil
}

// BeginAt транзакция только на чтение, видит базу после коммита id из gitdb_log
func (db *DB) BeginAt(tx *DBTX, id int64) error {
	*tx = DBTX{db: db, tables: map[string]*TableDef{}}
	err := db.kv.BeginAt(&tx.kv, uint64(id))
	if errors.Is(err, kv.ErrNoSnapshot) {
		return db.noSnapshotError(id)
	}
	return err
}

// почему коммит не открыть, чтобы было понятно что делать
func (db *DB) noSnapshotError(id int64) error {
	if ok, err := db.Get("gitdb_log", (&Record{}).AddInt64("id", id)); err != nil || !ok {
		return fmt.Errorf("commit %d not found in gitdb_log", id)
	}
	keep, _ := db.KeepCommits()
	switch keep {
	case 0:
		return fmt.Errorf("commit %d is not kept, history is off (SET gitdb.keep_commits = 100 turns it on)", id)
	case kv.KEEP_ALL:
		return fmt.Errorf("commit %d is not kept, it fell out of a smaller window earlier", id)
	}
	return fmt.Errorf("commit %d is not kept, AS OF can read only the last %d commits (SET gitdb.keep_commits)", id, keep)
}

// ResolveCommit id коммита по hash или его началу (от 4 символов, как в git)
func (db *DB) ResolveCommit(hash string) (int64, error) {
	hash = strings.ToLower(hash)
	if len(hash) < 4 {
		return 0, fmt.Errorf("commit hash %q is too short, need at least 4 characters", hash)
	}
	var tx DBTX
	db.Begin(&tx)
	defer db.Abort(&tx)
	sc := Scanner{Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE}
	if err := dbScan(&tx, TDEF_COMMIT, &sc); err != nil {
		return 0, err
	}
	found := int64(-1)
	for ; sc.Valid(); sc.Next() {
		var rec Record
		if err := sc.Deref(&rec); err != nil {
			return 0, err
		}
		if !strings.HasPrefix(string(rec.Get("hash").Str), hash) {
			continue
		}
		if found >= 0 {
			return 0, fmt.Errorf("commit hash %q is ambiguous, give more characters", hash)
		}
		found = rec.Get("id").I64
	}
	if found < 0 {
		return 0, fmt.Errorf("commit %q not found in gitdb_log", hash)
	}
	return found, nil
}

package table

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Ручные коммиты, как в Dolt (TRADEOFFS 13)
//
// транзакция и коммит в истории это разные вещи:
//   - транзакция: данные не пропадут при падении, каждый запрос сразу на диске (рабочая копия ветки)
//   - коммит: точка в истории с сообщением, строка в gitdb_log и снимок для AS OF, diff и отката
//
// режим в каталоге kv, один на всю базу:
//   - auto: коммит на каждую транзакцию которая поменяла таблицы, как было раньше
//   - manual: коммит только по CALL gitdb_commit('сообщение'), остальное копится в рабочей копии
//
// что не закоммичено, это diff "снимок последнего коммита ветки -> рабочая копия", тот же что у коммитов
// снимок последнего коммита kv держит всегда, даже при keep_commits = 0 (kv/snapshot.go cutWindow)
// у каждой ветки своя рабочая копия (ее дерево), checkout незакоммиченное не теряет

const (
	COMMIT_MODE_SETTING = "commit_mode"
	COMMIT_AUTO         = "auto"
	COMMIT_MANUAL       = "manual"
)

// индекс это значение в каталоге, 0 значит еще не записан
var commitModes = []string{"", COMMIT_AUTO, COMMIT_MANUAL}

var ErrNothingToCommit = errors.New("nothing to commit, no changes since the last commit")

func (db *DB) CommitMode() string {
	val, ok := db.kv.Setting(COMMIT_MODE_SETTING)
	if !ok || val == 0 || val >= uint64(len(commitModes)) {
		return COMMIT_AUTO
	}
	return commitModes[val]
}

func (db *DB) SetCommitMode(mode string) error {
	i := slices.Index(commitModes, strings.ToLower(mode))
	if i <= 0 {
		return fmt.Errorf("invalid value for gitdb.commit_mode: %q, expected manual or auto", mode)
	}
	return db.kv.SaveSetting(COMMIT_MODE_SETTING, uint64(i))
}

// при Open, режим еще не записан: новая база получает NewCommitMode (по умолчанию manual),
// а база до ручных коммитов auto, чтобы ее история не оборвалась
// не записан это и есть auto, так что пишем только manual, и сразу: иначе новая база
// после первой таблицы без коммита при следующем Open стала бы "старой"
func (db *DB) loadCommitMode() error {
	if _, ok := db.kv.Setting(COMMIT_MODE_SETTING); ok || db.NewCommitMode == COMMIT_AUTO {
		return nil
	}
	fresh, err := db.isFresh()
	if err != nil || !fresh {
		return err
	}
	return db.SetCommitMode(COMMIT_MANUAL)
}

// ни таблиц, ни коммитов, ни веток
func (db *DB) isFresh() (bool, error) {
	if len(db.kv.Branches()) > 1 {
		return false, nil
	}
	var tx DBTX
	db.Begin(&tx)
	defer db.Abort(&tx)
	names, err := tableNames(&tx)
	if err != nil || len(names) > 0 {
		return false, err
	}
	last, err := lastLogID(&tx)
	return last == 0, err
}

// последний коммит ветки, от него считается что не закоммичено, 0 если коммитов нет
// tx на этой ветке, нужна только базам до ручных коммитов: там kv снимок последнего коммита не отмечал
func (db *DB) headCommit(tx *DBTX, branch string) (int64, error) {
	snap, err := db.kv.HeadSnapshot(branch)
	if err != nil {
		return 0, branchError(branch, err)
	}
	if snap != 0 {
		return int64(snap), nil
	}
	return lastLogID(tx)
}

// HeadCommit последний коммит текущей ветки
func (db *DB) HeadCommit() (int64, error) {
	var tx DBTX
	db.Begin(&tx)
	defer db.Abort(&tx)
	return db.headCommit(&tx, db.CurrentBranch())
}

// Status что не закоммичено в текущей ветке, по таблицам, строк не больше limit на таблицу
func (db *DB) Status(limit int) ([]TableDiff, error) {
	var tx DBTX
	db.Begin(&tx)
	defer db.Abort(&tx)
	// ветку читаем после Begin: пока транзакция открыта, checkout не пройдет
	return db.statusTX(&tx, db.CurrentBranch(), limit)
}

// diff последнего коммита ветки и того, что видит tx
// gitdb_log тоже сравниваем: в manual чистка лога это обычное незакоммиченное изменение
func (db *DB) statusTX(tx *DBTX, branch string, limit int) ([]TableDiff, error) {
	head, err := db.headCommit(tx, branch)
	if err != nil {
		return nil, err
	}
	var base *DBTX
	if head != 0 {
		base = &DBTX{}
		if err := db.BeginAt(base, head); err != nil {
			return nil, fmt.Errorf("last commit %d of branch %q: %w", head, branch, err)
		}
		defer db.Abort(base)
	}
	return diffAll(base, tx, limit, base != nil)
}

func (db *DB) isDirty(branch string) (bool, error) {
	var tx DBTX
	if err := db.BeginBranch(&tx, branch); err != nil {
		return false, err
	}
	defer db.Abort(&tx)
	diffs, err := db.statusTX(&tx, branch, 0)
	return len(diffs) > 0, err
}

// CommitChanges ручной коммит всего незакоммиченного в текущей ветке, возвращает id коммита
// данные уже в дереве, коммит кладет только строку лога (хук) и снимок
// счетчики в строке лога считает diff, а не транзакции: в manual их было много и разных
// ReadAll: если между подсчетом и коммитом кто то записал, конфликт, а не коммит с неверными счетчиками
func (db *DB) CommitChanges(message string) (int64, error) {
	message = strings.TrimSpace(message)
	if message == "" {
		return 0, errors.New("commit message is empty")
	}
	var tx DBTX
	db.Begin(&tx)
	tx.kv.ReadAll()
	diffs, err := db.statusTX(&tx, db.CurrentBranch(), 0)
	if err == nil && len(diffs) == 0 {
		err = ErrNothingToCommit
	}
	if err != nil {
		db.Abort(&tx)
		return 0, err
	}
	for _, diff := range diffs {
		changes := tx.changesOf(diff.Name)
		switch diff.Status {
		case TABLE_ADDED:
			changes.ddl = append(changes.ddl, "create table")
		case TABLE_REMOVED:
			changes.ddl = append(changes.ddl, "drop table")
		}
		changes.ddl = append(changes.ddl, diff.IndexChanges...)
		changes.added, changes.updated, changes.deleted = int64(diff.Added), int64(diff.Changed), int64(diff.Removed)
	}
	tx.explicit = true
	tx.AddMessage(message)
	if err := db.Commit(&tx); err != nil {
		return 0, err
	}
	return tx.commitID, nil
}

// diff всех пользовательских таблиц (и лога, если withLog) между двумя версиями
// from nil значит пустая база; таблицы без изменений не попадают
func diffAll(txFrom, txTo *DBTX, limit int, withLog bool) ([]TableDiff, error) {
	names, err := tableNames(txTo)
	if err != nil {
		return nil, err
	}
	if txFrom != nil {
		old, err := tableNames(txFrom)
		if err != nil {
			return nil, err
		}
		names = append(names, old...)
		slices.Sort(names)
		names = slices.Compact(names)
	}
	if withLog {
		names = append(names, TDEF_COMMIT.Name)
	}
	var tables []TableDiff
	for _, name := range names {
		diff, err := diffTX(txFrom, txTo, name, limit)
		if err != nil {
			return nil, err
		}
		if diff.Status != TABLE_CHANGED || diff.Total > 0 || diff.Err != "" || len(diff.IndexChanges) > 0 {
			tables = append(tables, diff)
		}
	}
	return tables, nil
}

// индексы которые появились или пропали между from и to, текстом как в логе: create index (year)
// пропасть индекс может только при откате (DROP INDEX нет). pk приклеен к концу каждого индекса, его не показываем
func indexChanges(from, to *TableDef) []string {
	return append(indexesOnlyIn(to, from, "create"), indexesOnlyIn(from, to, "drop")...)
}

func indexesOnlyIn(a, b *TableDef, verb string) []string {
	var out []string
	for i := 1; i < len(a.Indexes); i++ {
		if slices.ContainsFunc(b.Indexes, func(index []string) bool { return slices.Equal(index, a.Indexes[i]) }) {
			continue
		}
		cols := a.Indexes[i]
		for len(cols) > 1 && slices.Contains(a.Indexes[0], cols[len(cols)-1]) {
			cols = cols[:len(cols)-1]
		}
		kind := verb + " index"
		if a.UniqueLen(i) > 0 {
			kind = verb + " unique index"
		}
		out = append(out, fmt.Sprintf("%s (%s)", kind, strings.Join(cols, ", ")))
	}
	return out
}

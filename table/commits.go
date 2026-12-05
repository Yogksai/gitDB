package table

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Yogksai/gitDB/btree"
)

// История коммитов, первый шаг к git для базы
//
// каждая транзакция которая поменяла пользовательские таблицы оставляет строку в gitdb_log
//   - id это номер версии kv, которую дал этот коммит (растет на каждый kv коммит, поэтому с дырками,
//     служебные коммиты вроде сноса после DROP TABLE тоже двигают версию, но в лог не попадают)
//   - parent id прошлого коммита в логе, 0 у самого первого
//   - hash это sha1 от хеша родителя и содержимого, как в git, поменяешь старый коммит и поедут все после
//
// строку собирает хук внутри kv.Commit (kv.SetCommitHook), под мьютексом коммитов
// там последний коммит читается прямо из основного дерева, без чтения в транзакции
// если читать его в транзакции, две параллельные записи даже в разные таблицы
// конфликтовали бы друг с другом на последней строке лога
// строка едет в дерево вместе с данными, так что либо есть и данные и коммит, либо ничего
//
// прочитать базу как она была после коммита можно через AS OF, снимки держит kv (kv/snapshot.go)

var TDEF_COMMIT = &TableDef{
	Name:     "gitdb_log",
	Types:    []uint32{TYPE_INT64, TYPE_INT64, TYPE_BYTES, TYPE_BYTES, TYPE_BYTES, TYPE_INT64, TYPE_INT64, TYPE_INT64, TYPE_BYTES},
	Cols:     []string{"id", "parent", "hash", "time", "message", "rows_added", "rows_updated", "rows_deleted", "changes"},
	Indexes:  [][]string{{"id"}},
	Prefixes: []uint32{3},
}

const COMMIT_TIME_FORMAT = "2006-01-02 15:04:05"

// значение в дереве максимум ~3000 байт, вся строка коммита должна влезть с запасом
const (
	MAX_MESSAGE = 800
	MAX_CHANGES = 1200
)

// что транзакция сделала с одной таблицей
type tableChanges struct {
	name    string
	added   int64
	updated int64
	deleted int64
	ddl     []string // create table, create index (year), drop table
}

// служебные таблицы руками не меняют
func isSystemTable(tdef *TableDef) bool {
	return tdef.Prefixes[0] < TABLE_PREFIX_MIN
}

func (tx *DBTX) changesOf(name string) *tableChanges {
	for _, changes := range tx.changes {
		if changes.name == name {
			return changes
		}
	}
	changes := &tableChanges{name: name}
	tx.changes = append(tx.changes, changes)
	return changes
}

// служебные строки (@meta, @table) не считаем, это не изменения юзера
// чистку лога считаем: иначе она не оставила бы коммита и было бы не видно, кто и когда стер историю
func (tx *DBTX) countRow(tdef *TableDef, added, updated, deleted int64) {
	if isSystemTable(tdef) && tdef != TDEF_COMMIT {
		return
	}
	changes := tx.changesOf(tdef.Name)
	changes.added += added
	changes.updated += updated
	changes.deleted += deleted
}

func (tx *DBTX) countDDL(name string, what string) {
	changes := tx.changesOf(name)
	changes.ddl = append(changes.ddl, what)
}

// AddMessage дописывает текст в сообщение будущего коммита, ql кладет туда сами запросы
// режем сразу, а не на коммите: скрипт на 100к insert внутри BEGIN иначе копил бы мегабайты
// (и один insert на 16мб тоже сначала обрезаем, потом чистим)
func (tx *DBTX) AddMessage(text string) {
	if len(tx.message) >= MAX_MESSAGE {
		return // дальше все равно отрежется
	}
	text = clip(strings.TrimSpace(text), MAX_MESSAGE)
	text = strings.NewReplacer("\r\n", " ", "\n", " ", "\t", " ").Replace(text)
	text = strings.TrimSpace(strings.TrimSuffix(text, ";"))
	if text == "" {
		return
	}
	if tx.message != "" {
		tx.message += "; "
	}
	tx.message = clip(tx.message+text, MAX_MESSAGE)
}

// books: create table, +3 ~1 -2; authors: +1
func describeChanges(all []*tableChanges) string {
	var parts []string
	for _, changes := range all {
		what := changes.ddl
		var rows []string
		if changes.added > 0 {
			rows = append(rows, fmt.Sprintf("+%d", changes.added))
		}
		if changes.updated > 0 {
			rows = append(rows, fmt.Sprintf("~%d", changes.updated))
		}
		if changes.deleted > 0 {
			rows = append(rows, fmt.Sprintf("-%d", changes.deleted))
		}
		if rows != nil {
			what = append(what, strings.Join(rows, " "))
		}
		parts = append(parts, changes.name+": "+strings.Join(what, ", "))
	}
	return strings.Join(parts, "; ")
}

// обрезать до limit байт, не разрезая букву пополам
func clip(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := limit - len("...")
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "..."
}

// ставим хук если это ручной коммит, или режим auto и транзакция поменяла юзерские таблицы,
// иначе коммита в логе нет (в manual изменения копятся в рабочей копии, см workflow.go)
// все что можно посчитать заранее считаем тут, под мьютексом только родитель и хеш
func (db *DB) prepareCommit(tx *DBTX) {
	if !tx.explicit && (len(tx.changes) == 0 || db.CommitMode() == COMMIT_MANUAL) {
		return
	}
	var added, updated, deleted int64
	for _, changes := range tx.changes {
		added += changes.added
		updated += changes.updated
		deleted += changes.deleted
	}
	message := clip(tx.message, MAX_MESSAGE)
	changes := clip(describeChanges(tx.changes), MAX_CHANGES)
	stamp := time.Now().Format(COMMIT_TIME_FORMAT)

	tx.kv.SetCommitHook(func(version uint64, committed *btree.BTree) ([]byte, []byte, error) {
		parent, parentHash := lastCommit(committed)
		id := int64(version)
		sum := sha1.Sum(fmt.Appendf(nil, "%s\n%d\n%s\n%s\n%s", parentHash, id, stamp, message, changes))
		vals := []Value{
			{Type: TYPE_INT64, I64: id},
			{Type: TYPE_INT64, I64: parent},
			{Type: TYPE_BYTES, Str: []byte(hex.EncodeToString(sum[:8]))}, // 16 символов хватит
			{Type: TYPE_BYTES, Str: []byte(stamp)},
			{Type: TYPE_BYTES, Str: []byte(message)},
			{Type: TYPE_INT64, I64: added},
			{Type: TYPE_INT64, I64: updated},
			{Type: TYPE_INT64, I64: deleted},
			{Type: TYPE_BYTES, Str: []byte(changes)},
		}
		key := encodeKey(nil, TDEF_COMMIT.Prefixes[0], vals[:1])
		tx.commitID = id
		return key, encodeValues(nil, vals[1:]), nil
	})
}

// последняя строка лога в закоммиченном дереве, id и hash, пустой лог это 0 и ""
// дерево еще без изменений этой транзакции: если она чистит лог, родитель все равно последний коммит до нее,
// его строки уже нет, но hash цепочки идет дальше (как shallow clone в git, parent есть, а коммита нет)
// ключи лога это префикс + id, так что последний коммит это последний ключ с этим префиксом
func lastCommit(committed *btree.BTree) (int64, string) {
	prefix := encodeKey(nil, TDEF_COMMIT.Prefixes[0], nil)
	iter := committed.SeekLE(append(bytes.Clone(prefix), 0xff))
	if !iter.Valid() {
		return 0, ""
	}
	key, val := iter.Deref()
	if !bytes.HasPrefix(key, prefix) {
		return 0, ""
	}
	vals := make([]Value, len(TDEF_COMMIT.Cols))
	for i := range vals {
		vals[i].Type = TDEF_COMMIT.Types[i]
	}
	rest := decodeValues(key[len(prefix):], vals[:1])
	assert(len(rest) == 0)
	rest = decodeValues(val, vals[1:])
	assert(len(rest) == 0)
	return vals[0].I64, string(vals[2].Str)
}

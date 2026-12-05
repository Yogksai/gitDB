package ql

import (
	"fmt"

	"github.com/Yogksai/gitDB/table"
)

// Процедуры, вне транзакций (README_beyond_book раздел 22, TRADEOFFS 13-14)
//
//	CALL gitdb_commit('сообщение')   все незакоммиченное в коммит, строка в gitdb_log и снимок
//	CALL gitdb_restore()             выкинуть незакоммиченное, как git reset --hard
//	CALL gitdb_restore(57)           данные всех таблиц как в коммите 57 (или 'hash', или 'ветка')
//
// что не закоммичено: SELECT * FROM gitdb_status, построчно gitdb_diff('t', 'HEAD')

const (
	PROC_COMMIT  = "gitdb_commit"
	PROC_RESTORE = "gitdb_restore"
)

func execCall(db *table.DB, req *QLCall) (*QLResult, error) {
	switch req.Name {
	case PROC_COMMIT:
		if len(req.Args) != 1 || req.Args[0].Type != table.TYPE_BYTES {
			return nil, fmt.Errorf("usage: CALL %s('message')", PROC_COMMIT)
		}
		id, err := db.CommitChanges(string(req.Args[0].Str))
		if err != nil {
			return nil, err
		}
		commit := (&table.Record{}).AddInt64("id", id)
		if _, err := db.Get(table.TDEF_COMMIT.Name, commit); err != nil {
			return nil, err
		}
		return oneRow([]string{"id", "hash", "changes"}, i64(id), *commit.Get("hash"), *commit.Get("changes")), nil
	case PROC_RESTORE:
		var from *table.Ref
		switch len(req.Args) {
		case 0:
		case 1:
			ref := diffRef(req.Args[0])
			from = &ref
		default:
			return nil, fmt.Errorf("usage: CALL %s() or %s(commit), commit is an id, a hash or a branch", PROC_RESTORE, PROC_RESTORE)
		}
		summary, err := db.Restore(from)
		if err != nil {
			return nil, err
		}
		if summary == "" {
			summary = "nothing to restore, the data is already the same"
		} else if db.CommitMode() == table.COMMIT_MANUAL {
			summary += " (not committed yet, CALL gitdb_commit('message') to keep it in the history)"
		}
		return oneRow([]string{"restored"}, str(summary)), nil
	}
	return nil, fmt.Errorf("unknown procedure %s(), there are %s('message') and %s(commit)", req.Name, PROC_COMMIT, PROC_RESTORE)
}

func oneRow(names []string, vals ...table.Value) *QLResult {
	return &QLResult{Tag: "CALL", Names: names, Rows: [][]table.Value{vals}, Count: 1}
}

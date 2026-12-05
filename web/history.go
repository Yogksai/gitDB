package web

// история для вкладок "коммиты" и "ветки", только чтение
//
//	GET /api/branches            ветки, текущая, голова, точка ответвления
//	GET /api/commits?branch=x    журнал ветки с конца (по умолчанию текущей)
//	GET /api/commits/{id}        что поменял коммит: таблицы добавлены/удалены/изменены и строки diff с родителем
//	GET /api/status              что не закоммичено в текущей ветке, в том же виде что diff коммита, и режим
//
// писать (коммит, откат) веб сам не умеет: кнопки кладут CALL в консоль, как merge

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/Yogksai/gitDB/table"
	"github.com/Yogksai/gitDB/webutil"
)

const (
	MAX_LOG_ROWS  = 500 // коммитов в списке
	MAX_DIFF_ROWS = 200 // строк diff на таблицу, дальше только счетчик
)

type branchJSON struct {
	Name    string `json:"name"`
	Current bool   `json:"current"`
	Head    int64  `json:"head"`
	Fork    int64  `json:"fork"`
}

func (server *Server) handleBranches(w http.ResponseWriter, r *http.Request) {
	list, err := server.db.Branches()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	out := []branchJSON{}
	for _, branch := range list {
		out = append(out, branchJSON{branch.Name, branch.Current, branch.Head, branch.Fork})
	}
	writeJSON(w, http.StatusOK, map[string]any{"branches": out})
}

type commitJSON struct {
	ID          int64  `json:"id"`
	Parent      int64  `json:"parent"`
	Hash        string `json:"hash"`
	Time        string `json:"time"`
	Message     string `json:"message"`
	RowsAdded   int64  `json:"rows_added"`
	RowsUpdated int64  `json:"rows_updated"`
	RowsDeleted int64  `json:"rows_deleted"`
	Changes     string `json:"changes"`
}

func encodeCommit(rec table.Record) commitJSON {
	return commitJSON{
		ID:          rec.Get("id").I64,
		Parent:      rec.Get("parent").I64,
		Hash:        string(rec.Get("hash").Str),
		Time:        string(rec.Get("time").Str),
		Message:     string(rec.Get("message").Str),
		RowsAdded:   rec.Get("rows_added").I64,
		RowsUpdated: rec.Get("rows_updated").I64,
		RowsDeleted: rec.Get("rows_deleted").I64,
		Changes:     string(rec.Get("changes").Str),
	}
}

func (server *Server) handleCommits(w http.ResponseWriter, r *http.Request) {
	branch := r.URL.Query().Get("branch")
	if branch == "" {
		branch = server.db.CurrentBranch()
	}
	log, err := server.db.CommitLog(branch, MAX_LOG_ROWS)
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	out := []commitJSON{}
	for _, rec := range log {
		out = append(out, encodeCommit(rec))
	}
	writeJSON(w, http.StatusOK, map[string]any{"branch": branch, "commits": out})
}

type diffRowJSON struct {
	Kind  string         `json:"kind"` // added, removed, before, after
	Cells []webutil.Cell `json:"cells"`
}

type tableDiffJSON struct {
	Name    string        `json:"name"`
	Status  string        `json:"status"` // added, removed, changed
	Columns []string      `json:"columns"`
	Rows    []diffRowJSON `json:"rows"`
	Total   int           `json:"total"`
	Added   int           `json:"added"`
	Removed int           `json:"removed"`
	Changed int           `json:"changed"`
	Indexes []string      `json:"indexes"` // create index (year)
	Error   string        `json:"error,omitempty"`
}

func encodeDiffs(tables []table.TableDiff) []tableDiffJSON {
	out := []tableDiffJSON{}
	for _, diff := range tables {
		item := tableDiffJSON{Name: diff.Name, Status: diff.Status, Columns: diff.Def.Cols, Rows: []diffRowJSON{}, Total: diff.Total,
			Added: diff.Added, Removed: diff.Removed, Changed: diff.Changed, Indexes: diff.IndexChanges, Error: diff.Err}
		if item.Indexes == nil {
			item.Indexes = []string{}
		}
		for _, row := range diff.Rows {
			cells := make([]webutil.Cell, len(row.Vals))
			for i, val := range row.Vals {
				cells[i] = webutil.EncodeCell(val)
			}
			item.Rows = append(item.Rows, diffRowJSON{row.Kind, cells})
		}
		out = append(out, item)
	}
	return out
}

func (server *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	tables, err := server.db.Status(MAX_DIFF_ROWS)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	head, err := server.db.HeadCommit()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"branch": server.db.CurrentBranch(), "mode": server.db.CommitMode(), "head": head, "tables": encodeDiffs(tables),
	})
}

func (server *Server) handleCommitDiff(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, errors.New("bad commit id"))
		return
	}
	commit, tables, err := server.db.CommitDiff(id, MAX_DIFF_ROWS)
	if err != nil {
		// коммит выпал из окна или его нет, это не поломка сервера
		writeError(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"commit": encodeCommit(commit), "tables": encodeDiffs(tables)})
}

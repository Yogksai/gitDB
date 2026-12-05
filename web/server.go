// веб морда для базы, консоль и просмотр таблиц
//
//	GET  /                       страница (static/, вшита в бинарник)
//	POST /api/query              {sql, session} выполнить sql в сессии вкладки
//	GET  /api/tables             список таблиц со схемами
//	GET  /api/tables/{name}      строки таблицы, ?offset=0&limit=50
//	POST /api/copy?command=...   \copy t FROM, в теле сам csv (файл выбирают в браузере)
//	GET  /api/copy?command=...   \copy t TO, отдает csv на скачивание
//	GET  /api/branches, /api/commits, /api/commits/{id}, /api/status   история и ветки (history.go)
//
// таблицы через веб только читаются, менять можно только через консоль (то есть через /api/query)
// авторизации нет, поэтому по умолчанию слушаем только localhost
package web

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Yogksai/gitDB/csvio"
	"github.com/Yogksai/gitDB/ql"
	"github.com/Yogksai/gitDB/table"
	"github.com/Yogksai/gitDB/webutil"
)

//go:embed static
var staticFiles embed.FS

const (
	MAX_RESULT_ROWS = 1000    // больше в браузер не отдаем, select * по большой таблице его повесит
	MAX_PAGE_ROWS   = 500     // для просмотра таблицы
	MAX_SQL_BYTES   = 1 << 20 // мегабайт sql хватит всем
	MAX_CSV_BYTES   = 256 << 20
	SESSION_IDLE    = 10 * time.Minute
)

type Server struct {
	db       *table.DB
	mux      *http.ServeMux
	sessions *sessionStore
	stop     chan struct{}
}

func New(db *table.DB) *Server {
	server := &Server{
		db:       db,
		mux:      http.NewServeMux(),
		sessions: newSessionStore(db, SESSION_IDLE),
		stop:     make(chan struct{}),
	}
	static, err := fs.Sub(staticFiles, "static")
	if err != nil {
		panic(err)
	}
	server.mux.Handle("GET /", http.FileServerFS(static))
	server.mux.HandleFunc("POST /api/query", server.handleQuery)
	server.mux.HandleFunc("GET /api/tables", server.handleTables)
	server.mux.HandleFunc("GET /api/tables/{name}", server.handleTableRows)
	server.mux.HandleFunc("POST /api/copy", server.handleCopyFrom)
	server.mux.HandleFunc("GET /api/copy", server.handleCopyTo)
	server.mux.HandleFunc("GET /api/branches", server.handleBranches)
	server.mux.HandleFunc("GET /api/commits", server.handleCommits)
	server.mux.HandleFunc("GET /api/commits/{id}", server.handleCommitDiff)
	server.mux.HandleFunc("GET /api/status", server.handleStatus)
	go server.sweepLoop()
	return server
}

func (server *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// если где то в базе сработал assert, сервер не падает, а отвечает 500
	// транзакцию ql уже закрыл сам, см execAutocommit
	defer func() {
		if r := recover(); r != nil {
			log.Printf("panic: %v", r)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error, see server log"})
		}
	}()
	server.mux.ServeHTTP(w, r)
}

// Close откатывает все открытые транзакции, звать после http.Server.Shutdown
func (server *Server) Close() {
	close(server.stop)
	server.sessions.closeAll()
}

func (server *Server) sweepLoop() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-server.stop:
			return
		case now := <-ticker.C:
			if closed := server.sessions.sweep(now); closed > 0 {
				log.Printf("closed %d idle session(s)", closed)
			}
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

// /api/query

type queryRequest struct {
	SQL     string `json:"sql"`
	Session string `json:"session"`
}

type queryResult struct {
	Tag       string           `json:"tag"`
	Columns   []string         `json:"columns,omitempty"` // есть только у select
	Rows      [][]webutil.Cell `json:"rows,omitempty"`
	Truncated bool             `json:"truncated,omitempty"`
}

type queryResponse struct {
	Session       string        `json:"session"`
	Results       []queryResult `json:"results"`
	Error         string        `json:"error,omitempty"`
	InTransaction bool          `json:"in_transaction"`
	Millis        float64       `json:"ms"`
}

// в поле можно написать несколько запросов через ;, выполняем по очереди
// на первой ошибке стоп, то что успело выполниться все равно отдаем
func (server *Server) handleQuery(w http.ResponseWriter, r *http.Request) {
	var req queryRequest
	r.Body = http.MaxBytesReader(w, r.Body, MAX_SQL_BYTES)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	stmts, rest := ql.SplitStatements(req.SQL)
	if rest != "" {
		stmts = append(stmts, rest) // последний можно без ;
	}

	id, entry := server.sessions.acquire(req.Session)
	defer server.sessions.release(entry)

	resp := queryResponse{Session: id, Results: []queryResult{}}
	start := time.Now()
	for _, sql := range stmts {
		res, err := entry.session.Exec(sql)
		if err != nil {
			resp.Error = err.Error()
			break
		}
		result := queryResult{Tag: res.Tag}
		if res.Names != nil {
			result.Columns = res.Names
			result.Rows, result.Truncated = webutil.EncodeRows(res.Rows, MAX_RESULT_ROWS)
		}
		resp.Results = append(resp.Results, result)
	}
	resp.Millis = float64(time.Since(start).Microseconds()) / 1000
	resp.InTransaction = entry.session.InTransaction()
	writeJSON(w, http.StatusOK, resp) // ошибка в sql это нормальный ответ, не http ошибка
}

// /api/tables

type tablesResponse struct {
	Database string              `json:"database"`
	Tables   []webutil.TableInfo `json:"tables"`
}

func (server *Server) handleTables(w http.ResponseWriter, r *http.Request) {
	tables, err := webutil.ListTables(server.db)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, tablesResponse{filepath.Base(server.db.Path), tables})
}

type rowsResponse struct {
	*webutil.Page
	Rows [][]webutil.Cell `json:"rows"`
}

func (server *Server) handleTableRows(w http.ResponseWriter, r *http.Request) {
	offset, err1 := queryInt(r, "offset", 0)
	limit, err2 := queryInt(r, "limit", 50)
	if err := errors.Join(err1, err2); err != nil || offset < 0 || limit < 1 {
		writeError(w, http.StatusBadRequest, errors.New("bad offset or limit"))
		return
	}
	page, err := webutil.TableRows(server.db, r.PathValue("name"), offset, min(limit, MAX_PAGE_ROWS))
	if errors.Is(err, webutil.ErrNoTable) {
		writeError(w, http.StatusNotFound, err)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	rows, _ := webutil.EncodeRows(page.Rows, len(page.Rows))
	writeJSON(w, http.StatusOK, rowsResponse{page, rows})
}

// /api/copy
// файл с диска сервера не читаем и не пишем, иначе любой со страницей открыл бы любой файл
// имя файла в команде только для скачивания

func (server *Server) parseCopy(r *http.Request, from bool) (*csvio.Copy, error) {
	cmd, err := csvio.ParseCopy(r.URL.Query().Get("command"))
	if err != nil {
		return nil, err
	}
	if cmd.From != from {
		return nil, errors.New("wrong direction for this endpoint")
	}
	if server.sessions.inTransaction(r.URL.Query().Get("session")) {
		return nil, errors.New("\\copy inside a transaction is not supported, COMMIT or ROLLBACK first")
	}
	return cmd, nil
}

type copyResponse struct {
	Tag   string `json:"tag,omitempty"`
	Count int    `json:"count"`
	Error string `json:"error,omitempty"`
}

func (server *Server) handleCopyFrom(w http.ResponseWriter, r *http.Request) {
	cmd, err := server.parseCopy(r, true)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	body := http.MaxBytesReader(w, r.Body, MAX_CSV_BYTES)
	count, err := csvio.Import(server.db, cmd, body)
	if err != nil {
		// count это сколько уже закоммитили пачками до ошибки
		writeJSON(w, http.StatusOK, copyResponse{Count: count, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, copyResponse{Tag: fmt.Sprintf("COPY %d", count), Count: count})
}

// csv собираем в память целиком, чтобы при ошибке отдать нормальный json, а не обрезанный файл
func (server *Server) handleCopyTo(w http.ResponseWriter, r *http.Request) {
	cmd, err := server.parseCopy(r, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	var out bytes.Buffer
	count, err := csvio.Export(server.db, cmd, &out)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(cmd.File)}))
	w.Header().Set("X-Copy-Count", strconv.Itoa(count))
	w.Write(out.Bytes())
}

func queryInt(r *http.Request, name string, fallback int) (int, error) {
	text := strings.TrimSpace(r.URL.Query().Get(name))
	if text == "" {
		return fallback, nil
	}
	return strconv.Atoi(text)
}

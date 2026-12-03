package web

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"

	"github.com/Yogksai/gitDB/ql"
	"github.com/Yogksai/gitDB/table"
)

// каждая вкладка браузера это своя сессия, как отдельное подключение psql
// BEGIN в одной вкладке другие не видят
// вкладку могут закрыть посреди транзакции, поэтому простаивающие сессии откатываем и выкидываем,
// иначе транзакция держит старый снимок и free list не может переиспользовать страницы

type sessionEntry struct {
	mu       sync.Mutex // Session не потокобезопасная, а вкладка может кинуть два запроса сразу
	session  *ql.Session
	lastUsed time.Time
	closed   bool
}

type sessionStore struct {
	db   *table.DB
	idle time.Duration

	mu   sync.Mutex
	byID map[string]*sessionEntry
}

func newSessionStore(db *table.DB, idle time.Duration) *sessionStore {
	return &sessionStore{db: db, idle: idle, byID: map[string]*sessionEntry{}}
}

func newSessionID() string {
	buf := make([]byte, 16)
	rand.Read(buf)
	return hex.EncodeToString(buf)
}

// acquire отдает сессию уже залоченной, потом обязательно release
// незнакомый или протухший id значит новая сессия с новым id
func (store *sessionStore) acquire(id string) (string, *sessionEntry) {
	for {
		store.mu.Lock()
		entry := store.byID[id]
		if entry == nil {
			id = newSessionID()
			entry = &sessionEntry{session: ql.NewSession(store.db)}
			store.byID[id] = entry
		}
		entry.lastUsed = time.Now()
		store.mu.Unlock()

		entry.mu.Lock()
		if !entry.closed {
			return id, entry
		}
		// пока ждали лок, сессию успели закрыть, берем новую
		entry.mu.Unlock()
	}
}

func (store *sessionStore) release(entry *sessionEntry) {
	store.mu.Lock()
	entry.lastUsed = time.Now() // запрос мог идти долго, считаем от конца
	store.mu.Unlock()
	entry.mu.Unlock()
}

// открыта ли в сессии транзакция, новую сессию не заводит
func (store *sessionStore) inTransaction(id string) bool {
	store.mu.Lock()
	entry := store.byID[id]
	store.mu.Unlock()
	if entry == nil {
		return false
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	return !entry.closed && entry.session.InTransaction()
}

// sweep закрывает сессии которые простаивают дольше idle
// занятые (кто то прямо сейчас выполняет запрос) не трогаем
func (store *sessionStore) sweep(now time.Time) int {
	store.mu.Lock()
	defer store.mu.Unlock()
	closed := 0
	for id, entry := range store.byID {
		if now.Sub(entry.lastUsed) < store.idle || !entry.mu.TryLock() {
			continue
		}
		delete(store.byID, id)
		entry.session.Close()
		entry.closed = true
		entry.mu.Unlock()
		closed++
	}
	return closed
}

// закрыть все, при выключении сервера
// мапу забираем сразу, а лочим сессии уже без store.mu, иначе release из запроса словит дедлок
func (store *sessionStore) closeAll() {
	store.mu.Lock()
	entries := store.byID
	store.byID = map[string]*sessionEntry{}
	store.mu.Unlock()
	for _, entry := range entries {
		entry.mu.Lock()
		entry.session.Close()
		entry.closed = true
		entry.mu.Unlock()
	}
}

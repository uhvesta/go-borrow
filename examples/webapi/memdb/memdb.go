// Package memdb provides a pure-Go, thread-safe in-memory database/sql/driver
// implementation for the webapi example.
//
// It registers itself under the driver name "memdb" during package
// initialization and supports isolated named databases keyed by DSN, as well as
// snapshot-isolated transactions (Begin/Commit/Rollback).
package memdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
)

func init() {
	sql.Register("memdb", &memDriver{})
}

type taskRecord struct {
	id        int64
	title     string
	done      bool
	createdAt string
}

type memStore struct {
	mu     sync.Mutex
	nextID int64
	tasks  map[int64]taskRecord
}

func newMemStore() *memStore {
	return &memStore{
		nextID: 1,
		tasks:  make(map[int64]taskRecord),
	}
}

func (s *memStore) cloneStateLocked() (int64, map[int64]taskRecord) {
	cp := make(map[int64]taskRecord, len(s.tasks))
	for k, v := range s.tasks {
		cp[k] = v
	}
	return s.nextID, cp
}

var (
	storesMu sync.Mutex
	stores   = make(map[string]*memStore)
)

func getStore(dsn string) *memStore {
	storesMu.Lock()
	defer storesMu.Unlock()
	s, ok := stores[dsn]
	if !ok {
		s = newMemStore()
		stores[dsn] = s
	}
	return s
}

// Reset clears all stored data for the named database identified by dsn.
func Reset(dsn string) {
	storesMu.Lock()
	defer storesMu.Unlock()
	stores[dsn] = newMemStore()
}

type memDriver struct{}

func (d *memDriver) Open(dsn string) (driver.Conn, error) {
	return &memConn{store: getStore(dsn)}, nil
}

type txSnapshot struct {
	nextID int64
	tasks  map[int64]taskRecord
	closed bool
}

type memConn struct {
	store *memStore
	tx    *txSnapshot
}

func (c *memConn) Prepare(query string) (driver.Stmt, error) {
	return &memStmt{conn: c, query: query}, nil
}

func (c *memConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &memStmt{conn: c, query: query}, nil
}

func (c *memConn) Close() error {
	c.tx = nil
	return nil
}

func (c *memConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *memConn) BeginTx(ctx context.Context, _ driver.TxOptions) (driver.Tx, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.tx != nil {
		return nil, fmt.Errorf("memdb: transaction already in progress")
	}
	c.store.mu.Lock()
	nextID, tasks := c.store.cloneStateLocked()
	c.store.mu.Unlock()

	snap := &txSnapshot{
		nextID: nextID,
		tasks:  tasks,
	}
	c.tx = snap
	return &memTx{conn: c, snap: snap}, nil
}

func (c *memConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.exec(query, args)
}

func (c *memConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.query(query, args)
}

func (c *memConn) exec(query string, args []driver.NamedValue) (driver.Result, error) {
	q := normalizeSQL(query)
	if strings.HasPrefix(q, "CREATE TABLE") {
		return memResult{affected: 0}, nil
	}

	if c.tx != nil {
		return execOnState(q, args, &c.tx.nextID, c.tx.tasks)
	}

	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	return execOnState(q, args, &c.store.nextID, c.store.tasks)
}

func (c *memConn) query(query string, args []driver.NamedValue) (driver.Rows, error) {
	q := normalizeSQL(query)

	if c.tx != nil {
		return queryOnState(q, args, c.tx.tasks)
	}

	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	return queryOnState(q, args, c.store.tasks)
}

func execOnState(q string, args []driver.NamedValue, nextID *int64, tasks map[int64]taskRecord) (driver.Result, error) {
	switch {
	case strings.HasPrefix(q, "INSERT INTO TASKS"):
		if len(args) != 3 {
			return nil, fmt.Errorf("memdb: INSERT expects 3 args, got %d", len(args))
		}
		title, err := asString(args[0].Value)
		if err != nil {
			return nil, fmt.Errorf("memdb: INSERT title: %w", err)
		}
		done, err := asBool(args[1].Value)
		if err != nil {
			return nil, fmt.Errorf("memdb: INSERT done: %w", err)
		}
		createdAt, err := asString(args[2].Value)
		if err != nil {
			return nil, fmt.Errorf("memdb: INSERT created_at: %w", err)
		}
		id := *nextID
		*nextID++
		tasks[id] = taskRecord{
			id:        id,
			title:     title,
			done:      done,
			createdAt: createdAt,
		}
		return memResult{lastID: id, affected: 1}, nil

	case strings.HasPrefix(q, "UPDATE TASKS SET"):
		if len(args) != 3 {
			return nil, fmt.Errorf("memdb: UPDATE expects 3 args, got %d", len(args))
		}
		title, err := asString(args[0].Value)
		if err != nil {
			return nil, fmt.Errorf("memdb: UPDATE title: %w", err)
		}
		done, err := asBool(args[1].Value)
		if err != nil {
			return nil, fmt.Errorf("memdb: UPDATE done: %w", err)
		}
		id, err := asInt64(args[2].Value)
		if err != nil {
			return nil, fmt.Errorf("memdb: UPDATE id: %w", err)
		}
		rec, ok := tasks[id]
		if !ok {
			return memResult{affected: 0}, nil
		}
		rec.title = title
		rec.done = done
		tasks[id] = rec
		return memResult{affected: 1}, nil

	case strings.HasPrefix(q, "DELETE FROM TASKS"):
		if len(args) != 1 {
			return nil, fmt.Errorf("memdb: DELETE expects 1 arg, got %d", len(args))
		}
		id, err := asInt64(args[0].Value)
		if err != nil {
			return nil, fmt.Errorf("memdb: DELETE id: %w", err)
		}
		if _, ok := tasks[id]; !ok {
			return memResult{affected: 0}, nil
		}
		delete(tasks, id)
		return memResult{affected: 1}, nil

	default:
		return nil, fmt.Errorf("memdb: unsupported exec statement: %s", q)
	}
}

func queryOnState(q string, args []driver.NamedValue, tasks map[int64]taskRecord) (driver.Rows, error) {
	if !strings.HasPrefix(q, "SELECT") || !strings.Contains(q, "FROM TASKS") {
		return nil, fmt.Errorf("memdb: unsupported query statement: %s", q)
	}

	if strings.Contains(q, "WHERE ID = ?") {
		if len(args) != 1 {
			return nil, fmt.Errorf("memdb: SELECT WHERE id expects 1 arg, got %d", len(args))
		}
		id, err := asInt64(args[0].Value)
		if err != nil {
			return nil, fmt.Errorf("memdb: SELECT id: %w", err)
		}
		rec, ok := tasks[id]
		if !ok {
			return &memRows{}, nil
		}
		return &memRows{rows: []taskRecord{rec}}, nil
	}

	recs := make([]taskRecord, 0, len(tasks))
	for _, rec := range tasks {
		recs = append(recs, rec)
	}
	sort.Slice(recs, func(i, j int) bool {
		return recs[i].id < recs[j].id
	})
	return &memRows{rows: recs}, nil
}

type memTx struct {
	conn *memConn
	snap *txSnapshot
}

func (t *memTx) Commit() error {
	if t.snap.closed {
		return fmt.Errorf("memdb: transaction already closed")
	}
	t.snap.closed = true
	t.conn.store.mu.Lock()
	t.conn.store.nextID = t.snap.nextID
	t.conn.store.tasks = t.snap.tasks
	t.conn.store.mu.Unlock()
	t.conn.tx = nil
	return nil
}

func (t *memTx) Rollback() error {
	if t.snap.closed {
		return nil
	}
	t.snap.closed = true
	t.conn.tx = nil
	return nil
}

type memStmt struct {
	conn  *memConn
	query string
}

func (s *memStmt) Close() error { return nil }

func (s *memStmt) NumInput() int {
	return strings.Count(s.query, "?")
}

func (s *memStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.conn.exec(s.query, toNamedValues(args))
}

func (s *memStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.conn.exec(s.query, args)
}

func (s *memStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.conn.query(s.query, toNamedValues(args))
}

func (s *memStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.conn.query(s.query, args)
}

type memResult struct {
	lastID   int64
	affected int64
}

func (r memResult) LastInsertId() (int64, error) { return r.lastID, nil }
func (r memResult) RowsAffected() (int64, error) { return r.affected, nil }

type memRows struct {
	rows []taskRecord
	idx  int
}

func (r *memRows) Columns() []string {
	return []string{"id", "title", "done", "created_at"}
}

func (r *memRows) Close() error { return nil }

func (r *memRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	rec := r.rows[r.idx]
	r.idx++
	dest[0] = rec.id
	dest[1] = rec.title
	dest[2] = rec.done
	dest[3] = rec.createdAt
	return nil
}

func normalizeSQL(q string) string {
	return strings.ToUpper(strings.Join(strings.Fields(q), " "))
}

func toNamedValues(args []driver.Value) []driver.NamedValue {
	named := make([]driver.NamedValue, len(args))
	for i, v := range args {
		named[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return named
}

func asString(v any) (string, error) {
	switch x := v.(type) {
	case string:
		return x, nil
	case []byte:
		return string(x), nil
	default:
		return "", fmt.Errorf("expected string, got %T", v)
	}
}

func asBool(v any) (bool, error) {
	switch x := v.(type) {
	case bool:
		return x, nil
	case int64:
		return x != 0, nil
	default:
		return false, fmt.Errorf("expected bool, got %T", v)
	}
}

func asInt64(v any) (int64, error) {
	switch x := v.(type) {
	case int64:
		return x, nil
	case int:
		return int64(x), nil
	default:
		return 0, fmt.Errorf("expected int64, got %T", v)
	}
}

package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"sync"
)

// This file provides a minimal in-memory database/sql driver used to test
// terminal builder methods (Exists, aggregates, Chunk, CursorPaginate,
// FirstOrCreateMap, ...) end-to-end — recording every statement and its bind
// arguments, and returning canned result sets — without a live database.

// fakeResult is one canned result set, consumed by successive Query calls in
// FIFO order. Exec calls do not consume results.
type fakeResult struct {
	cols []string
	rows [][]driver.Value
}

// fakeDB records every statement sent through the connection.
type fakeDB struct {
	mu      sync.Mutex
	queries []string
	args    [][]driver.Value
	results []fakeResult
}

func (f *fakeDB) record(query string, args []driver.NamedValue) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries = append(f.queries, query)
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	f.args = append(f.args, vals)
}

func (f *fakeDB) nextResult() fakeResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.results) == 0 {
		return fakeResult{}
	}
	r := f.results[0]
	f.results = f.results[1:]
	return r
}

type fakeDriver struct{}

func (fakeDriver) Open(string) (driver.Conn, error) {
	return nil, fmt.Errorf("fakeDriver: use the connector")
}

type fakeConnector struct{ f *fakeDB }

func (c fakeConnector) Connect(context.Context) (driver.Conn, error) { return &fakeConn{c.f}, nil }
func (c fakeConnector) Driver() driver.Driver                        { return fakeDriver{} }

type fakeConn struct{ f *fakeDB }

func (c *fakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, fmt.Errorf("fakeConn: Prepare not supported")
}
func (c *fakeConn) Close() error { return nil }
func (c *fakeConn) Begin() (driver.Tx, error) {
	c.f.record("BEGIN", nil)
	return fakeTx{c.f}, nil
}

// fakeTx records COMMIT/ROLLBACK as statements so tests can see tx boundaries.
type fakeTx struct{ f *fakeDB }

func (t fakeTx) Commit() error   { t.f.record("COMMIT", nil); return nil }
func (t fakeTx) Rollback() error { t.f.record("ROLLBACK", nil); return nil }

func (c *fakeConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.f.record(query, args)
	r := c.f.nextResult()
	return &fakeRows{cols: r.cols, rows: r.rows}, nil
}

func (c *fakeConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.f.record(query, args)
	return driver.RowsAffected(1), nil
}

type fakeRows struct {
	cols []string
	rows [][]driver.Value
	pos  int
}

func (r *fakeRows) Columns() []string {
	if r.cols == nil {
		return []string{}
	}
	return r.cols
}
func (r *fakeRows) Close() error { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.pos >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.pos])
	r.pos++
	return nil
}

// newFakeDB returns a *DB whose queries are recorded on the returned *fakeDB
// and answered from the given canned result sets.
func newFakeDB(drv Driver, results ...fakeResult) (*DB, *fakeDB) {
	f := &fakeDB{results: results}
	var g Grammar = &postgresGrammar{}
	if drv == DriverMySQL {
		g = &mysqlGrammar{}
	}
	return &DB{sqlDB: sql.OpenDB(fakeConnector{f}), driver: drv, grammar: g}, f
}

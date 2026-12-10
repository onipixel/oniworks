package migrations

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
)

// recDB is a minimal database/sql driver that records every statement and
// answers the few queries the Migrator reads from.
type recDB struct {
	mu     sync.Mutex
	stmts  []string
	connOf []int // connection id each statement ran on
	conns  int
	ran    []string // rows for "SELECT migration ..." and SHOW TABLES
}

func (r *recDB) Connect(context.Context) (driver.Conn, error) {
	r.mu.Lock()
	r.conns++
	id := r.conns
	r.mu.Unlock()
	return recConn{r, id}, nil
}
func (r *recDB) Driver() driver.Driver { return nil }

func (r *recDB) log(conn int, q string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stmts = append(r.stmts, strings.Join(strings.Fields(q), " "))
	r.connOf = append(r.connOf, conn)
}

type recConn struct {
	r  *recDB
	id int
}

func (c recConn) Prepare(string) (driver.Stmt, error) { return nil, fmt.Errorf("no prepare") }
func (c recConn) Close() error                        { return nil }
func (c recConn) Begin() (driver.Tx, error)           { c.r.log(c.id, "BEGIN"); return recTx{c}, nil }

func (c recConn) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	c.r.log(c.id, q)
	return driver.RowsAffected(1), nil
}

func (c recConn) QueryContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	c.r.log(c.id, q)
	switch {
	case strings.Contains(q, "GET_LOCK"):
		return &recRows{cols: []string{"l"}, rows: [][]driver.Value{{int64(1)}}}, nil
	case strings.Contains(q, "MAX(batch)"):
		return &recRows{cols: []string{"b"}, rows: [][]driver.Value{{int64(len(c.r.ran))}}}, nil
	case strings.HasPrefix(q, "SELECT migration FROM"), q == "SHOW TABLES":
		var rows [][]driver.Value
		for _, n := range c.r.ran {
			rows = append(rows, []driver.Value{n})
		}
		return &recRows{cols: []string{"migration"}, rows: rows}, nil
	}
	return &recRows{}, nil
}

type recTx struct{ c recConn }

func (t recTx) Commit() error   { t.c.r.log(t.c.id, "COMMIT"); return nil }
func (t recTx) Rollback() error { t.c.r.log(t.c.id, "ROLLBACK"); return nil }

type recRows struct {
	cols []string
	rows [][]driver.Value
}

func (r *recRows) Columns() []string { return r.cols }
func (r *recRows) Close() error      { return nil }
func (r *recRows) Next(dest []driver.Value) error {
	if len(r.rows) == 0 {
		return io.EOF
	}
	copy(dest, r.rows[0])
	r.rows = r.rows[1:]
	return nil
}

func assertStmts(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("statements:\n%s\nwant %d", strings.Join(got, "\n"), len(want))
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]) {
			t.Errorf("stmt %d = %q, want prefix %q", i, got[i], want[i])
		}
	}
}

func TestMigrateTakesLockAndRecordsInOneTx(t *testing.T) {
	for _, drv := range []string{"postgres", "mysql"} {
		t.Run(drv, func(t *testing.T) {
			r := &recDB{}
			m := New(sql.OpenDB(r), drv)
			m.Register("0001_a", goodMig{table: "a"})
			if err := m.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}
			if drv == "postgres" {
				assertStmts(t, r.stmts, "BEGIN", "SELECT pg_advisory_xact_lock(", "CREATE TABLE IF NOT EXISTS",
					"SELECT migration, batch", "SELECT COALESCE(MAX(batch)", `CREATE TABLE IF NOT EXISTS "a"`, "INSERT INTO", "COMMIT")
			} else {
				assertStmts(t, r.stmts, "SELECT GET_LOCK('oni_migrate'", "BEGIN", "CREATE TABLE IF NOT EXISTS",
					"SELECT migration, batch", "SELECT COALESCE(MAX(batch)", "CREATE TABLE IF NOT EXISTS `a`", "INSERT INTO", "COMMIT",
					"DO RELEASE_LOCK('oni_migrate')")
			}
			if !strings.Contains(r.stmts[2], "NOT NULL UNIQUE") {
				t.Errorf("migrations table must have a UNIQUE migration column")
			}
			for _, c := range r.connOf {
				if c != r.connOf[0] {
					t.Errorf("lock and batch must share one connection: %v", r.connOf)
				}
			}
		})
	}
}

// Rollback must delete the record in the same transaction as the Down DDL.
func TestRollbackDeletesRecordInSameTx(t *testing.T) {
	r := &recDB{ran: []string{"0001_a"}}
	m := New(sql.OpenDB(r), "postgres")
	m.Register("0001_a", goodMig{table: "a"})
	if err := m.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertStmts(t, r.stmts, "BEGIN", "SELECT pg_advisory_xact_lock(", "CREATE TABLE IF NOT EXISTS",
		"SELECT COALESCE(MAX(batch)", "SELECT migration FROM", `DROP TABLE IF EXISTS "a"`, "DELETE FROM", "COMMIT")
}

// MySQL fresh must disable FK checks, drop, and re-enable on ONE connection.
func TestMySQLDropAllUsesOneConn(t *testing.T) {
	r := &recDB{ran: []string{"a", "b"}}
	db := sql.OpenDB(r)
	db.SetMaxIdleConns(0) // every pooled statement would get a fresh connection
	if err := New(db, "mysql").dropAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertStmts(t, r.stmts, "SHOW TABLES", "SET FOREIGN_KEY_CHECKS=0", "DROP TABLE IF EXISTS `a`",
		"DROP TABLE IF EXISTS `b`", "SET FOREIGN_KEY_CHECKS=1")
	for _, c := range r.connOf[1:] {
		if c != r.connOf[1] {
			t.Errorf("FK toggle and drops ran on different connections: %v", r.connOf)
		}
	}
}

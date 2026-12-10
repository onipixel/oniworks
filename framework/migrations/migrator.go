// Package migrations provides the database migration runner and schema builder for OniWorks.
package migrations

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"
)

// ─────────────────────────── Global registry ──────────────────────

var (
	registryMu sync.Mutex
	registry   []namedMigration
)

// Register adds a migration to the global application registry.
// Call this from init() in each migration file so it is auto-discovered.
//
//	func init() {
//	    migrations.Register("20240101000000_create_users_table", &CreateUsersTable{})
//	}
func Register(name string, m Migration) {
	registryMu.Lock()
	defer registryMu.Unlock()
	registry = append(registry, namedMigration{name: name, m: m})
}

// LoadRegistry copies all globally registered migrations into this Migrator.
// Call this in main.go after importing migration packages as side-effects.
func (mg *Migrator) LoadRegistry() {
	registryMu.Lock()
	defer registryMu.Unlock()
	mg.migrations = append(mg.migrations, registry...)
}

// Migration is the interface every migration struct must implement.
// Up and Down receive a Schema builder — they queue DDL statements by
// calling schema.Create, schema.Drop, schema.Raw, etc.  The actual SQL
// is executed (and errors surfaced) by the Migrator, not the migration.
type Migration interface {
	Up(s *Schema)
	Down(s *Schema)
}

// namedMigration pairs a timestamp-prefixed name with its Migration implementation.
type namedMigration struct {
	name string
	m    Migration
}

// Migrator runs, rolls back, and reports the status of migrations against a database.
type Migrator struct {
	db         *sql.DB
	driver     string // "postgres" or "mysql"
	migrations []namedMigration
	logger     *slog.Logger
	tableName  string
}

// New creates a Migrator.
func New(db *sql.DB, driver string) *Migrator {
	return &Migrator{
		db:        db,
		driver:    driver,
		logger:    slog.Default(),
		tableName: "oni_migrations",
	}
}

// Register adds a migration to the Migrator's list.
//
//	m.Register("2024_01_01_000000_create_users_table", &CreateUsersTable{})
func (m *Migrator) Register(name string, migration Migration) *Migrator {
	m.migrations = append(m.migrations, namedMigration{name: name, m: migration})
	return m
}

// Migrate runs all pending migrations in ascending timestamp order.
func (m *Migrator) Migrate(ctx context.Context) error {
	m.sortMigrations()
	// Run the whole batch inside a single transaction so a failure partway
	// through rolls the ENTIRE batch back, never leaving the schema half-applied.
	// PostgreSQL has transactional DDL so this is fully atomic; MySQL implicitly
	// commits each DDL statement, so there batch atomicity is best-effort.
	return m.locked(ctx, func(tx *sql.Tx) error {
		// Read under the lock: another replica may have just migrated.
		ran, err := m.getRan(ctx, tx)
		if err != nil {
			return err
		}
		var pending []namedMigration
		for _, nm := range m.migrations {
			if !ran[nm.name] {
				pending = append(pending, nm)
			}
		}
		if len(pending) == 0 {
			m.logger.Info("nothing to migrate")
			return nil
		}
		batch, err := m.lastBatch(ctx, tx)
		if err != nil {
			return err
		}
		batch++
		for _, nm := range pending {
			m.logger.Info("migrating", "name", nm.name)
			s := newSchema(m.db, m.driver)
			nm.m.Up(s)
			if err := execStatements(ctx, tx, s); err != nil {
				return fmt.Errorf("migrations: %s: %w", nm.name, err)
			}
			if err := m.recordRanExec(ctx, tx, nm.name, batch); err != nil {
				return fmt.Errorf("migrations: %s: record: %w", nm.name, err)
			}
			m.logger.Info("migrated", "name", nm.name)
		}
		return nil
	})
}

// Rollback rolls back the last batch of migrations. The Down statements and
// the record deletes share one transaction (atomic on Postgres; on MySQL each
// DDL statement still auto-commits, so it is best-effort there).
func (m *Migrator) Rollback(ctx context.Context) error {
	return m.locked(ctx, func(tx *sql.Tx) error {
		batch, err := m.lastBatch(ctx, tx)
		if err != nil {
			return err
		}
		if batch == 0 {
			m.logger.Info("nothing to rollback")
			return nil
		}
		names, err := m.getBatch(ctx, tx, batch)
		if err != nil {
			return err
		}

		// Rollback in reverse order
		sort.Sort(sort.Reverse(sort.StringSlice(names)))
		for _, name := range names {
			nm, ok := m.findByName(name)
			if !ok {
				m.logger.Warn("migration not found — skipping rollback", "name", name)
				continue
			}
			m.logger.Info("rolling back", "name", name)
			s := newSchema(m.db, m.driver)
			nm.m.Down(s)
			if err := execStatements(ctx, tx, s); err != nil {
				return fmt.Errorf("migrations: rollback %s: %w", name, err)
			}
			if err := m.deleteRan(ctx, tx, name); err != nil {
				return err
			}
			m.logger.Info("rolled back", "name", name)
		}
		return nil
	})
}

// migrateLockID is the Postgres advisory-lock key serialising migration runs.
const migrateLockID = 0x6f6e695f6d6967 // "oni_mig"

// locked runs fn in one transaction while holding a lock that keeps concurrent
// runs (e.g. replicas booting together) out: pg_advisory_xact_lock on Postgres,
// GET_LOCK on MySQL (session-scoped, so everything runs on one *sql.Conn).
// The migrations table is ensured under the lock too.
func (m *Migrator) locked(ctx context.Context, fn func(tx *sql.Tx) error) error {
	conn, err := m.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if m.driver != "postgres" {
		var got sql.NullInt64
		if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK('oni_migrate', 600)").Scan(&got); err != nil {
			return fmt.Errorf("migrations: lock: %w", err)
		}
		if got.Int64 != 1 {
			return fmt.Errorf("migrations: timed out waiting for the migration lock")
		}
		// Release even if ctx is cancelled: the conn returns to the pool.
		defer conn.ExecContext(context.WithoutCancel(ctx), "DO RELEASE_LOCK('oni_migrate')")
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("migrations: begin batch: %w", err)
	}
	if m.driver == "postgres" {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("SELECT pg_advisory_xact_lock(%d)", migrateLockID)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migrations: lock: %w", err)
		}
	}
	if err := m.ensureTable(ctx, tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("migrations: commit batch: %w", err)
	}
	return nil
}

// execStatements runs a schema's queued statements on tx.
func execStatements(ctx context.Context, tx *sql.Tx, s *Schema) error {
	for _, stmt := range s.Statements() {
		if stmt == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("%w\nSQL: %s", err, stmt)
		}
	}
	return nil
}

// Fresh drops all tables and re-runs all migrations from scratch.
func (m *Migrator) Fresh(ctx context.Context) error {
	m.logger.Warn("dropping all tables (migrate:fresh)")
	if err := m.dropAll(ctx); err != nil {
		return err
	}
	return m.Migrate(ctx)
}

// Status prints the status of all registered migrations.
func (m *Migrator) Status(ctx context.Context) ([]MigrationStatus, error) {
	if err := m.ensureTable(ctx, m.db); err != nil {
		return nil, err
	}
	ran, err := m.getRanWithBatch(ctx, m.db)
	if err != nil {
		return nil, err
	}
	m.sortMigrations()

	var result []MigrationStatus
	for _, nm := range m.migrations {
		info := ran[nm.name]
		result = append(result, MigrationStatus{
			Name:  nm.name,
			Ran:   info.ran,
			Batch: info.batch,
			RanAt: info.ranAt,
		})
	}
	return result, nil
}

// MigrationStatus represents one migration's current state.
type MigrationStatus struct {
	Name  string
	Ran   bool
	Batch int
	RanAt time.Time
}

// ─────────────────────────── internal helpers ──────────────────────

func (m *Migrator) ensureTable(ctx context.Context, ex execer) error {
	var q string
	switch m.driver {
	case "postgres":
		q = fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			migration VARCHAR(255) NOT NULL UNIQUE,
			batch INTEGER NOT NULL,
			ran_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`, m.quotedTable())
	default:
		q = fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s (id BIGINT AUTO_INCREMENT PRIMARY KEY, migration VARCHAR(255) NOT NULL UNIQUE, batch INT NOT NULL, ran_at DATETIME NOT NULL DEFAULT NOW()) ENGINE=InnoDB", m.quotedTable())
	}
	_, err := ex.ExecContext(ctx, q)
	return err
}

type ranInfo struct {
	ran   bool
	batch int
	ranAt time.Time
}

func (m *Migrator) getRan(ctx context.Context, ex execer) (map[string]bool, error) {
	info, err := m.getRanWithBatch(ctx, ex)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(info))
	for k, v := range info {
		out[k] = v.ran
	}
	return out, nil
}

func (m *Migrator) getRanWithBatch(ctx context.Context, ex execer) (map[string]ranInfo, error) {
	q := fmt.Sprintf("SELECT migration, batch, ran_at FROM %s", m.quotedTable())
	rows, err := ex.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]ranInfo)
	for rows.Next() {
		var name string
		var batch int
		var ranAt time.Time
		if err := rows.Scan(&name, &batch, &ranAt); err != nil {
			return nil, err
		}
		result[name] = ranInfo{ran: true, batch: batch, ranAt: ranAt}
	}
	return result, rows.Err()
}

func (m *Migrator) getBatch(ctx context.Context, ex execer, batch int) ([]string, error) {
	q := fmt.Sprintf("SELECT migration FROM %s WHERE batch = %d ORDER BY migration ASC", m.quotedTable(), batch)
	rows, err := ex.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func (m *Migrator) lastBatch(ctx context.Context, ex execer) (int, error) {
	q := fmt.Sprintf("SELECT COALESCE(MAX(batch),0) FROM %s", m.quotedTable())
	row := ex.QueryRowContext(ctx, q)
	var b int
	return b, row.Scan(&b)
}

// execer is the subset of *sql.DB and *sql.Tx the bookkeeping queries use, so
// they can run on the locked batch transaction.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (m *Migrator) recordRanExec(ctx context.Context, ex execer, name string, batch int) error {
	q := fmt.Sprintf("INSERT INTO %s (migration, batch, ran_at) VALUES (?, ?, ?)", m.quotedTable())
	if m.driver == "postgres" {
		q = fmt.Sprintf(`INSERT INTO %s (migration, batch, ran_at) VALUES ($1, $2, $3)`, m.quotedTable())
	}
	_, err := ex.ExecContext(ctx, q, name, batch, time.Now())
	return err
}

func (m *Migrator) deleteRan(ctx context.Context, ex execer, name string) error {
	q := fmt.Sprintf("DELETE FROM %s WHERE migration = ?", m.quotedTable())
	if m.driver == "postgres" {
		q = fmt.Sprintf("DELETE FROM %s WHERE migration = $1", m.quotedTable())
	}
	_, err := ex.ExecContext(ctx, q, name)
	return err
}

func (m *Migrator) dropAll(ctx context.Context) error {
	if m.driver == "postgres" {
		// Two separate Execs: pgx v5's extended protocol rejects
		// multi-statement commands, so "DROP ...; CREATE ...;" in one
		// Exec fails at runtime.
		if _, err := m.db.ExecContext(ctx, "DROP SCHEMA public CASCADE"); err != nil {
			return err
		}
		_, err := m.db.ExecContext(ctx, "CREATE SCHEMA public")
		return err
	}
	// For MySQL: get all tables and drop them
	rows, err := m.db.QueryContext(ctx, "SHOW TABLES")
	if err != nil {
		return err
	}
	var tables []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return err
		}
		tables = append(tables, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(tables) == 0 {
		return nil
	}
	// FOREIGN_KEY_CHECKS is per-session: disable it and drop on one connection,
	// and restore it before that connection goes back to the pool.
	conn, err := m.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "SET FOREIGN_KEY_CHECKS=0"); err != nil {
		return err
	}
	for _, t := range tables {
		if _, err = conn.ExecContext(ctx, "DROP TABLE IF EXISTS "+quoteIdent(m.driver, t)); err != nil {
			break
		}
	}
	if _, rerr := conn.ExecContext(context.WithoutCancel(ctx), "SET FOREIGN_KEY_CHECKS=1"); err == nil {
		err = rerr
	}
	return err
}

func (m *Migrator) quotedTable() string {
	return quoteIdent(m.driver, m.tableName)
}

func (m *Migrator) sortMigrations() {
	sort.Slice(m.migrations, func(i, j int) bool {
		return m.migrations[i].name < m.migrations[j].name
	})
}

func (m *Migrator) findByName(name string) (namedMigration, bool) {
	for _, nm := range m.migrations {
		if nm.name == name {
			return nm, true
		}
	}
	return namedMigration{}, false
}

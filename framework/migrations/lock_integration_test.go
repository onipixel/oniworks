package migrations

import (
	"context"
	"database/sql"
	"sync"
	"testing"
)

// slowMig holds its transaction open long enough for concurrent replicas to
// overlap with it.
type slowMig struct{ table string }

func (m slowMig) Up(s *Schema) {
	s.Raw("SELECT pg_sleep(0.3)")
	goodMig(m).Up(s)
}
func (m slowMig) Down(s *Schema) { goodMig(m).Down(s) }

// TestIntegrationConcurrentMigrateRunsOnce: replicas booting together each
// call Migrate. The advisory lock must let exactly one run the batch; the
// others see it already applied. Without the lock both ran the DDL (one
// failed) and could record the same migration twice.
func TestIntegrationConcurrentMigrateRunsOnce(t *testing.T) {
	db := openMigrationDB(t)
	ctx := context.Background()
	_, _ = db.ExecContext(ctx, `DROP TABLE IF EXISTS lock_a, lock_b, oni_migrations`)
	t.Cleanup(func() { _, _ = db.ExecContext(ctx, `DROP TABLE IF EXISTS lock_a, lock_b, oni_migrations`) })
	// The realistic case: the app was deployed before, so the migrations table
	// exists. (Creating it would itself serialize the replicas and hide a
	// missing lock.)
	if err := New(db, "postgres").Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	const replicas = 6
	// Open every connection first and release all replicas at once, and give
	// the batch a 300ms window: otherwise the first replica finishes before
	// the others have even connected, and a missing lock goes unnoticed.
	db.SetMaxIdleConns(replicas)
	warm := make([]*sql.Conn, replicas)
	for i := range warm {
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		warm[i] = c
	}
	for _, c := range warm {
		_ = c.Close() // back to the idle pool, still connected
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, replicas)
	for range replicas {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m := New(db, "postgres")
			m.Register("0001_lock_a", slowMig{table: "lock_a"})
			m.Register("0002_lock_b", goodMig{table: "lock_b"})
			<-start
			errs <- m.Migrate(ctx)
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("a replica's Migrate failed: %v", err)
		}
	}
	var records, distinct int
	if err := db.QueryRowContext(ctx, `SELECT count(*), count(DISTINCT migration) FROM oni_migrations`).Scan(&records, &distinct); err != nil {
		t.Fatal(err)
	}
	if records != 2 || distinct != 2 {
		t.Fatalf("migration records: %d rows, %d distinct; want 2 and 2", records, distinct)
	}
}

// TestIntegrationRollbackIsAtomic: Rollback drops the tables and deletes the
// records in one transaction, so the next Migrate re-creates cleanly.
func TestIntegrationRollbackIsAtomic(t *testing.T) {
	db := openMigrationDB(t)
	ctx := context.Background()
	_, _ = db.ExecContext(ctx, `DROP TABLE IF EXISTS rb_a, oni_migrations`)
	t.Cleanup(func() { _, _ = db.ExecContext(ctx, `DROP TABLE IF EXISTS rb_a, oni_migrations`) })

	m := New(db, "postgres")
	m.Register("0001_rb_a", goodMig{table: "rb_a"})
	if err := m.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var tables, records int
	_ = db.QueryRowContext(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'rb_a'`).Scan(&tables)
	_ = db.QueryRowContext(ctx, `SELECT count(*) FROM oni_migrations`).Scan(&records)
	if tables != 0 || records != 0 {
		t.Fatalf("after rollback: %d tables, %d records; want 0 and 0", tables, records)
	}
	if err := m.Migrate(ctx); err != nil {
		t.Fatalf("re-migrate after rollback: %v", err)
	}
}

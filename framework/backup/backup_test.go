package backup

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/onipixel/oniworks/framework/storage"
)

// failDisk is a storage.Disk whose Put fails immediately without reading the
// stream — the worst case for the pipe deadlock regression.
type failDisk struct{ storage.Disk }

var errPutRefused = errors.New("put refused")

func (failDisk) Put(_ context.Context, _ string, _ io.Reader, _ ...storage.PutOptions) error {
	return errPutRefused
}

// TestUploadAcceptsStorageDisk is a compile-time regression: Upload must accept
// the real storage.Disk interface (the old anonymous non-variadic Put interface
// could never be satisfied by any driver).
func TestUploadAcceptsStorageDisk(t *testing.T) {
	local, err := storage.NewLocal(t.TempDir(), "http://example.test")
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	var disk storage.Disk = local

	m := New(Config{Driver: "not-a-driver", DBName: "db", BackupDir: t.TempDir()})
	if err := Upload(context.Background(), m, disk, "b.sql.gz"); err == nil {
		t.Fatal("expected error for unsupported driver")
	}
}

// TestUploadPutErrorDoesNotHang is the pipe-leak regression: when the disk's
// Put fails without consuming the stream, Upload must close the pipe and
// return promptly instead of blocking forever on the dump goroutine.
func TestUploadPutErrorDoesNotHang(t *testing.T) {
	m := New(Config{Driver: DriverPostgres, DBName: "db", BackupDir: t.TempDir()})

	done := make(chan error, 1)
	go func() {
		done <- Upload(context.Background(), m, failDisk{}, "b.sql.gz")
	}()

	select {
	case err := <-done:
		if !errors.Is(err, errPutRefused) {
			t.Fatalf("got %v, want errPutRefused", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Upload deadlocked after Put failure (pipe never closed)")
	}
}

// TestBackupUnsupportedDriverLeavesNoFile verifies an unsupported driver errors
// out before creating an empty backup file.
func TestBackupUnsupportedDriverLeavesNoFile(t *testing.T) {
	dir := t.TempDir()
	m := New(Config{Driver: "sqlite", DBName: "db", BackupDir: dir})
	if _, err := m.Backup(context.Background()); err == nil {
		t.Fatal("expected error for unsupported driver")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("unsupported driver left files behind: %v", entries)
	}
}

func TestRestoreAndDumpArgs(t *testing.T) {
	m := New(Config{Host: "h", Port: 5432, User: "u", DBName: "db"})
	has := func(args []string, want ...string) bool {
		for i := range args {
			if i+len(want) <= len(args) && slices.Equal(args[i:i+len(want)], want) {
				return true
			}
		}
		return false
	}
	psql := m.psqlCmd(context.Background()).Args
	if !has(psql, "-v", "ON_ERROR_STOP=1") || !has(psql, "--single-transaction") {
		t.Errorf("psql args = %v", psql)
	}
	if dump := m.mysqlDumpCmd(context.Background()).Args; !has(dump, "--single-transaction") || dump[len(dump)-1] != "db" {
		t.Errorf("mysqldump args = %v", dump)
	}
}

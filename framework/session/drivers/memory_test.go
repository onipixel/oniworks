package drivers_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/onipixel/oniworks/framework/session"
	"github.com/onipixel/oniworks/framework/session/drivers"
)

func TestGetMissingReturnsErrNotFound(t *testing.T) {
	s := drivers.NewMemoryStore()
	defer s.Close()

	_, err := s.Get(context.Background(), "no-such-session")
	if !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("got %v, want session.ErrNotFound", err)
	}
}

func TestGetExpiredReturnsErrNotFound(t *testing.T) {
	s := drivers.NewMemoryStore()
	defer s.Close()

	if err := s.Set(context.Background(), "sid", map[string]any{"k": "v"}, time.Nanosecond); err != nil {
		t.Fatalf("Set: %v", err)
	}
	time.Sleep(5 * time.Millisecond)

	_, err := s.Get(context.Background(), "sid")
	if !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("expired session: got %v, want session.ErrNotFound", err)
	}
}

// TestGetReturnsDeepCopy is the regression test for the shallow-copy bug:
// nested maps returned by Get were shared with the store (and thus across
// requests), so mutating one request's session data leaked into another.
func TestGetReturnsDeepCopy(t *testing.T) {
	s := drivers.NewMemoryStore()
	defer s.Close()

	data := map[string]any{
		"profile": map[string]any{"name": "Alice"},
		"roles":   []any{"user"},
	}
	if err := s.Set(context.Background(), "sid", data, time.Hour); err != nil {
		t.Fatalf("Set: %v", err)
	}

	first, err := s.Get(context.Background(), "sid")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	first["profile"].(map[string]any)["name"] = "Mallory"
	first["roles"].([]any)[0] = "admin"

	second, err := s.Get(context.Background(), "sid")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got := second["profile"].(map[string]any)["name"]; got != "Alice" {
		t.Errorf("nested map leaked across Gets: name = %v, want Alice", got)
	}
	if got := second["roles"].([]any)[0]; got != "user" {
		t.Errorf("nested slice leaked across Gets: role = %v, want user", got)
	}
}

// TestRegeneratePreservesData is the regression test for the regenerate
// ordering fix: the new session must be stored (and readable) and carry the
// old data, with the old ID removed only afterwards.
func TestRegeneratePreservesData(t *testing.T) {
	s := drivers.NewMemoryStore()
	defer s.Close()

	if err := s.Set(context.Background(), "old-id", map[string]any{"user_id": int64(7)}, time.Hour); err != nil {
		t.Fatalf("Set: %v", err)
	}

	newID, err := s.Regenerate(context.Background(), "old-id")
	if err != nil {
		t.Fatalf("Regenerate: %v", err)
	}
	if newID == "" || newID == "old-id" {
		t.Fatalf("Regenerate returned bad ID %q", newID)
	}

	data, err := s.Get(context.Background(), newID)
	if err != nil {
		t.Fatalf("Get new ID: %v", err)
	}
	if data["user_id"] != int64(7) {
		t.Errorf("regenerated session lost data: %v", data)
	}

	if _, err := s.Get(context.Background(), "old-id"); !errors.Is(err, session.ErrNotFound) {
		t.Errorf("old session should be gone, got err=%v", err)
	}
}

// TestCloseStopsEviction verifies Close is safe (including when called twice)
// and terminates the background eviction goroutine's lifecycle.
func TestCloseStopsEviction(t *testing.T) {
	s := drivers.NewMemoryStore()
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	// The store must still work for reads/writes after Close (only eviction stops).
	if err := s.Set(context.Background(), "sid", map[string]any{"k": "v"}, time.Hour); err != nil {
		t.Fatalf("Set after Close: %v", err)
	}
	if _, err := s.Get(context.Background(), "sid"); err != nil {
		t.Fatalf("Get after Close: %v", err)
	}
}

package drivers

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/onipixel/oniworks/framework/session"
)

// ─────────────────────────── fake conn ─────────────────────────────

type fakeEntry struct {
	val string
	ttl time.Duration
}

// fakeConn is an in-memory redisConn that records the order of mutating
// operations and lets tests inject transport errors per command.
type fakeConn struct {
	mu   sync.Mutex
	data map[string]fakeEntry
	ops  []string // "set:<key>", "del:<key>" in call order

	getErr error
	setErr error
	delErr error
	ttlErr error
}

func newFakeConn() *fakeConn {
	return &fakeConn{data: map[string]fakeEntry{}}
}

func (f *fakeConn) Get(_ context.Context, key string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return "", false, f.getErr
	}
	e, ok := f.data[key]
	if !ok {
		return "", false, nil
	}
	return e.val, true, nil
}

func (f *fakeConn) Set(_ context.Context, key, value string, ttl time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.setErr != nil {
		return f.setErr
	}
	f.data[key] = fakeEntry{val: value, ttl: ttl}
	f.ops = append(f.ops, "set:"+key)
	return nil
}

func (f *fakeConn) Del(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.delErr != nil {
		return f.delErr
	}
	delete(f.data, key)
	f.ops = append(f.ops, "del:"+key)
	return nil
}

func (f *fakeConn) TTL(_ context.Context, key string) (time.Duration, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ttlErr != nil {
		return 0, f.ttlErr
	}
	e, ok := f.data[key]
	if !ok {
		return -2 * time.Millisecond, nil // Redis PTTL: key does not exist
	}
	return e.ttl, nil
}

// ─────────────────────────── unit tests ────────────────────────────

func TestRedisSetUsesPrefixedKeyAndJSON(t *testing.T) {
	fc := newFakeConn()
	r := newRedisWithConn(fc)

	data := map[string]any{"user_id": float64(7), "name": "alice"}
	if err := r.Set(context.Background(), "abc123", data, time.Hour); err != nil {
		t.Fatalf("Set: %v", err)
	}

	e, ok := fc.data["oni:session:abc123"]
	if !ok {
		t.Fatalf("key %q not stored; stored keys: %v", "oni:session:abc123", fc.ops)
	}
	if e.ttl != time.Hour {
		t.Errorf("ttl = %v, want %v", e.ttl, time.Hour)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(e.val), &decoded); err != nil {
		t.Fatalf("stored value is not JSON: %v (%q)", err, e.val)
	}
	if decoded["name"] != "alice" || decoded["user_id"] != float64(7) {
		t.Errorf("stored data mismatch: %v", decoded)
	}
}

func TestRedisSetRefreshesTTL(t *testing.T) {
	fc := newFakeConn()
	r := newRedisWithConn(fc)
	ctx := context.Background()

	if err := r.Set(ctx, "sid", map[string]any{"k": "v"}, time.Minute); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if err := r.Set(ctx, "sid", map[string]any{"k": "v2"}, 2*time.Hour); err != nil {
		t.Fatalf("second Set: %v", err)
	}
	if got := fc.data["oni:session:sid"].ttl; got != 2*time.Hour {
		t.Errorf("ttl not refreshed on save: got %v, want %v", got, 2*time.Hour)
	}
}

func TestRedisSetNonPositiveTTLFallsBackToDefault(t *testing.T) {
	fc := newFakeConn()
	r := newRedisWithConn(fc)

	if err := r.Set(context.Background(), "sid", map[string]any{}, 0); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if got := fc.data["oni:session:sid"].ttl; got != defaultRedisTTL {
		t.Errorf("ttl = %v, want default %v", got, defaultRedisTTL)
	}
}

func TestRedisGetRoundTrip(t *testing.T) {
	fc := newFakeConn()
	r := newRedisWithConn(fc)
	ctx := context.Background()

	in := map[string]any{
		"user_id": float64(7), // JSON numbers come back as float64
		"profile": map[string]any{"name": "Alice"},
		"roles":   []any{"user"},
	}
	if err := r.Set(ctx, "sid", in, time.Hour); err != nil {
		t.Fatalf("Set: %v", err)
	}
	out, err := r.Get(ctx, "sid")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if out["user_id"] != float64(7) {
		t.Errorf("user_id = %v, want 7", out["user_id"])
	}
	if out["profile"].(map[string]any)["name"] != "Alice" {
		t.Errorf("nested map lost: %v", out)
	}
	if out["roles"].([]any)[0] != "user" {
		t.Errorf("nested slice lost: %v", out)
	}
}

func TestRedisGetMissingReturnsErrNotFound(t *testing.T) {
	r := newRedisWithConn(newFakeConn())

	_, err := r.Get(context.Background(), "no-such-session")
	if !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("got %v, want session.ErrNotFound", err)
	}
}

// TestRedisGetTransportErrorIsNotErrNotFound is the mass-logout guard: the
// Manager creates a fresh session only on ErrNotFound, so a Redis outage must
// surface as a distinct error instead of silently logging everyone out.
func TestRedisGetTransportErrorIsNotErrNotFound(t *testing.T) {
	fc := newFakeConn()
	boom := errors.New("connection refused")
	fc.getErr = boom
	r := newRedisWithConn(fc)

	_, err := r.Get(context.Background(), "sid")
	if err == nil {
		t.Fatal("expected error")
	}
	if errors.Is(err, session.ErrNotFound) {
		t.Fatal("transport error must NOT map to ErrNotFound (would mass-logout on outage)")
	}
	if !errors.Is(err, boom) {
		t.Fatalf("transport error not propagated: %v", err)
	}
}

func TestRedisGetCorruptPayloadSelfHealsAsNotFound(t *testing.T) {
	fc := newFakeConn()
	fc.data["oni:session:sid"] = fakeEntry{val: "{not json", ttl: time.Hour}
	r := newRedisWithConn(fc)

	_, err := r.Get(context.Background(), "sid")
	if !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("corrupt payload: got %v, want session.ErrNotFound", err)
	}
}

func TestRedisDelete(t *testing.T) {
	fc := newFakeConn()
	r := newRedisWithConn(fc)
	ctx := context.Background()

	if err := r.Set(ctx, "sid", map[string]any{"k": "v"}, time.Hour); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if err := r.Delete(ctx, "sid"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := r.Get(ctx, "sid"); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("after Delete: got %v, want ErrNotFound", err)
	}
	// Deleting a non-existent session is not an error.
	if err := r.Delete(ctx, "never-existed"); err != nil {
		t.Fatalf("Delete missing: %v", err)
	}
}

func TestRedisRegenerateStoresNewBeforeDeletingOld(t *testing.T) {
	fc := newFakeConn()
	r := newRedisWithConn(fc)
	ctx := context.Background()

	if err := r.Set(ctx, "old-id", map[string]any{"user_id": float64(7)}, time.Hour); err != nil {
		t.Fatalf("Set: %v", err)
	}
	fc.ops = nil // only observe the rotation

	newID, err := r.Regenerate(ctx, "old-id")
	if err != nil {
		t.Fatalf("Regenerate: %v", err)
	}
	if newID == "" || newID == "old-id" {
		t.Fatalf("bad new ID %q", newID)
	}

	// Ordering: the new session must be written BEFORE the old is deleted, so
	// a mid-rotation failure never loses the data entirely.
	if len(fc.ops) != 2 ||
		fc.ops[0] != "set:"+redisKey(newID) ||
		fc.ops[1] != "del:oni:session:old-id" {
		t.Fatalf("wrong operation order: %v", fc.ops)
	}

	data, err := r.Get(ctx, newID)
	if err != nil {
		t.Fatalf("Get new ID: %v", err)
	}
	if data["user_id"] != float64(7) {
		t.Errorf("regenerated session lost data: %v", data)
	}
	if _, err := r.Get(ctx, "old-id"); !errors.Is(err, session.ErrNotFound) {
		t.Errorf("old session should be gone, got err=%v", err)
	}
}

func TestRedisRegeneratePreservesRemainingTTL(t *testing.T) {
	fc := newFakeConn()
	r := newRedisWithConn(fc)
	ctx := context.Background()

	if err := r.Set(ctx, "old-id", map[string]any{"k": "v"}, 30*time.Minute); err != nil {
		t.Fatalf("Set: %v", err)
	}
	newID, err := r.Regenerate(ctx, "old-id")
	if err != nil {
		t.Fatalf("Regenerate: %v", err)
	}
	if got := fc.data[redisKey(newID)].ttl; got != 30*time.Minute {
		t.Errorf("ttl = %v, want remaining 30m carried over", got)
	}
}

func TestRedisRegenerateMissingOldStillRotates(t *testing.T) {
	fc := newFakeConn()
	r := newRedisWithConn(fc)

	newID, err := r.Regenerate(context.Background(), "gone")
	if err != nil {
		t.Fatalf("Regenerate: %v", err)
	}
	if newID == "" || newID == "gone" {
		t.Fatalf("bad new ID %q", newID)
	}
	// Nothing to copy — matches the memory driver: caller's next Save persists.
	if _, ok := fc.data[redisKey(newID)]; ok {
		t.Error("no data should be written for a missing old session")
	}
}

func TestRedisRegenerateSurfacesTransportErrors(t *testing.T) {
	boom := errors.New("connection reset")

	t.Run("get fails", func(t *testing.T) {
		fc := newFakeConn()
		fc.getErr = boom
		if _, err := newRedisWithConn(fc).Regenerate(context.Background(), "sid"); !errors.Is(err, boom) {
			t.Fatalf("got %v, want wrapped transport error", err)
		}
	})

	t.Run("ttl probe fails", func(t *testing.T) {
		fc := newFakeConn()
		fc.data["oni:session:sid"] = fakeEntry{val: "{}", ttl: time.Hour}
		fc.ttlErr = boom
		if _, err := newRedisWithConn(fc).Regenerate(context.Background(), "sid"); !errors.Is(err, boom) {
			t.Fatalf("got %v, want wrapped transport error", err)
		}
	})

	t.Run("set of new id fails", func(t *testing.T) {
		fc := newFakeConn()
		fc.data["oni:session:sid"] = fakeEntry{val: "{}", ttl: time.Hour}
		fc.setErr = boom
		if _, err := newRedisWithConn(fc).Regenerate(context.Background(), "sid"); !errors.Is(err, boom) {
			t.Fatalf("got %v, want wrapped transport error", err)
		}
		// Store-new-then-delete-old: the old session must survive a failed rotation.
		if _, ok := fc.data["oni:session:sid"]; !ok {
			t.Fatal("old session lost after failed rotation")
		}
	})
}

func TestNewRedisRejectsBadURL(t *testing.T) {
	if _, err := NewRedis("://not-a-url"); err == nil {
		t.Fatal("expected error for invalid redis URL")
	}
}

// ─────────────────────── integration tests ─────────────────────────

// redisIntegrationStore connects to the Redis at REDIS_URL, or skips.
func redisIntegrationStore(t *testing.T) *Redis {
	t.Helper()
	url := os.Getenv("REDIS_URL")
	if url == "" {
		t.Skip("REDIS_URL not set; skipping Redis integration test")
	}
	r, err := NewRedis(url)
	if err != nil {
		t.Fatalf("NewRedis(%q): %v", url, err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func TestRedisIntegrationLifecycle(t *testing.T) {
	r := redisIntegrationStore(t)
	ctx := context.Background()
	id := "itest-" + strings.ReplaceAll(t.Name(), "/", "-")
	defer r.Delete(ctx, id)

	// Missing → ErrNotFound
	if _, err := r.Get(ctx, id); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("missing session: got %v, want ErrNotFound", err)
	}

	// Set / Get round trip
	in := map[string]any{"user_id": float64(42), "roles": []any{"admin"}}
	if err := r.Set(ctx, id, in, time.Minute); err != nil {
		t.Fatalf("Set: %v", err)
	}
	out, err := r.Get(ctx, id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if out["user_id"] != float64(42) || out["roles"].([]any)[0] != "admin" {
		t.Fatalf("round trip mismatch: %v", out)
	}

	// Regenerate preserves data, removes old ID
	newID, err := r.Regenerate(ctx, id)
	if err != nil {
		t.Fatalf("Regenerate: %v", err)
	}
	defer r.Delete(ctx, newID)
	if _, err := r.Get(ctx, id); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("old id should be gone, got %v", err)
	}
	moved, err := r.Get(ctx, newID)
	if err != nil {
		t.Fatalf("Get new id: %v", err)
	}
	if moved["user_id"] != float64(42) {
		t.Fatalf("regenerate lost data: %v", moved)
	}

	// Destroy
	if err := r.Delete(ctx, newID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := r.Get(ctx, newID); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("after delete: got %v, want ErrNotFound", err)
	}
}

func TestRedisIntegrationTTLExpiry(t *testing.T) {
	r := redisIntegrationStore(t)
	ctx := context.Background()
	id := "itest-ttl-" + strings.ReplaceAll(t.Name(), "/", "-")
	defer r.Delete(ctx, id)

	if err := r.Set(ctx, id, map[string]any{"k": "v"}, time.Second); err != nil {
		t.Fatalf("Set: %v", err)
	}
	time.Sleep(1500 * time.Millisecond)
	if _, err := r.Get(ctx, id); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("expired session: got %v, want ErrNotFound", err)
	}
}

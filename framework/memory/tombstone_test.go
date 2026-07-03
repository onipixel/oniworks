package memory

import (
	"testing"
	"time"
)

func newTombstoneTestStore(t *testing.T) *Store {
	t.Helper()
	s := New(Options{NodeID: "local"})
	t.Cleanup(func() { _ = s.Shutdown() })
	return s
}

func hasTombstone(s *Store, key string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.tombs[key]
	return ok
}

// TestStaleRemoteSetDoesNotResurrectDeletedKey is the core reordering
// regression: a delete followed by a late/duplicated remote set with an older
// clock must NOT bring the key back.
func TestStaleRemoteSetDoesNotResurrectDeletedKey(t *testing.T) {
	s := newTombstoneTestStore(t)

	remote := ClockValue{NodeID: "remote", TS: 1, Vector: map[string]uint64{"remote": 1}}
	if !s.applyRemoteSet("k", "v1", time.Time{}, remote) {
		t.Fatal("initial remote set should apply")
	}

	// Local delete is causally after the set (its clock was merged).
	s.Delete("k")
	if !hasTombstone(s, "k") {
		t.Fatal("Delete should leave a tombstone")
	}

	// The same remote set arrives again, reordered.
	if s.applyRemoteSet("k", "v1", time.Time{}, remote) {
		t.Fatal("stale remote set must be rejected by the tombstone")
	}
	if _, ok := s.Get("k"); ok {
		t.Fatal("deleted key was resurrected by a stale set")
	}
}

// TestNewerRemoteSetAfterDeleteWins: a set whose clock causally dominates the
// delete must win, be applied, and clear the tombstone.
func TestNewerRemoteSetAfterDeleteWins(t *testing.T) {
	s := newTombstoneTestStore(t)

	s.Set("k", "v1", 0) // local clock {local:1}
	s.Delete("k")       // tombstone {local:2}

	// Remote node observed the delete (vector includes local:2), then wrote.
	newer := ClockValue{NodeID: "remote", TS: 1, Vector: map[string]uint64{"local": 2, "remote": 1}}
	if !s.applyRemoteSet("k", "v2", time.Time{}, newer) {
		t.Fatal("causally newer set after delete must apply")
	}
	v, ok := s.Get("k")
	if !ok || v != "v2" {
		t.Fatalf("Get after winning set: got (%v,%v), want (v2,true)", v, ok)
	}
	if hasTombstone(s, "k") {
		t.Fatal("winning set should clear the tombstone")
	}
}

// TestStaleRemoteDeleteDoesNotKillNewerSet: a reordered delete carrying an old
// clock must not remove a causally newer value.
func TestStaleRemoteDeleteDoesNotKillNewerSet(t *testing.T) {
	s := newTombstoneTestStore(t)

	old := ClockValue{NodeID: "remote", TS: 1, Vector: map[string]uint64{"remote": 1}}
	s.applyRemoteSet("k", "v1", time.Time{}, old)
	s.Set("k", "v2", 0) // local write, causally after (merged remote clock)

	s.applyRemoteDelete("k", old) // stale delete arrives late

	v, ok := s.Get("k")
	if !ok || v != "v2" {
		t.Fatalf("stale delete killed a newer set: got (%v,%v), want (v2,true)", v, ok)
	}
}

// TestRemoteDeleteAppliesAndLeavesTombstone: a delete newer than the local
// value removes it and records a tombstone against future stale sets.
func TestRemoteDeleteAppliesAndLeavesTombstone(t *testing.T) {
	s := newTombstoneTestStore(t)

	s.Set("k", "v1", 0) // local {local:1}
	del := ClockValue{NodeID: "remote", TS: 1, Vector: map[string]uint64{"local": 1, "remote": 1}}
	s.applyRemoteDelete("k", del)

	if _, ok := s.Get("k"); ok {
		t.Fatal("newer remote delete should remove the key")
	}
	if !hasTombstone(s, "k") {
		t.Fatal("remote delete should leave a tombstone")
	}

	// A stale set older than the delete stays dead.
	stale := ClockValue{NodeID: "other", TS: 1, Vector: map[string]uint64{"other": 1}}
	if s.applyRemoteSet("k", "zombie", time.Time{}, stale) {
		t.Fatal("stale set after remote delete must be rejected")
	}
}

// TestUnclockedRemoteDeleteAppliesUnconditionally preserves the legacy wire
// behavior for deletes without a clock (older peers).
func TestUnclockedRemoteDeleteAppliesUnconditionally(t *testing.T) {
	s := newTombstoneTestStore(t)
	s.Set("k", "v", 0)
	s.applyRemoteDelete("k", ClockValue{})
	if _, ok := s.Get("k"); ok {
		t.Fatal("unclocked delete should apply unconditionally")
	}
	if hasTombstone(s, "k") {
		t.Fatal("unclocked delete should not leave a tombstone")
	}
}

// TestLocalSetClearsTombstone: a fresh local write supersedes a prior delete.
func TestLocalSetClearsTombstone(t *testing.T) {
	s := newTombstoneTestStore(t)
	s.Set("k", "v1", 0)
	s.Delete("k")
	if !hasTombstone(s, "k") {
		t.Fatal("expected tombstone after delete")
	}
	s.Set("k", "v2", 0)
	if hasTombstone(s, "k") {
		t.Fatal("local set should clear the tombstone")
	}
	if v, _ := s.Get("k"); v != "v2" {
		t.Fatalf("got %v, want v2", v)
	}
}

// TestTombstoneGC verifies tombstones are garbage-collected by the eviction
// tick once they outlive the TTL.
func TestTombstoneGC(t *testing.T) {
	s := newTombstoneTestStore(t)
	s.tombstoneTTL = 10 * time.Millisecond

	s.Set("k", "v", 0)
	s.Delete("k")
	if !hasTombstone(s, "k") {
		t.Fatal("expected tombstone after delete")
	}

	time.Sleep(30 * time.Millisecond)
	s.evict()

	if hasTombstone(s, "k") {
		t.Fatal("tombstone should be GC'd after its TTL")
	}
}

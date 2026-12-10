package memory

import (
	"bytes"
	"encoding/gob"
	"encoding/json"
	"sync"
	"testing"
	"time"
)

// TestCounterMergeIsAJoin: merge must be commutative and idempotent, or two
// nodes receiving the same states in different orders would disagree.
func TestCounterMergeIsAJoin(t *testing.T) {
	a := (&counter{Base: 10}).add("n1", 5).add("n1", -2)
	b := (&counter{Base: 10}).add("n2", 7)
	ab, ba := a.merge(b), b.merge(a)
	if ab.value() != 20 || ba.value() != 20 {
		t.Fatalf("merge values %d / %d, want 20 (10 + 5 - 2 + 7)", ab.value(), ba.value())
	}
	if again := ab.merge(b).merge(a); again.value() != 20 {
		t.Fatalf("re-merging changed the value to %d", again.value())
	}
	if a.value() != 13 { // add/merge must not mutate their receiver
		t.Fatalf("receiver mutated: %d", a.value())
	}
}

// TestCounterSurvivesWire: the counter must round-trip both transports.
func TestCounterSurvivesWire(t *testing.T) {
	c := (&counter{Base: 3}).add("n1", 4).add("n2", -1)
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(gossipMsg{Type: "counter", Counter: c}); err != nil {
		t.Fatal(err)
	}
	var g gossipMsg
	if err := gob.NewDecoder(&buf).Decode(&g); err != nil || g.Counter.value() != 6 {
		t.Fatalf("gob: %v, value %v", err, g.Counter)
	}
	raw, _ := json.Marshal(redisDelta{Type: "counter", Counter: c})
	var d redisDelta
	if err := json.Unmarshal(raw, &d); err != nil || d.Counter.value() != 6 {
		t.Fatalf("json: %v, value %v", err, d.Counter)
	}
}

// TestIncrKeepsTTL: Incr used to replace the entry without its TTL, so a
// rate-limit key set to expire became permanent on its second increment.
func TestIncrKeepsTTL(t *testing.T) {
	s := newTombstoneTestStore(t)
	s.Incr("rl")
	s.Expire("rl", time.Minute)
	s.Incr("rl")
	s.mu.RLock()
	e := s.data["rl"]
	s.mu.RUnlock()
	if e.ExpiresAt.IsZero() {
		t.Fatal("Incr dropped the TTL")
	}
	if v, _ := s.GetInt64("rl"); v != 2 {
		t.Fatalf("value %d, want 2", v)
	}
}

// TestIncrOnSetValueUsesItAsBase: Incr on a Set integer continues from it, and
// a re-delivered copy of that Set must not wipe the increments.
func TestIncrOnSetValueUsesItAsBase(t *testing.T) {
	s := newTombstoneTestStore(t)
	s.Set("c", int64(10), 0)
	s.mu.RLock()
	setClock := s.data["c"].Clock
	s.mu.RUnlock()
	if v := s.IncrBy("c", 5); v != 15 {
		t.Fatalf("IncrBy = %d, want 15", v)
	}
	s.applyRemoteSet("c", int64(10), time.Time{}, setClock) // duplicate delivery
	if v, _ := s.GetInt64("c"); v != 15 {
		t.Fatalf("re-delivered base Set reset the counter to %d", v)
	}
}

// TestCountersSumAcrossNodes is the core regression: increments on two nodes
// used to stay node-local, each node seeing only its own count.
func TestCountersSumAcrossNodes(t *testing.T) {
	s1, s2 := linkedPair(t, "ctr")

	const per = 500
	var wg sync.WaitGroup
	for _, s := range []*Store{s1, s2} {
		wg.Add(1)
		go func(s *Store) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				s.Incr("hits")
				s.Decr("misses")
			}
		}(s)
	}
	wg.Wait()

	waitFor(t, "both nodes to read the cluster-wide sums", func() bool {
		h1, _ := s1.GetInt64("hits")
		h2, _ := s2.GetInt64("hits")
		m1, _ := s1.GetInt64("misses")
		m2, _ := s2.GetInt64("misses")
		return h1 == 2*per && h2 == 2*per && m1 == -2*per && m2 == -2*per
	})
}

// TestDeleteResetsCounterAcrossNodes: Delete resets the counter everywhere, and
// increments after it start again from zero on every node.
func TestDeleteResetsCounterAcrossNodes(t *testing.T) {
	s1, s2 := linkedPair(t, "rst")
	s1.IncrBy("c", 7)
	waitFor(t, "s2 to see 7", func() bool { v, _ := s2.GetInt64("c"); return v == 7 })

	s2.Delete("c")
	waitFor(t, "s1 to see the delete", func() bool { return !s1.Has("c") })

	s1.Incr("c")
	s2.Incr("c")
	waitFor(t, "both nodes to read 2", func() bool {
		v1, _ := s1.GetInt64("c")
		v2, _ := s2.GetInt64("c")
		return v1 == 2 && v2 == 2
	})
}

// TestCatchUpAfterPeerRestart is the second core regression: writes made while
// a peer was down never reached it. Now the surviving node pushes its state
// when the link comes back. The restarted peer also loads a snapshot holding a
// key the cluster deleted meanwhile; that key must not come back on either side.
func TestCatchUpAfterPeerRestart(t *testing.T) {
	addr1, addr2 := freeLoopbackAddr(t), freeLoopbackAddr(t)
	snap := t.TempDir() + "/n2.snap"
	opts2 := Options{NodeID: "cu-n2", BindAddr: addr2, GossipSecret: "s", Peers: []string{addr1}, Persist: true, SnapshotPath: snap}
	s1 := New(Options{NodeID: "cu-n1", BindAddr: addr1, GossipSecret: "s", Peers: []string{addr2}})
	defer s1.Shutdown()
	s2 := New(opts2)
	waitGossipLinked(t, s1, s2)
	s1.Set("gone", "x", 0)
	waitFor(t, "s2 to get 'gone'", func() bool { return s2.Has("gone") })

	// s2 goes down (its snapshot keeps 'gone'); s1 keeps writing.
	_ = s2.Shutdown()
	s1.Set("missed", "while-down", 0)
	s1.IncrBy("ctr", 41)
	s1.Delete("gone")

	// s2 comes back from its stale snapshot; the links reconnect both ways.
	s2 = New(opts2)
	defer s2.Shutdown()

	waitFor(t, "s2 to catch up on writes made while it was down", func() bool {
		v, _ := s2.Get("missed")
		c, _ := s2.GetInt64("ctr")
		return v == "while-down" && c == 41 && !s2.Has("gone")
	})
	time.Sleep(200 * time.Millisecond) // let s2's own catch-up push land on s1
	if s1.Has("gone") {
		t.Fatal("s2's stale snapshot resurrected a deleted key on s1")
	}
}

// TestCatchUpDeliversDeleteToStaleNode: a node that missed a delete and still
// holds the key must drop it when the deleting node reconnects.
func TestCatchUpDeliversDeleteToStaleNode(t *testing.T) {
	s1, s2 := linkedPair(t, "del")
	s1.Set("k", "v", 0)
	waitFor(t, "s2 to get k", func() bool { return s2.Has("k") })

	// Simulate s2 missing the delete delta: apply it on s1 only, without sync.
	s1.mu.Lock()
	cv := s1.clock.Tick()
	s1.tombs["k"] = s1.newTombstone(cv, s1.data["k"], time.Time{})
	delete(s1.data, "k")
	s1.mu.Unlock()

	// Reconnect: drop s1's outbound link; maintainConn redials and catches up.
	s1.gossip.mu.RLock()
	for _, pc := range s1.gossip.conns {
		pc.close()
	}
	s1.gossip.mu.RUnlock()

	waitFor(t, "s2 to apply the missed delete", func() bool { return !s2.Has("k") })
}

// TestSnapshotKeepsCounterAndClock: a restarted node must keep its counters
// (as counters, so they merge instead of double counting) and its clock (so
// its new writes beat its old ones on peers).
func TestSnapshotKeepsCounterAndClock(t *testing.T) {
	path := t.TempDir() + "/snap.gob"
	a := New(Options{NodeID: "snap-n", Persist: true, SnapshotPath: path})
	a.IncrBy("c", 3)
	a.Set("k", "v", 0)
	a.mu.RLock()
	before := a.data["k"].Clock
	a.mu.RUnlock()
	if err := a.Shutdown(); err != nil {
		t.Fatal(err)
	}

	b := New(Options{NodeID: "snap-n", Persist: true, SnapshotPath: path})
	defer b.Shutdown()
	if v := b.Incr("c"); v != 4 {
		t.Fatalf("restored counter Incr = %d, want 4", v)
	}
	b.Set("k", "v2", 0)
	b.mu.RLock()
	after := b.data["k"].Clock
	b.mu.RUnlock()
	if !after.After(before) {
		t.Fatalf("post-restart write %v does not beat the pre-restart one %v", after, before)
	}
}

// TestCatchUpTombstoneKeepsItsGCTime: re-pushed tombstones must not be renewed,
// or two peers would keep a deleted key's tombstone alive forever.
func TestCatchUpTombstoneKeepsItsGCTime(t *testing.T) {
	s := newTombstoneTestStore(t)
	until := time.Now().Add(time.Minute)
	clock := ClockValue{NodeID: "remote", TS: 1, Vector: map[string]uint64{"remote": 1}}
	s.applyRemoteDelete("k", clock, until)
	s.mu.RLock()
	got := s.tombs["k"].until
	s.mu.RUnlock()
	if !got.Equal(until) {
		t.Fatalf("tombstone GC time %v, want the sender's %v", got, until)
	}
}

// linkedPair starts two stores that dial each other and waits until both
// directions carry deltas.
func linkedPair(t *testing.T, prefix string) (*Store, *Store) {
	t.Helper()
	addr1, addr2 := freeLoopbackAddr(t), freeLoopbackAddr(t)
	s1 := New(Options{NodeID: prefix + "-n1", BindAddr: addr1, GossipSecret: "s", Peers: []string{addr2}})
	t.Cleanup(func() { _ = s1.Shutdown() })
	s2 := New(Options{NodeID: prefix + "-n2", BindAddr: addr2, GossipSecret: "s", Peers: []string{addr1}})
	t.Cleanup(func() { _ = s2.Shutdown() })
	waitGossipLinked(t, s1, s2)
	waitGossipLinked(t, s2, s1)
	return s1, s2
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

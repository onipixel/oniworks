package memory

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func ctx5s(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// ─────────────────────────── single node ─────────────────────────────

func TestLockSingleNode(t *testing.T) {
	s := New(Options{NodeID: "solo"})
	defer s.Shutdown()
	ctx := ctx5s(t)

	a, err := s.Lock(ctx, "job", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lock(ctx, "job", time.Minute); !errors.Is(err, ErrLocked) {
		t.Fatalf("second Lock = %v, want ErrLocked", err)
	}
	if err := a.Renew(ctx, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := a.Unlock(ctx); err != nil {
		t.Fatal(err)
	}
	b, err := s.Lock(ctx, "job", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if b.Token() <= a.Token() {
		t.Fatalf("fencing token did not increase: %d then %d", a.Token(), b.Token())
	}
	if err := a.Unlock(ctx); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale lease Unlock = %v, want ErrLeaseLost", err)
	}
}

func TestLockExpiresSingleNode(t *testing.T) {
	s := New(Options{NodeID: "solo"})
	defer s.Shutdown()
	ctx := ctx5s(t)
	l, err := s.Lock(ctx, "short", 150*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the lock to expire", func() bool {
		_, err := s.Lock(ctx, "short", time.Minute)
		return err == nil
	})
	if err := l.Renew(ctx, time.Minute); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("Renew of an expired lease = %v, want ErrLeaseLost", err)
	}
}

func TestCompareAndSwapCtxSingleNode(t *testing.T) {
	s := New(Options{NodeID: "solo"})
	defer s.Shutdown()
	ctx := ctx5s(t)
	ok, v1, err := s.CompareAndSwapCtx(ctx, "cfg", 0, "a", 0)
	if err != nil || !ok {
		t.Fatalf("create: %v %v", ok, err)
	}
	if ok, cur, _ := s.CompareAndSwapCtx(ctx, "cfg", 0, "b", 0); ok || cur != v1 {
		t.Fatalf("create twice: ok=%v version=%d (want false, %d)", ok, cur, v1)
	}
	ok, v2, _ := s.CompareAndSwapCtx(ctx, "cfg", v1, "b", 0)
	if !ok || v2 <= v1 {
		t.Fatalf("swap: %v %d", ok, v2)
	}
	val, ver, found, err := s.CGet(ctx, "cfg")
	if err != nil || !found || val != "b" || ver != v2 {
		t.Fatalf("CGet = %v %d %v %v", val, ver, found, err)
	}
	if err := s.CDelete(ctx, "cfg"); err != nil {
		t.Fatal(err)
	}
	if _, _, found, _ := s.CGet(ctx, "cfg"); found {
		t.Fatal("deleted key still found")
	}
}

func TestCoordinatedOpsRefusedWithoutIDs(t *testing.T) {
	addr := freeLoopbackAddr(t)
	s := New(Options{NodeID: "g1", BindAddr: addr, Peers: []string{freeLoopbackAddr(t)}, GossipSecret: "s"})
	defer s.Shutdown()
	if _, err := s.Lock(ctx5s(t), "x", time.Minute); !errors.Is(err, ErrNotClustered) {
		t.Fatalf("Lock on a gossip-only cluster = %v, want ErrNotClustered", err)
	}
}

func TestSchedulerLockClaimsTickOnce(t *testing.T) {
	s := New(Options{NodeID: "solo"})
	defer s.Shutdown()
	lock := s.SchedulerLock()
	ctx := ctx5s(t)
	ok1, err1 := lock(ctx, "nightly:100", time.Minute)
	ok2, err2 := lock(ctx, "nightly:100", time.Minute)
	if !ok1 || ok2 || err1 != nil || err2 != nil {
		t.Fatalf("claims: %v %v / %v %v; want true then false, no errors", ok1, err1, ok2, err2)
	}
}

// ─────────────────────────── cluster ──────────────────────────────────

// lockRetry retries across a leader change (ErrNoQuorum, timeouts).
func lockRetry(t *testing.T, s *Store, key string, ttl time.Duration) (*Lease, error) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		l, err := s.Lock(ctx, key, ttl)
		cancel()
		if err == nil || errors.Is(err, ErrLocked) || time.Now().After(deadline) {
			return l, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestClusterLockMutualExclusion: all nodes race for the same lock, round
// after round. Each round exactly one wins, and tokens only increase.
func TestClusterLockMutualExclusion(t *testing.T) {
	c := newCoordClusterSM(t, 3, 0, true)
	c.leader()
	var lastToken uint64
	for round := range 8 {
		var wins atomic.Int32
		var winner *Lease
		var mu sync.Mutex
		var wg sync.WaitGroup
		for i := range c.stores {
			wg.Add(1)
			go func(s *Store) {
				defer wg.Done()
				l, err := lockRetry(t, s, "race", time.Minute)
				if err == nil {
					wins.Add(1)
					mu.Lock()
					winner = l
					mu.Unlock()
				} else if !errors.Is(err, ErrLocked) {
					t.Errorf("round %d: %v", round, err)
				}
			}(c.stores[i])
		}
		wg.Wait()
		if wins.Load() != 1 {
			t.Fatalf("round %d: %d nodes got the lock", round, wins.Load())
		}
		if winner.Token() <= lastToken {
			t.Fatalf("round %d: token %d not above %d", round, winner.Token(), lastToken)
		}
		lastToken = winner.Token()
		if err := winner.Unlock(ctx5s(t)); err != nil {
			t.Fatal(err)
		}
	}
}

// TestClusterLockSurvivesLeaderLossThenExpires: the lock is in the log, so a
// new leader still sees it held; it frees itself after its TTL even though
// the holder never unlocks.
func TestClusterLockSurvivesLeaderLossThenExpires(t *testing.T) {
	c := newCoordClusterSM(t, 3, 0, true)
	l := c.leader()
	// TTL above one forwarding timeout: a follower's first try can go to the
	// dead leader and wait out its 2s deadline before reaching the new one.
	held, err := lockRetry(t, c.stores[l], "job", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c.stop(l)
	other := c.stores[(l+1)%3]
	if _, err := lockRetry(t, other, "job", time.Minute); !errors.Is(err, ErrLocked) {
		t.Fatalf("after leader loss, Lock = %v, want ErrLocked (still held)", err)
	}
	waitFor(t, "the lease to expire on the new leader", func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		nl, err := other.Lock(ctx, "job", time.Minute)
		if err == nil && nl.Token() <= held.Token() {
			t.Fatalf("new token %d not above the expired lease's %d", nl.Token(), held.Token())
		}
		return err == nil
	})
}

// TestClusterCGetIsLinearizable: a write acknowledged on one node is visible
// to CGet on any other node immediately: no waiting for replication.
func TestClusterCGetIsLinearizable(t *testing.T) {
	c := newCoordClusterSM(t, 3, 0, true)
	c.leader()
	var version uint64
	for i := range 20 {
		w, r := c.stores[i%3], c.stores[(i+1)%3]
		ok, v, err := w.CompareAndSwapCtx(ctx5s(t), "counter", version, int64(i), 0)
		if err != nil || !ok {
			t.Fatalf("write %d: ok=%v err=%v", i, ok, err)
		}
		version = v
		val, ver, found, err := r.CGet(ctx5s(t), "counter")
		if err != nil || !found || ver != version || val != int64(i) {
			t.Fatalf("read after write %d on another node: %v v%d found=%v err=%v (want %d v%d)", i, val, ver, found, err, i, version)
		}
	}
}

// TestClusterCASRace: concurrent CAS from every node with the same expected
// version: exactly one wins.
func TestClusterCASRace(t *testing.T) {
	c := newCoordClusterSM(t, 3, 0, true)
	c.leader()
	if ok, _, err := c.stores[0].CompareAndSwapCtx(ctx5s(t), "slot", 0, "init", 0); !ok || err != nil {
		t.Fatalf("init: %v %v", ok, err)
	}
	_, v, _, _ := c.stores[0].CGet(ctx5s(t), "slot")
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := range c.stores {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ok, _, err := c.stores[i].CompareAndSwapCtx(ctx5s(t), "slot", v, i, 0)
			if err != nil {
				t.Error(err)
			}
			if ok {
				wins.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d CAS calls won with the same expected version", wins.Load())
	}
}

func TestClusterLockNoQuorum(t *testing.T) {
	c := newCoordClusterSM(t, 3, 0, true)
	c.leader()
	c.stop(1)
	c.stop(2)
	waitFor(t, "the lone node to give up leadership", func() bool { return !c.stores[0].coord.isLeader() })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := c.stores[0].Lock(ctx, "x", time.Minute)
	if !errors.Is(err, ErrNoQuorum) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Lock without a majority = %v", err)
	}
	if _, _, _, err := c.stores[0].CGet(ctx, "x"); err == nil {
		t.Fatal("CGet without a majority must fail, not serve a possibly stale value")
	}
}

func TestOversizedCommandRefused(t *testing.T) {
	s := New(Options{NodeID: "solo"})
	defer s.Shutdown()
	big := make([]byte, MaxCommandBytes+1)
	if _, _, err := s.CompareAndSwapCtx(ctx5s(t), "blob", 0, big, 0); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("CAS with a %d-byte value = %v, want ErrTooLarge", len(big), err)
	}
	if err := s.QueuePush(ctx5s(t), "q", "j", big, time.Now()); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("QueuePush with a %d-byte job = %v, want ErrTooLarge", len(big), err)
	}
}

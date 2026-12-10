package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

// logSM is a test state machine: the ordered list of applied commands.
type logSM struct {
	mu       sync.Mutex
	log      []string
	restores int
}

func (l *logSM) apply(_ uint64, cmd []byte) any {
	l.mu.Lock()
	l.log = append(l.log, string(cmd))
	l.mu.Unlock()
	return nil
}
func (l *logSM) snapshot() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, _ := json.Marshal(l.log)
	return b
}
func (l *logSM) restore(data []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.log = nil
	l.restores++
	_ = json.Unmarshal(data, &l.log)
}
func (l *logSM) get() []string { l.mu.Lock(); defer l.mu.Unlock(); return slices.Clone(l.log) }

// coordCluster runs n real stores on loopback with id@addr peers. A node can
// be stopped and restarted on the same address and data directory.
type coordCluster struct {
	t       *testing.T
	ids     []string
	addrs   []string
	dirs    []string
	peers   []string
	stores  []*Store
	sms     []*logSM
	compact uint64
	realSM  bool // run the real lock/CAS state machine instead of logSM
}

func newCoordCluster(t *testing.T, n int, compact uint64) *coordCluster {
	return newCoordClusterSM(t, n, compact, false)
}

func newCoordClusterSM(t *testing.T, n int, compact uint64, realSM bool) *coordCluster {
	c := &coordCluster{t: t, compact: compact, realSM: realSM}
	for i := range n {
		c.ids = append(c.ids, fmt.Sprintf("c%d", i+1))
		c.addrs = append(c.addrs, freeLoopbackAddr(t))
		c.dirs = append(c.dirs, t.TempDir())
	}
	for i := range n {
		c.peers = append(c.peers, c.ids[i]+"@"+c.addrs[i])
	}
	c.stores, c.sms = make([]*Store, n), make([]*logSM, n)
	for i := range n {
		c.start(i)
	}
	t.Cleanup(func() {
		for i := range c.stores {
			c.stop(i)
		}
	})
	return c
}

func (c *coordCluster) start(i int) {
	c.sms[i] = &logSM{}
	var sm coordStateMachine = c.sms[i]
	if c.realSM {
		sm = nil
	}
	c.stores[i] = New(Options{
		NodeID: c.ids[i], BindAddr: c.addrs[i], Peers: c.peers, GossipSecret: "s",
		DataDir: c.dirs[i], coordTick: 5 * time.Millisecond, coordSM: sm, coordSnap: c.compact,
	})
	if c.stores[i].coord == nil {
		c.t.Fatalf("node %s started without coordination", c.ids[i])
	}
}

func (c *coordCluster) stop(i int) {
	if c.stores[i] != nil {
		_ = c.stores[i].Shutdown()
		c.stores[i] = nil
	}
}

// leader waits for exactly one running node to lead.
func (c *coordCluster) leader() int {
	c.t.Helper()
	var found int
	// Every running node must know the leader too: one that hasn't heard its
	// first heartbeat yet answers a call with ErrNoQuorum.
	waitFor(c.t, "a single leader that every node knows", func() bool {
		n, lead := 0, uint64(0)
		for i, s := range c.stores {
			if s != nil && s.coord.isLeader() {
				found, n, lead = i, n+1, s.coord.self
			}
		}
		for _, s := range c.stores {
			if s != nil {
				s.coord.mu.Lock()
				known := s.coord.leader
				s.coord.mu.Unlock()
				if known != lead {
					return false
				}
			}
		}
		return n == 1
	})
	return found
}

func (c *coordCluster) propose(i int, cmd string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := c.stores[i].coord.Propose(ctx, []byte(cmd))
	return err
}

// proposeRetry retries like a client would across a leader change.
func (c *coordCluster) proposeRetry(i int, cmd string) {
	c.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		err := c.propose(i, cmd)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("node %s: propose %q: %v", c.ids[i], cmd, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// converged waits until every running node applied want, in order. A repeat
// of a command already applied is ignored: proposeRetry re-proposes after a
// timeout, and the first attempt may have committed too (the log is
// at-least-once; that is why real commands are idempotent).
func (c *coordCluster) converged(want []string) {
	c.t.Helper()
	defer func() {
		if c.t.Failed() {
			for i, s := range c.stores {
				if s != nil {
					c.t.Logf("node %s applied %d commands, want %d", c.ids[i], len(c.sms[i].get()), len(want))
				}
			}
		}
	}()
	waitFor(c.t, fmt.Sprintf("all nodes to apply the same %d commands", len(want)), func() bool {
		for i, s := range c.stores {
			if s != nil && !sameIgnoringRetries(c.sms[i].get(), want) {
				return false
			}
		}
		return true
	})
}

func sameIgnoringRetries(log, want []string) bool {
	k := 0
	for _, cmd := range log {
		switch {
		case k < len(want) && cmd == want[k]:
			k++
		case !slices.Contains(want[:k], cmd):
			return false
		}
	}
	return k == len(want)
}

// TestCoordReplicatesInOrder: commands proposed on any node (followers
// forward to the leader) are applied on every node in one order.
func TestCoordReplicatesInOrder(t *testing.T) {
	c := newCoordCluster(t, 3, 0)
	c.leader()
	var want []string
	for round := range 5 {
		for i := range c.stores {
			cmd := fmt.Sprintf("r%d-n%d", round, i)
			c.proposeRetry(i, cmd)
			want = append(want, cmd)
		}
	}
	c.converged(want)
}

// TestCoordLeaderFailover: the leader dies; the others elect a new one and
// keep committing; the old leader comes back from its WAL and catches up.
func TestCoordLeaderFailover(t *testing.T) {
	c := newCoordCluster(t, 3, 0)
	l := c.leader()
	c.proposeRetry(l, "before")
	c.stop(l)

	other := (l + 1) % 3
	c.proposeRetry(other, "during")
	c.start(l)
	c.proposeRetry(l, "after")
	c.converged([]string{"before", "during", "after"})
}

// TestCoordFullRestart: every node stops; on restart each rebuilds its state
// machine from its own WAL, with nothing lost or applied twice.
func TestCoordFullRestart(t *testing.T) {
	c := newCoordCluster(t, 3, 0)
	c.leader()
	var want []string
	for i := range 12 {
		cmd := fmt.Sprintf("cmd%d", i)
		c.proposeRetry(i%3, cmd)
		want = append(want, cmd)
	}
	c.converged(want)
	for i := range c.stores {
		c.stop(i)
	}
	for i := range c.stores {
		c.start(i)
	}
	c.leader()
	c.proposeRetry(0, "after-restart")
	c.converged(append(want, "after-restart"))
}

// TestCoordSnapshotCatchUp: with frequent compaction, a node that was down
// while the log moved on is brought back by an installed snapshot (its
// missing entries no longer exist in the leader's log), then follows along.
func TestCoordSnapshotCatchUp(t *testing.T) {
	c := newCoordCluster(t, 3, 5)
	c.leader()
	c.stop(2)
	var want []string
	for i := range 30 {
		cmd := fmt.Sprintf("s%d", i)
		c.proposeRetry(i%2, cmd)
		want = append(want, cmd)
	}
	waitFor(t, "the survivors to compact", func() bool {
		return c.stores[0].coord.snapIndexSafe() > 10 && c.stores[1].coord.snapIndexSafe() > 10
	})
	c.start(2)
	c.proposeRetry(2, "tail")
	c.converged(append(want, "tail"))
	c.sms[2].mu.Lock()
	restored := c.sms[2].restores
	c.sms[2].mu.Unlock()
	if restored == 0 {
		t.Fatal("the lagging node caught up without a snapshot: compaction never forced one")
	}
}

// TestCoordNoQuorum: a node that can't reach a majority refuses promptly
// instead of hanging past the caller's deadline.
func TestCoordNoQuorum(t *testing.T) {
	c := newCoordCluster(t, 3, 0)
	c.leader()
	c.stop(1)
	c.stop(2)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	var err error
	for err == nil && time.Since(start) < 2*time.Second {
		_, err = c.stores[0].coord.Propose(ctx, []byte("x")) // may succeed once before the leader steps down
	}
	if !errors.Is(err, ErrNoQuorum) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Propose without a majority = %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("took %v, past the deadline", time.Since(start))
	}
	if c.stores[0].coord.isLeader() {
		t.Fatal("lone node still believes it leads (CheckQuorum)")
	}
}

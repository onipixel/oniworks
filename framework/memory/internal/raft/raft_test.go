package raft

import (
	"errors"
	"math/rand"
	"testing"
)

func TestSingleNodeCommitsAlone(t *testing.T) {
	c := newCluster(t, 1, 64)
	c.elect(1, among(1))
	if err := c.nodes[1].Propose([]byte("solo")); err != nil {
		t.Fatal(err)
	}
	c.flush()
	if r := c.nodes[1]; r.commit != 2 || r.applied != 2 { // no-op + proposal
		t.Fatalf("single node: %+v", r.Status())
	}
}

func TestProposeOnFollowerFails(t *testing.T) {
	c := newCluster(t, 3, 64)
	c.elect(1, among(1, 2, 3))
	if err := c.nodes[2].Propose([]byte("x")); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("follower Propose = %v, want ErrNotLeader", err)
	}
}

// TestCheckQuorumStepsDown: a leader cut off from its majority stops acting
// as leader within an election timeout.
func TestCheckQuorumStepsDown(t *testing.T) {
	c := newCluster(t, 3, 64)
	c.elect(1, among(1, 2, 3))
	c.pump(among(1, 2, 3))
	l := c.nodes[1]
	for range 2 * l.electionTick {
		l.Tick()
		c.flush()
		c.queue = nil // partitioned: nothing gets through
	}
	if l.IsLeader() {
		t.Fatal("isolated leader kept leading")
	}
}

// TestPreVoteNoDisruption: a node that was partitioned away (and kept timing
// out) rejoins without bumping the term and deposing a healthy leader.
func TestPreVoteNoDisruption(t *testing.T) {
	c := newCluster(t, 3, 64)
	c.elect(1, among(1, 2, 3))
	c.pump(among(1, 2, 3))
	term := c.nodes[1].term

	// Node 3 is cut off and campaigns repeatedly: pre-votes only, so its term
	// stays put.
	for range 5 * c.nodes[3].electionTick {
		c.nodes[3].Tick()
		c.flush()
		c.queue = nil
	}
	if c.nodes[3].term != term {
		t.Fatalf("partitioned node bumped its term %d -> %d without winning a pre-vote", term, c.nodes[3].term)
	}

	// It rejoins: the leader keeps its term and its role.
	for range 3 {
		c.nodes[1].Tick()
		c.nodes[3].Tick()
		c.pump(among(1, 2, 3))
	}
	if !c.nodes[1].IsLeader() || c.nodes[1].term != term {
		t.Fatalf("leader disrupted: %+v", c.nodes[1].Status())
	}
}

// TestCompactAndRestart: a node restarts from a snapshot plus the entries
// after it, and hands out only the committed entries after the snapshot.
func TestCompactAndRestart(t *testing.T) {
	c := newCluster(t, 3, 64)
	c.elect(1, among(1, 2, 3))
	for range 6 {
		_ = c.nodes[1].Propose([]byte("x"))
	}
	c.pump(among(1, 2, 3))
	r, st := c.nodes[2], c.store[2]
	at := r.applied - 2
	if err := r.Compact(at, []byte("image")); err != nil {
		t.Fatal(err)
	}
	st.snap = r.snap
	var kept []Entry
	for _, e := range st.entries {
		if e.Index > at {
			kept = append(kept, e)
		}
	}
	st.entries = kept

	c.restart(2)
	rd := c.nodes[2].Ready()
	if len(rd.CommittedEntries) != 2 || rd.CommittedEntries[0].Index != at+1 {
		t.Fatalf("after restart from snapshot at %d, committed entries %v", at, rd.CommittedEntries)
	}
	if err := c.nodes[2].Compact(at+5, nil); err == nil {
		t.Fatal("compacting past the applied index should fail")
	}
}

func TestNewRejectsBadConfig(t *testing.T) {
	for name, cfg := range map[string]Config{
		"no rand":         {ID: 1, Peers: []uint64{1}, ElectionTick: 10, HeartbeatTick: 1},
		"heartbeat >= el": {ID: 1, Peers: []uint64{1}, ElectionTick: 2, HeartbeatTick: 2, Rand: rand.New(rand.NewSource(1))},
		"self not a peer": {ID: 9, Peers: []uint64{1}, ElectionTick: 10, HeartbeatTick: 1, Rand: rand.New(rand.NewSource(1))},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: New accepted a bad config", name)
				}
			}()
			New(cfg, State{})
		}()
	}
}

// TestAppendBatchesBoundedBySize: a batch stops at the byte budget (but
// always carries at least one entry), so big entries can't build a message
// the transport would refuse.
func TestAppendBatchesBoundedBySize(t *testing.T) {
	c := newCluster(t, 3, 64)
	for _, id := range c.ids {
		c.nodes[id].maxMsgBytes = 100
	}
	c.elect(1, among(1, 2, 3))
	c.pump(among(1, 2, 3))
	big := make([]byte, 60)
	for range 5 {
		_ = c.nodes[1].Propose(big)
	}
	c.flush()
	for _, m := range c.queue {
		size := 0
		for _, e := range m.Entries {
			size += len(e.Data)
		}
		if m.Type == MsgApp && len(m.Entries) > 1 && size > 100 {
			t.Fatalf("MsgApp with %d entries, %d bytes: over the 100-byte budget", len(m.Entries), size)
		}
	}
	c.pump(among(1, 2, 3))
	if c.nodes[2].commit != c.nodes[1].commit || c.nodes[1].commit < 6 {
		t.Fatalf("entries didn't replicate: leader %+v follower %+v", c.nodes[1].Status(), c.nodes[2].Status())
	}
}

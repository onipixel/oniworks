package raft

import (
	"math/rand"
	"slices"
	"testing"
)

// cluster is a hand-driven cluster for scripted scenarios: the test decides
// exactly which messages are delivered, and when nodes crash and restart.
type cluster struct {
	t     *testing.T
	ids   []uint64
	nodes map[uint64]*Raft
	store map[uint64]*simStorage
	up    map[uint64]bool
	queue []Message
	cfg   func(id uint64) Config
	reads map[uint64][]ReadState // read answers each node received
}

func newCluster(t *testing.T, size, maxMsgEntries int) *cluster {
	c := &cluster{t: t, nodes: map[uint64]*Raft{}, store: map[uint64]*simStorage{}, up: map[uint64]bool{},
		reads: map[uint64][]ReadState{}}
	for i := 1; i <= size; i++ {
		c.ids = append(c.ids, uint64(i))
	}
	c.cfg = func(id uint64) Config {
		return Config{ID: id, Peers: c.ids, ElectionTick: 10, HeartbeatTick: 1,
			MaxMsgEntries: maxMsgEntries, Rand: rand.New(rand.NewSource(int64(id)))}
	}
	for _, id := range c.ids {
		c.store[id] = &simStorage{}
		c.restart(id)
	}
	return c
}

func (c *cluster) restart(id uint64) {
	c.nodes[id] = New(c.cfg(id), c.store[id].state())
	c.up[id] = true
}

func (c *cluster) crash(id uint64) { c.up[id] = false }

// flush persists and collects every up node's Ready.
func (c *cluster) flush() {
	for _, id := range c.ids {
		r := c.nodes[id]
		for c.up[id] && r.HasReady() {
			rd := r.Ready()
			c.store[id].save(rd)
			c.queue = append(c.queue, rd.Messages...)
			c.reads[id] = append(c.reads[id], rd.ReadStates...)
			r.Advance(rd)
		}
	}
}

// pump delivers queued messages that allow() accepts (others are dropped)
// until the network is quiet.
func (c *cluster) pump(allow func(m Message) bool) {
	c.pumpEdit(func(m Message) (Message, bool) { return m, allow(m) })
}

// pumpEdit is pump with a hook that may also rewrite a message in flight.
func (c *cluster) pumpEdit(edit func(m Message) (Message, bool)) {
	if !c.pumpRounds(1000, edit) {
		c.t.Fatal("network never went quiet")
	}
}

// pumpRounds delivers for at most n rounds; it reports whether the network
// went quiet.
func (c *cluster) pumpRounds(n int, edit func(m Message) (Message, bool)) bool {
	for range n {
		c.flush()
		if len(c.queue) == 0 {
			return true
		}
		q := c.queue
		c.queue = nil
		for _, m := range q {
			if !c.up[m.From] || !c.up[m.To] {
				continue
			}
			if m, ok := edit(m); ok {
				c.nodes[m.To].Step(m)
			}
		}
	}
	c.queue = nil
	return false
}

func among(ids ...uint64) func(Message) bool {
	set := map[uint64]bool{}
	for _, id := range ids {
		set[id] = true
	}
	return func(m Message) bool { return set[m.From] && set[m.To] }
}

// elect makes id campaign. First, an election timeout passes on every node
// (as it would after the old leader died), so no voter is still in its lease.
func (c *cluster) elect(id uint64, allow func(Message) bool) {
	c.t.Helper()
	// A first try can lose by learning a newer term; real nodes retry after
	// another timeout, so allow a few rounds.
	for range 3 {
		for _, n := range c.nodes {
			n.electionElapsed = n.electionTick
		}
		c.nodes[id].campaign()
		c.pump(allow)
		if c.nodes[id].IsLeader() {
			return
		}
	}
	if !c.nodes[id].IsLeader() {
		c.t.Fatalf("node %d failed to win: %+v", id, c.nodes[id].Status())
	}
}

// TestFigure8 replays Figure 8 of the Raft paper: an entry from an earlier
// term that reaches a majority is NOT yet committed, because a later leader
// can still overwrite it. A leader may only count replicas for an entry of its
// own term. Random simulation rarely produces this history (the new leader's
// no-op usually travels with the old entries), so it is scripted here.
func TestFigure8(t *testing.T) {
	c := newCluster(t, 5, 1) // one entry per MsgApp lets us split replication

	// S1 leads and everyone commits its no-op (index 1).
	c.elect(1, among(1, 2, 3, 4, 5))
	c.pump(among(1, 2, 3, 4, 5))

	// (a) S1 appends index 2 and replicates it to S2 only, then crashes.
	if err := c.nodes[1].Propose([]byte("old")); err != nil {
		t.Fatal(err)
	}
	c.pump(among(1, 2))
	c.crash(1)

	// (b) S5 wins with S3, S4; its no-op lands at index 2 locally only; crash.
	c.elect(5, func(m Message) bool { return among(3, 4, 5)(m) && m.Type != MsgApp })
	c.crash(5)

	// (c) S1 restarts and wins with S2, S3 (its log ends at index 2, older term).
	c.restart(1)
	c.elect(1, func(m Message) bool { return among(1, 2, 3)(m) && m.Type != MsgApp })
	// It replicates index 2 to S3 (S2 already has it and says so): now S1,
	// S2, S3, a majority, hold "old". The no-op of S1's new term (index 3)
	// does not get through.
	for range 5 { // heartbeats drive the retries
		c.nodes[1].Tick()
		// Rounds, not "until quiet": the leader keeps re-offering index 3
		// that this script keeps stripping.
		c.pumpRounds(20, func(m Message) (Message, bool) {
			if !among(1, 2, 3)(m) {
				return m, false
			}
			if m.Type == MsgApp { // index 3 (the new term's no-op) never arrives
				m.Entries = slices.DeleteFunc(slices.Clone(m.Entries), func(e Entry) bool { return e.Index > 2 })
			}
			return m, true
		})
	}
	oldTerm, _ := c.nodes[1].termAt(2)
	if got, _ := c.nodes[3].termAt(2); got != oldTerm || oldTerm >= c.nodes[1].term {
		t.Fatalf("setup: S3 should hold index 2 from older term %d, has term %d (leader term %d)", oldTerm, got, c.nodes[1].term)
	}
	if c.nodes[1].commit >= 2 {
		t.Fatalf("S1 committed index 2 from an earlier term on a bare majority (commit=%d); Figure 8 shows a later leader can still overwrite it", c.nodes[1].commit)
	}

	// (d) S1 crashes; S5 (last term higher) wins with S2, S3, S4 and
	// overwrites index 2. That is legal only because index 2 was never
	// committed, which is exactly what the check above guarantees.
	c.crash(1)
	c.restart(5)
	c.elect(5, among(2, 3, 4, 5))
	c.pump(among(2, 3, 4, 5))
	for _, id := range []uint64{2, 3, 4, 5} {
		if e := c.nodes[id].slice(2, 2)[0]; string(e.Data) == "old" {
			t.Fatalf("S%d still holds the overwritten entry", id)
		}
	}
}

// TestSnapshotKeepsFollowingEntries: a follower that already holds the entry a
// snapshot ends with keeps the entries after it (paper §7). Dropping them
// would forget entries it has already acknowledged to the leader.
func TestSnapshotKeepsFollowingEntries(t *testing.T) {
	c := newCluster(t, 3, 64)
	c.elect(1, among(1, 2, 3))
	c.pump(among(1, 2, 3))
	for range 5 {
		_ = c.nodes[1].Propose([]byte("x"))
	}
	// One round: the follower appends the entries but hasn't yet learned
	// that they committed.
	c.pumpRounds(1, func(m Message) (Message, bool) { return m, among(1, 2)(m) })
	f := c.nodes[2]
	last := f.lastIndex()
	if last-f.commit < 3 {
		t.Fatalf("setup: follower commit %d, last %d", f.commit, last)
	}
	snapAt := f.commit + 2
	term, _ := f.termAt(snapAt)
	f.Step(Message{Type: MsgSnap, From: 1, To: 2, Term: f.term, Snapshot: &Snapshot{Index: snapAt, Term: term, Data: []byte("img")}})
	if f.lastIndex() != last {
		t.Fatalf("follower dropped entries after the snapshot: last %d -> %d", last, f.lastIndex())
	}
	if f.pendingSnap != nil {
		t.Fatal("follower replaced a log it already held with the snapshot")
	}
}

// TestRestartKeepsVote: a node that voted, crashed and restarted must not vote
// for someone else in the same term. Losing the vote on restart elects two
// leaders.
func TestRestartKeepsVote(t *testing.T) {
	c := newCluster(t, 3, 64)
	c.nodes[1].campaign()
	c.nodes[1].becomeCandidate() // skip PreVote: we want a real vote in flight
	c.nodes[1].requestVotes(MsgVote, c.nodes[1].term)
	c.flush()
	for _, m := range c.queue {
		if m.To == 3 {
			c.nodes[3].Step(m)
		}
	}
	c.queue = nil
	c.flush()
	term := c.nodes[3].term
	c.crash(3)
	c.restart(3)
	c.nodes[3].Step(Message{Type: MsgVote, From: 2, To: 3, Term: term, Index: 100, LogTerm: 100})
	for _, m := range c.nodes[3].msgs {
		if m.Type == MsgVoteResp && m.To == 2 && !m.Reject {
			t.Fatal("restarted node voted twice in one term")
		}
	}
}

// TestDeposedLeaderCannotServeReads: a leader cut off from the others still
// believes it leads until CheckQuorum runs. Meanwhile the majority elects a
// new leader and commits a write. A read on the old leader must not be
// answered from its stale state, not even when a late duplicate of an older
// read's heartbeat answer arrives (that answer predates the new read).
func TestDeposedLeaderCannotServeReads(t *testing.T) {
	c := newCluster(t, 3, 64)
	c.elect(1, among(1, 2, 3))
	c.pump(among(1, 2, 3))

	// Read A on S1 is confirmed normally; keep a copy of S2's answer to it.
	var lateAck *Message
	_ = c.nodes[1].ReadIndex([]byte("A"))
	c.pumpEdit(func(m Message) (Message, bool) {
		if m.Type == MsgAppResp && m.From == 2 && string(m.Context) == "A" {
			cp := m
			lateAck = &cp
		}
		return m, among(1, 2, 3)(m)
	})
	if lateAck == nil {
		t.Fatal("setup: no answer to read A")
	}
	if len(c.reads[1]) != 1 {
		t.Fatalf("setup: read A not answered: %+v", c.reads[1])
	}
	c.reads[1] = nil

	// S1 is cut off. S2 and S3 elect S2, which commits a write.
	c.elect(2, among(2, 3))
	_ = c.nodes[2].Propose([]byte("new"))
	c.pump(among(2, 3))
	committed := c.nodes[2].commit
	if !c.nodes[1].IsLeader() {
		t.Fatal("setup: S1 should still believe it leads")
	}

	// Read B on S1, and the late duplicate of S2's answer to read A arrives.
	_ = c.nodes[1].ReadIndex([]byte("B"))
	c.nodes[1].Step(*lateAck)
	c.pump(among(1)) // S1's heartbeats for B reach nobody
	for _, rs := range c.reads[1] {
		t.Fatalf("deposed leader answered read %q with index %d (the new leader had committed %d)", rs.Context, rs.Index, committed)
	}
}

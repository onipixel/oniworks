package raft

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"slices"
	"strconv"
	"testing"
)

// The simulator runs a whole cluster in one goroutine on a simulated network
// and clock. Everything random comes from one seeded source, so a failing
// seed replays exactly: ONIWORKS_RAFT_SEED=<seed> go test -run TestSimulation.
//
// Faults: message drop, duplication, delay and reordering; network
// partitions; crashes at the worst moment (after in-memory changes, before
// they are persisted) and restarts from persisted state; log compaction.
// Safety invariants are checked after every tick; liveness after the faults
// stop.

type simStorage struct {
	hs      HardState
	snap    Snapshot
	entries []Entry
}

func (s *simStorage) save(rd Ready) {
	if rd.HardStateChanged {
		s.hs = rd.HardState
	}
	if rd.Snapshot != nil {
		s.snap, s.entries = *rd.Snapshot, nil
	}
	if len(rd.Entries) > 0 {
		first := rd.Entries[0].Index
		kept := s.entries[:0:0]
		for _, e := range s.entries {
			if e.Index < first {
				kept = append(kept, e)
			}
		}
		s.entries = append(kept, rd.Entries...)
	}
}

func (s *simStorage) state() State {
	return State{HardState: s.hs, Snapshot: s.snap, Entries: slices.Clone(s.entries)}
}

type simNode struct {
	id     uint64
	r      *Raft
	st     simStorage
	wal    *WAL   // non-nil when the simulation runs on disk
	dir    string // its WAL directory
	up     bool
	sm     []Entry // applied entries, in order (the state machine)
	smLast uint64
	leadOf uint64 // term this node was last seen leading (for completeness checks)
	seen   uint64 // committed entries up to here were already checked
}

type inflight struct {
	m  Message
	at int
}

type sim struct {
	t     *testing.T
	seed  int64
	rng   *rand.Rand
	ids   []uint64
	nodes map[uint64]*simNode
	net   []inflight
	now   int
	group map[uint64]int
	drop  float64
	dup   float64
	churn float64 // per-tick chance of crashing / isolating the leader
	// doomed: tick -> node to crash then. Set right after a proposal so the
	// leader dies with an entry persisted but only partly replicated.
	doomed  map[int]uint64
	maxLag  int
	leaders map[uint64]uint64 // term -> leader
	// committed holds every entry any node has applied: applied implies
	// committed, and committed entries must be identical everywhere.
	committed map[uint64]Entry
	proposals int
	disk      bool // persist through the real WAL instead of simStorage
	// Reads: each request records the highest commit index anywhere at the
	// moment it was made; its answer must not be lower (or the read could
	// miss a write that had already committed).
	reads     map[string]uint64
	readsDone int
}

func newSim(t *testing.T, seed int64, size int) *sim {
	s := &sim{
		t: t, seed: seed, rng: rand.New(rand.NewSource(seed)),
		nodes: map[uint64]*simNode{}, group: map[uint64]int{},
		leaders: map[uint64]uint64{}, committed: map[uint64]Entry{}, doomed: map[int]uint64{},
		reads: map[string]uint64{},
	}
	for i := 1; i <= size; i++ {
		s.ids = append(s.ids, uint64(i))
	}
	for _, id := range s.ids {
		n := &simNode{id: id}
		s.nodes[id] = n
		s.start(n)
	}
	return s
}

func (s *sim) cfg(id uint64) Config {
	// A tiny byte budget (some seeds) exercises size-trimmed batches.
	maxBytes := 0
	if s.seed%3 == 0 {
		maxBytes = 24
	}
	return Config{ID: id, Peers: s.ids, ElectionTick: 10, HeartbeatTick: 1, MaxMsgEntries: 8, MaxMsgBytes: maxBytes,
		Rand: rand.New(rand.NewSource(s.rng.Int63()))}
}

// start boots (or reboots) a node from its persisted state; the state machine
// restarts from the snapshot, as a real one would.
func (s *sim) start(n *simNode) {
	if s.disk {
		if n.wal != nil {
			_ = n.wal.Close()
		}
		w, st, err := OpenWAL(n.dir)
		if err != nil {
			s.fail("node %d: reopen WAL: %v", n.id, err)
		}
		n.wal, n.st = w, simStorage{hs: st.HardState, snap: st.Snapshot, entries: st.Entries}
	}
	n.r = New(s.cfg(n.id), n.st.state())
	n.up = true
	n.seen = n.r.snap.Index
	n.sm, n.smLast = s.restore(n.st.snap)
}

func (s *sim) restore(snap Snapshot) ([]Entry, uint64) {
	var sm []Entry
	if len(snap.Data) > 0 {
		if err := json.Unmarshal(snap.Data, &sm); err != nil {
			s.fail("bad snapshot data: %v", err)
		}
	}
	return sm, snap.Index
}

// simFailure is raised by fail and recovered by runSeed, so a run of many
// seeds can count failures instead of stopping at the first.
type simFailure struct{ msg string }

func (s *sim) fail(format string, args ...any) {
	panic(simFailure{fmt.Sprintf("seed %d, tick %d: %s\n  replay: ONIWORKS_RAFT_SEED=%d go test ./framework/memory/internal/raft -run TestSimulation -v",
		s.seed, s.now, fmt.Sprintf(format, args...), s.seed)})
}

func (s *sim) chance(p float64) bool { return s.rng.Float64() < p }

func (s *sim) pick() *simNode { return s.nodes[s.ids[s.rng.Intn(len(s.ids))]] }

// step runs one tick. chaos enables faults.
func (s *sim) step(chaos bool) {
	s.now++
	for _, id := range s.ids {
		if n := s.nodes[id]; n.up {
			n.r.Tick()
		}
	}
	s.deliver()

	if s.chance(0.3) {
		if n := s.pick(); n.up && n.r.Propose([]byte(fmt.Sprintf("s%d-p%d", s.seed, s.proposals))) == nil {
			s.proposals++
			if chaos && s.chance(s.churn*4) {
				s.doomed[s.now+1+s.rng.Intn(3)] = n.id
			}
		}
	}

	if id, ok := s.doomed[s.now]; ok && chaos {
		s.crash(s.nodes[id])
		delete(s.doomed, s.now)
	}
	if s.chance(0.15) {
		if n := s.pick(); n.up {
			ctx := fmt.Sprintf("read-%d-%d", s.now, n.id)
			var want uint64
			for _, id := range s.ids {
				want = max(want, s.nodes[id].r.commit) // down nodes' commits count: committed is forever
			}
			if n.r.ReadIndex([]byte(ctx)) == nil {
				s.reads[ctx] = want
			}
		}
	}
	if chaos {
		// Crash before Ready: whatever the node changed in memory this tick
		// (votes, appended entries) is lost, the case persistence must cover.
		if n := s.pick(); n.up && s.chance(0.004) {
			s.crash(n)
		}
		if n := s.pick(); !n.up && s.chance(0.02) {
			s.start(n)
		}
		if s.chance(0.01) {
			k := 2 + s.rng.Intn(2) // two- or three-way split
			for _, id := range s.ids {
				s.group[id] = s.rng.Intn(k)
			}
		}
		if s.chance(0.008) {
			clear(s.group)
		}
		// Targeted leader churn: most dangerous histories (e.g. the paper's
		// Figure 8) need a leader to lose its role mid-replication.
		if l := s.leader(); l != nil {
			switch {
			case s.chance(s.churn):
				s.crash(l)
			case s.chance(s.churn):
				clear(s.group)
				s.group[l.id] = 1 // isolate it
			}
		}
	}

	for _, id := range s.ids {
		if n := s.nodes[id]; n.up {
			s.ready(n)
		}
	}
	if chaos {
		for _, id := range s.ids {
			if n := s.nodes[id]; n.up && s.chance(0.01) {
				s.compact(n)
			}
		}
	}
	s.checkSafety()
}

// crash stops a node. On disk, it sometimes leaves a torn write behind: the
// start of a batch that was being written when the process died.
func (s *sim) crash(n *simNode) {
	if !n.up {
		return // already dead: a dead process writes nothing more
	}
	n.up = false
	if n.wal == nil || !s.chance(0.5) {
		return
	}
	junk := appendRecord(nil, appendEntryRecord(nil, Entry{Term: 99, Index: 1 << 40, Data: []byte("torn")}))
	_, _ = n.wal.f.Write(junk[:1+s.rng.Intn(len(junk)-1)])
}

// leader returns an up node that believes it leads (the highest term wins).
func (s *sim) leader() *simNode {
	var best *simNode
	for _, id := range s.ids {
		if n := s.nodes[id]; n.up && n.r.IsLeader() && (best == nil || n.r.term > best.r.term) {
			best = n
		}
	}
	return best
}

func (s *sim) deliver() {
	var due []Message
	rest := s.net[:0]
	for _, f := range s.net {
		if f.at <= s.now {
			due = append(due, f.m)
		} else {
			rest = append(rest, f)
		}
	}
	s.net = rest
	s.rng.Shuffle(len(due), func(i, j int) { due[i], due[j] = due[j], due[i] })
	for _, m := range due {
		to := s.nodes[m.To]
		if !to.up || !s.nodes[m.From].up || s.group[m.From] != s.group[m.To] || s.chance(s.drop) {
			continue
		}
		to.r.Step(m)
		if s.chance(s.dup) {
			s.net = append(s.net, inflight{m: m, at: s.now + 1 + s.rng.Intn(s.maxLag+1)})
		}
	}
}

func (s *sim) ready(n *simNode) {
	for n.r.HasReady() {
		rd := n.r.Ready()
		n.st.save(rd) // 1. persist
		if n.wal != nil {
			if err := n.wal.Save(rd); err != nil {
				s.fail("node %d: WAL save: %v", n.id, err)
			}
		}
		for _, m := range rd.Messages { // 2. send
			s.net = append(s.net, inflight{m: m, at: s.now + 1 + s.rng.Intn(s.maxLag+1)})
		}
		if rd.Snapshot != nil { // 3. apply
			n.sm, n.smLast = s.restore(*rd.Snapshot)
			for _, e := range n.sm {
				s.checkCommitted(n, e)
			}
		}
		for _, rs := range rd.ReadStates {
			want, ok := s.reads[string(rs.Context)]
			if !ok {
				s.fail("node %d got an answer to unknown read %q", n.id, rs.Context)
			}
			if rs.Index < want {
				s.fail("linearizable read: %q answered with index %d, but %d was committed before it was asked", rs.Context, rs.Index, want)
			}
			s.readsDone++
		}
		for _, e := range rd.CommittedEntries {
			if e.Index != n.smLast+1 {
				s.fail("node %d applied index %d after %d (gap or repeat)", n.id, e.Index, n.smLast)
			}
			s.checkCommitted(n, e)
			n.smLast = e.Index
			if len(e.Data) > 0 {
				n.sm = append(n.sm, e)
			}
		}
		n.r.Advance(rd) // 4.
	}
}

// compact snapshots the state machine at the applied index, like an app would.
func (s *sim) compact(n *simNode) {
	idx := min(n.smLast, n.r.stable)
	if idx <= n.r.snap.Index || s.rng.Intn(2) == 0 {
		return
	}
	var upto []Entry
	for _, e := range n.sm {
		if e.Index <= idx {
			upto = append(upto, e)
		}
	}
	data, _ := json.Marshal(upto)
	if err := n.r.Compact(idx, data); err != nil {
		s.fail("node %d compact: %v", n.id, err)
	}
	n.st.snap = n.r.snap
	kept := n.st.entries[:0:0]
	for _, e := range n.st.entries {
		if e.Index > idx {
			kept = append(kept, e)
		}
	}
	n.st.entries = kept
	if n.wal != nil {
		if err := n.wal.Compact(n.r.snap); err != nil {
			s.fail("node %d: WAL compact: %v", n.id, err)
		}
	}
}

// ─────────────────────────── invariants ────────────────────────────

func (s *sim) checkCommitted(n *simNode, e Entry) {
	if prev, ok := s.committed[e.Index]; ok {
		if prev.Term != e.Term || string(prev.Data) != string(e.Data) {
			s.fail("state machine safety: node %d committed %d as (t%d %q), another node committed (t%d %q)",
				n.id, e.Index, e.Term, e.Data, prev.Term, prev.Data)
		}
		return
	}
	s.committed[e.Index] = e
}

func (s *sim) checkSafety() {
	// Every entry at or below a node's commit index is committed, whether or
	// not it was applied yet: it must match what every other node committed.
	for _, id := range s.ids {
		n := s.nodes[id]
		if !n.up {
			continue
		}
		for idx := max(n.seen, n.r.snap.Index) + 1; idx <= min(n.r.commit, n.r.lastIndex()); idx++ {
			s.checkCommitted(n, n.r.slice(idx, idx)[0])
		}
		n.seen = max(n.seen, n.r.commit)
	}
	for _, id := range s.ids {
		n := s.nodes[id]
		if !n.up || !n.r.IsLeader() {
			continue
		}
		// Election safety: at most one leader per term.
		if other, ok := s.leaders[n.r.term]; ok && other != id {
			s.fail("election safety: nodes %d and %d both lead term %d", other, id, n.r.term)
		}
		s.leaders[n.r.term] = id
		// Leader completeness: a new leader holds every committed entry.
		if n.leadOf != n.r.term {
			n.leadOf = n.r.term
			for idx, e := range s.committed {
				if idx <= n.r.snap.Index {
					continue // inside its snapshot
				}
				if t, ok := n.r.termAt(idx); !ok || t != e.Term {
					s.fail("leader completeness: leader %d of term %d lacks committed entry %d (t%d)", id, n.r.term, idx, e.Term)
				}
			}
		}
	}
	if s.now%25 == 0 {
		s.checkLogMatching()
	}
}

// checkLogMatching: if two logs hold an entry with the same index and term,
// they are identical up to that index.
func (s *sim) checkLogMatching() {
	for i, a := range s.ids {
		for _, b := range s.ids[i+1:] {
			ra, rb := s.nodes[a].r, s.nodes[b].r
			lo := max(ra.snap.Index, rb.snap.Index) + 1
			hi := min(ra.lastIndex(), rb.lastIndex())
			var match uint64
			for idx := hi; idx >= lo && idx > 0; idx-- {
				ta, _ := ra.termAt(idx)
				tb, _ := rb.termAt(idx)
				if ta == tb {
					match = idx
					break
				}
			}
			for idx := lo; idx <= match; idx++ {
				ea, eb := ra.slice(idx, idx)[0], rb.slice(idx, idx)[0]
				if ea.Term != eb.Term || string(ea.Data) != string(eb.Data) {
					s.fail("log matching: nodes %d and %d agree at %d but differ at %d", a, b, match, idx)
				}
			}
		}
	}
}

// heal stops all faults and checks liveness: a leader emerges and a fresh
// proposal is applied on every node within a bound.
func (s *sim) heal() {
	s.drop, s.dup = 0, 0
	clear(s.group)
	for _, id := range s.ids {
		if n := s.nodes[id]; !n.up {
			s.start(n)
		}
	}
	marker := []byte(fmt.Sprintf("marker-%d", s.seed))
	proposed := false
	// Like a real client, re-propose until it commits: a proposal accepted by
	// a leader that is then deposed is legitimately lost.
	for deadline, retry := s.now+400, 0; s.now < deadline; retry++ {
		s.step(false)
		if retry%40 == 0 {
			for _, id := range s.ids {
				if n := s.nodes[id]; n.r.IsLeader() && n.r.Propose(marker) == nil {
					proposed = true
					break
				}
			}
		}
		done := true
		for _, id := range s.ids {
			n := s.nodes[id]
			if !slices.ContainsFunc(n.sm, func(e Entry) bool { return string(e.Data) == string(marker) }) {
				done = false
			}
		}
		if done {
			s.healedRead()
			return
		}
	}
	var st []string
	for _, id := range s.ids {
		st = append(st, fmt.Sprintf("%+v", s.nodes[id].r.Status()))
	}
	s.fail("liveness: no progress within 400 healed ticks (proposed=%v)\n  %v", proposed, st)
}

// runSeed runs one seeded simulation and returns its failure, if any.
// healedRead: with the network healthy, a read from a follower is answered.
func (s *sim) healedRead() {
	before := s.readsDone
	for deadline := s.now + 200; s.now < deadline; {
		if s.now%20 == 0 {
			n := s.pick()
			ctx := fmt.Sprintf("healed-%d", s.now)
			var want uint64
			for _, id := range s.ids {
				want = max(want, s.nodes[id].r.commit)
			}
			if n.r.ReadIndex([]byte(ctx)) == nil {
				s.reads[ctx] = want
			}
		}
		s.step(false)
		if s.readsDone > before {
			return
		}
	}
	s.fail("liveness: no read answered within 200 healed ticks")
}

func runSeed(t *testing.T, seed int64) error { return runSeedOn(t, seed, false, 1500) }

func runSeedOn(t *testing.T, seed int64, disk bool, ticks int) (err error) {
	defer func() {
		if r := recover(); r != nil {
			f, ok := r.(simFailure)
			if !ok {
				panic(r)
			}
			err = fmt.Errorf("%s", f.msg)
		}
	}()
	size := 3
	if seed%2 == 0 {
		size = 5
	}
	s := newSim(t, seed, size)
	if disk {
		s.disk = true
		for _, id := range s.ids {
			n := s.nodes[id]
			n.dir = t.TempDir()
			s.start(n) // reboot onto an empty WAL
		}
		defer func() {
			for _, id := range s.ids {
				if w := s.nodes[id].wal; w != nil {
					_ = w.Close()
				}
			}
		}()
	}
	s.drop = s.rng.Float64() * 0.2
	s.dup = s.rng.Float64() * 0.1
	s.maxLag = s.rng.Intn(7)
	s.churn = s.rng.Float64() * 0.05
	for range ticks {
		s.step(true)
	}
	s.heal()
	if len(s.committed) == 0 {
		s.fail("nothing was ever committed")
	}

	return nil
}

func TestSimulation(t *testing.T) {
	if v := os.Getenv("ONIWORKS_RAFT_SEED"); v != "" {
		seed, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if err := runSeed(t, seed); err != nil {
			t.Fatal(err)
		}
		return
	}
	seeds := 2000
	if testing.Short() {
		seeds = 200
	}
	if v := os.Getenv("ONIWORKS_RAFT_SEEDS"); v != "" {
		seeds, _ = strconv.Atoi(v)
	}
	failed := 0
	for seed := int64(1); seed <= int64(seeds); seed++ {
		if err := runSeed(t, seed); err != nil {
			if failed++; failed <= 3 {
				t.Error(err)
			}
		}
	}
	if failed > 0 {
		t.Fatalf("%d of %d seeds failed", failed, seeds)
	}
}

// TestSimulationOnDisk runs the simulator with every node persisting through
// the real WAL: crashes close the files (sometimes mid-write), and restarts
// recover from them. Safety and liveness must hold exactly as in memory.
func TestSimulationOnDisk(t *testing.T) {
	fsyncOff = true
	defer func() { fsyncOff = false }()
	seeds := 60
	if testing.Short() {
		seeds = 10
	}
	if v := os.Getenv("ONIWORKS_RAFT_DISK_SEEDS"); v != "" {
		seeds, _ = strconv.Atoi(v)
	}
	failed := 0
	for seed := int64(1); seed <= int64(seeds); seed++ {
		if err := runSeedOn(t, seed, true, 800); err != nil {
			if failed++; failed <= 3 {
				t.Error(err)
			}
		}
	}
	if failed > 0 {
		t.Fatalf("%d of %d disk seeds failed", failed, seeds)
	}
}

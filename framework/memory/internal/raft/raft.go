package raft

import (
	"fmt"
	"slices"
)

type role uint8

const (
	follower role = iota
	preCandidate
	candidate
	leader
)

func (r role) String() string {
	return [...]string{"follower", "pre-candidate", "candidate", "leader"}[r]
}

// progress is the leader's view of one follower.
type progress struct {
	match, next  uint64
	recentActive bool // heard from it since the last CheckQuorum
	snapPending  bool // a snapshot is in flight; don't resend until it answers
}

// Raft is one node's consensus state. Not safe for concurrent use.
type Raft struct {
	id    uint64
	peers []uint64 // sorted, includes id

	term, vote, commit uint64
	applied            uint64 // highest index handed out for applying
	role               role
	lead               uint64

	// The log: snap covers everything up to snap.Index; entries follow it.
	snap    Snapshot
	entries []Entry
	stable  uint64 // last index known persisted

	prevHS      HardState
	msgs        []Message
	pendingSnap *Snapshot // received, not yet handed out in a Ready

	electionElapsed  int
	heartbeatElapsed int
	electionTimeout  int // randomized
	electionTick     int
	heartbeatTick    int
	maxMsgEntries    int
	maxMsgBytes      int
	cfg              Config

	votes map[uint64]bool
	prs   map[uint64]*progress

	// Linearizable reads (leader side): requests waiting for a majority to
	// confirm leadership, in arrival order, and requests that arrived before
	// this leader committed an entry of its own term.
	reads      []readReq
	readsQueue []readReq
	readStates []ReadState // answered, for the next Ready
}

type readReq struct {
	ctx   []byte
	index uint64
	from  uint64 // 0 = this node
	acks  map[uint64]bool
}

// New creates a node from its persisted state (zero State for a fresh node).
func New(cfg Config, st State) *Raft {
	if cfg.ElectionTick <= 0 || cfg.HeartbeatTick <= 0 || cfg.HeartbeatTick >= cfg.ElectionTick {
		panic("raft: need 0 < HeartbeatTick < ElectionTick")
	}
	if cfg.Rand == nil {
		panic("raft: Config.Rand is required")
	}
	peers := slices.Sorted(slices.Values(cfg.Peers))
	if !slices.Contains(peers, cfg.ID) {
		panic("raft: Peers must include ID")
	}
	r := &Raft{
		id:            cfg.ID,
		peers:         peers,
		term:          st.HardState.Term,
		vote:          st.HardState.Vote,
		commit:        st.HardState.Commit,
		snap:          st.Snapshot,
		entries:       slices.Clone(st.Entries),
		prevHS:        st.HardState,
		electionTick:  cfg.ElectionTick,
		heartbeatTick: cfg.HeartbeatTick,
		maxMsgEntries: cfg.MaxMsgEntries,
		maxMsgBytes:   cfg.MaxMsgBytes,
		cfg:           cfg,
	}
	if r.maxMsgEntries <= 0 {
		r.maxMsgEntries = 64
	}
	if r.maxMsgBytes <= 0 {
		r.maxMsgBytes = 1 << 20
	}
	r.stable = r.lastIndex()
	// The state machine restarts from the snapshot; committed entries after it
	// are handed out again through CommittedEntries.
	r.applied = r.snap.Index
	if r.commit < r.snap.Index {
		r.commit = r.snap.Index
	}
	r.becomeFollower(r.term, 0)
	return r
}

// ─────────────────────────── log helpers ───────────────────────────

func (r *Raft) lastIndex() uint64 {
	if n := len(r.entries); n > 0 {
		return r.entries[n-1].Index
	}
	return r.snap.Index
}

func (r *Raft) lastTerm() uint64 {
	t, _ := r.termAt(r.lastIndex())
	return t
}

// termAt returns the term of the entry at i; ok is false if i is compacted
// away (below the snapshot) or beyond the log.
func (r *Raft) termAt(i uint64) (uint64, bool) {
	switch {
	case i == r.snap.Index:
		return r.snap.Term, true
	case i < r.snap.Index || i > r.lastIndex():
		return 0, false
	}
	return r.entries[i-r.snap.Index-1].Term, true
}

// slice returns entries [lo, hi] (inclusive), lo > snap.Index.
func (r *Raft) slice(lo, hi uint64) []Entry {
	if lo > hi {
		return nil
	}
	off := r.snap.Index + 1
	return r.entries[lo-off : hi-off+1]
}

func (r *Raft) quorum() int { return len(r.peers)/2 + 1 }

// ─────────────────────────── role changes ──────────────────────────

func (r *Raft) resetTimers() {
	r.electionElapsed = 0
	r.heartbeatElapsed = 0
	r.electionTimeout = r.electionTick + r.cfg.Rand.Intn(r.electionTick)
}

func (r *Raft) becomeFollower(term, lead uint64) {
	if term > r.term {
		r.term, r.vote = term, 0
	}
	r.role, r.lead = follower, lead
	r.prs = nil
	r.reads, r.readsQueue = nil, nil // unanswered reads time out at the caller
	r.resetTimers()
}

func (r *Raft) becomePreCandidate() {
	// PreVote: ask first without touching term or vote, so a node that was
	// cut off can't bump the cluster's term and depose a healthy leader.
	r.role, r.lead = preCandidate, 0
	r.votes = map[uint64]bool{r.id: true}
	r.resetTimers()
}

func (r *Raft) becomeCandidate() {
	r.term++
	r.vote = r.id
	r.role, r.lead = candidate, 0
	r.votes = map[uint64]bool{r.id: true}
	r.resetTimers()
}

func (r *Raft) becomeLeader() {
	r.role, r.lead = leader, r.id
	r.resetTimers()
	r.prs = make(map[uint64]*progress, len(r.peers))
	for _, p := range r.peers {
		r.prs[p] = &progress{next: r.lastIndex() + 1}
	}
	r.prs[r.id].match = r.stable
	// A no-op in the new term: entries from earlier terms only commit through
	// an entry of the leader's own term (Figure 2's commit rule).
	r.appendEntry(nil)
	r.broadcastAppend()
}

// ─────────────────────────── ticks ──────────────────────────────────

// Tick advances the logical clock by one tick.
func (r *Raft) Tick() {
	r.electionElapsed++
	if r.role != leader {
		if r.electionElapsed >= r.electionTimeout {
			r.campaign()
		}
		return
	}
	r.heartbeatElapsed++
	if r.electionElapsed >= r.electionTick {
		r.electionElapsed = 0
		// CheckQuorum: a leader that hasn't heard from a majority within an
		// election timeout steps down, so a partitioned leader stops acting.
		active := 0
		for _, p := range r.peers {
			pr := r.prs[p]
			if p == r.id || pr.recentActive {
				active++
			}
			pr.recentActive = false
			pr.snapPending = false // retry snapshots lost in flight
		}
		if active < r.quorum() {
			r.becomeFollower(r.term, 0)
			return
		}
	}
	if r.heartbeatElapsed >= r.heartbeatTick {
		r.heartbeatElapsed = 0
		r.broadcastAppend()
	}
}

func (r *Raft) campaign() {
	if len(r.peers) == 1 {
		r.becomeCandidate()
		r.becomeLeader()
		return
	}
	r.becomePreCandidate()
	r.requestVotes(MsgPreVote, r.term+1)
}

func (r *Raft) requestVotes(t MsgType, term uint64) {
	for _, p := range r.peers {
		if p != r.id {
			r.send(Message{Type: t, To: p, Term: term, Index: r.lastIndex(), LogTerm: r.lastTerm()})
		}
	}
}

// ─────────────────────────── Step ───────────────────────────────────

// Step feeds a received message into the node.
func (r *Raft) Step(m Message) {
	if m.To != r.id || m.From == r.id || !slices.Contains(r.peers, m.From) {
		return // not for us, or from a stranger
	}
	switch {
	case m.Term > r.term:
		// In lease: we heard from a live leader within the election timeout.
		// Vote requests are then disruptive (the sender was likely cut off),
		// so ignore them instead of stepping down.
		inLease := r.lead != 0 && r.electionElapsed < r.electionTick
		switch m.Type {
		case MsgPreVote:
			if inLease {
				return
			}
			// Answer without adopting the term: a pre-vote changes nothing.
		case MsgVote:
			if inLease {
				return
			}
			r.becomeFollower(m.Term, 0)
		case MsgPreVoteResp:
			if !m.Reject {
				break // a grant echoes the term we asked for; don't adopt it
			}
			r.becomeFollower(m.Term, 0)
		case MsgApp, MsgSnap:
			r.becomeFollower(m.Term, m.From)
		default:
			r.becomeFollower(m.Term, 0)
		}
	case m.Term < r.term:
		switch m.Type {
		case MsgApp, MsgSnap:
			// A stale leader: tell it our term so it steps down.
			r.send(Message{Type: MsgAppResp, To: m.From, Term: r.term, Reject: true})
		case MsgPreVote:
			r.send(Message{Type: MsgPreVoteResp, To: m.From, Term: r.term, Reject: true})
		}
		return
	}

	switch m.Type {
	case MsgPreVote, MsgVote:
		r.handleVoteRequest(m)
	case MsgPreVoteResp:
		if r.role == preCandidate {
			r.countVote(m, func() {
				r.becomeCandidate()
				r.requestVotes(MsgVote, r.term)
			})
		}
	case MsgVoteResp:
		if r.role == candidate {
			r.countVote(m, r.becomeLeader)
		}
	case MsgApp:
		if r.role != follower {
			r.becomeFollower(m.Term, m.From)
		}
		r.electionElapsed, r.lead = 0, m.From
		r.handleAppend(m)
	case MsgSnap:
		if r.role != follower {
			r.becomeFollower(m.Term, m.From)
		}
		r.electionElapsed, r.lead = 0, m.From
		r.handleSnapshot(m)
	case MsgAppResp:
		if r.role == leader {
			r.handleAppendResp(m)
		}
	case MsgReadIndex:
		if r.role == leader {
			r.handleReadIndex(m.From, m.Context)
		}
	case MsgReadIndexResp:
		r.readStates = append(r.readStates, ReadState{Index: m.Index, Context: m.Context})
	}
}

// ─────────────────────────── linearizable reads ────────────────────

// ReadIndex asks for a read index identified by ctx (unique per request).
// The answer arrives as a ReadState in a later Ready; once the node has
// applied ReadState.Index, its state machine reflects every write committed
// before the request, so serving the read from it is linearizable. Requests
// can be lost (leader change, dropped message): callers time out and retry.
func (r *Raft) ReadIndex(ctx []byte) error {
	switch {
	case r.role == leader:
		r.handleReadIndex(0, ctx)
	case r.lead != 0:
		r.send(Message{Type: MsgReadIndex, To: r.lead, Term: r.term, Context: ctx})
	default:
		return ErrNotLeader
	}
	return nil
}

func (r *Raft) handleReadIndex(from uint64, ctx []byte) {
	req := readReq{ctx: ctx, from: from, acks: map[uint64]bool{r.id: true}}
	if t, _ := r.termAt(r.commit); t != r.term {
		// A new leader's commit index can lag entries committed under the
		// old leader until its own no-op commits; answer after that.
		r.readsQueue = append(r.readsQueue, req)
		return
	}
	r.startRead(req)
}

func (r *Raft) startRead(req readReq) {
	req.index = r.commit
	r.reads = append(r.reads, req)
	if len(r.peers) == 1 {
		r.answerReads()
		return
	}
	// Confirm we are still the leader: a heartbeat round tagged with ctx.
	for _, p := range r.peers {
		if p != r.id {
			r.sendAppend(p, req.ctx)
		}
	}
}

// ackRead records that from answered the heartbeat for ctx in this term.
// That confirms leadership for this request and every earlier one.
func (r *Raft) ackRead(from uint64, ctx []byte) {
	// Only requests registered before that heartbeat was sent count: an
	// answer for an older, already-answered ctx proves nothing about newer ones.
	i := slices.IndexFunc(r.reads, func(q readReq) bool { return string(q.ctx) == string(ctx) })
	if i < 0 {
		return
	}
	for j := 0; j <= i; j++ {
		r.reads[j].acks[from] = true
	}
	r.answerReads()
}

func (r *Raft) answerReads() {
	n := 0
	for n < len(r.reads) && len(r.reads[n].acks) >= r.quorum() {
		req := r.reads[n]
		if req.from == 0 {
			r.readStates = append(r.readStates, ReadState{Index: req.index, Context: req.ctx})
		} else {
			r.send(Message{Type: MsgReadIndexResp, To: req.from, Term: r.term, Index: req.index, Context: req.ctx})
		}
		n++
	}
	r.reads = r.reads[n:]
}

func (r *Raft) handleVoteRequest(m Message) {
	resp := MsgVoteResp
	if m.Type == MsgPreVote {
		resp = MsgPreVoteResp
	}
	// For a real vote m.Term == r.term here; for a pre-vote m.Term may be
	// r.term+1 and we only check that we could vote for it then.
	free := r.vote == 0 || r.vote == m.From || (m.Type == MsgPreVote && m.Term > r.term)
	upToDate := m.LogTerm > r.lastTerm() || (m.LogTerm == r.lastTerm() && m.Index >= r.lastIndex())
	if free && upToDate && (m.Type == MsgPreVote || r.lead == 0) {
		if m.Type == MsgVote {
			r.vote = m.From
			r.electionElapsed = 0
		}
		r.send(Message{Type: resp, To: m.From, Term: m.Term})
		return
	}
	r.send(Message{Type: resp, To: m.From, Term: r.term, Reject: true})
}

func (r *Raft) countVote(m Message, won func()) {
	r.votes[m.From] = !m.Reject
	granted, rejected := 0, 0
	for _, ok := range r.votes {
		if ok {
			granted++
		} else {
			rejected++
		}
	}
	switch {
	case granted >= r.quorum():
		won()
	case rejected >= r.quorum():
		r.becomeFollower(r.term, 0)
	}
}

// ─────────────────────────── replication ───────────────────────────

func (r *Raft) appendEntry(data []byte) {
	r.entries = append(r.entries, Entry{Term: r.term, Index: r.lastIndex() + 1, Data: data})
}

// Propose appends a command to the log. Only the leader accepts proposals;
// the entry is committed once a majority has persisted it.
func (r *Raft) Propose(data []byte) error {
	if r.role != leader {
		return ErrNotLeader
	}
	r.appendEntry(data)
	r.broadcastAppend()
	return nil
}

func (r *Raft) broadcastAppend() {
	for _, p := range r.peers {
		if p != r.id {
			r.sendAppend(p, nil)
		}
	}
}

// sendAppend sends to its next entries (or a heartbeat); readCtx tags it as
// the leadership check for that read request.
func (r *Raft) sendAppend(to uint64, readCtx []byte) {
	pr := r.prs[to]
	prev := pr.next - 1
	prevTerm, ok := r.termAt(prev)
	if !ok {
		// The entries it needs are compacted: send the snapshot instead.
		if !pr.snapPending {
			pr.snapPending = true
			s := r.snap
			r.send(Message{Type: MsgSnap, To: to, Term: r.term, Snapshot: &s})
		}
		return
	}
	hi := min(r.lastIndex(), prev+uint64(r.maxMsgEntries))
	// Trim to the byte budget, keeping at least one entry.
	size := 0
	for i := prev + 1; i <= hi; i++ {
		size += len(r.slice(i, i)[0].Data)
		if size > r.maxMsgBytes && i > prev+1 {
			hi = i - 1
			break
		}
	}
	r.send(Message{
		Type: MsgApp, To: to, Term: r.term,
		Index: prev, LogTerm: prevTerm,
		Entries: slices.Clone(r.slice(prev+1, hi)),
		Commit:  r.commit,
		Context: readCtx,
	})
}

func (r *Raft) handleAppend(m Message) {
	defer r.echoContext(m)
	if m.Index < r.commit {
		// Everything up to commit already matches the leader (committed
		// entries are on every future leader); report that.
		r.send(Message{Type: MsgAppResp, To: m.From, Term: r.term, Index: r.commit})
		return
	}
	if t, ok := r.termAt(m.Index); !ok || t != m.LogTerm {
		r.send(Message{Type: MsgAppResp, To: m.From, Term: r.term, Reject: true, Index: min(m.Index-1, r.lastIndex())})
		return
	}
	for i, e := range m.Entries {
		if e.Index <= r.lastIndex() {
			if t, _ := r.termAt(e.Index); t == e.Term {
				continue // already have it
			}
			if e.Index <= r.commit {
				panic(fmt.Sprintf("raft: node %d: leader %d conflicts with committed entry %d", r.id, m.From, e.Index))
			}
			r.entries = r.entries[:e.Index-r.snap.Index-1] // drop the conflicting suffix
			r.stable = min(r.stable, e.Index-1)
		}
		r.entries = append(r.entries, m.Entries[i:]...)
		break
	}
	lastNew := m.Index + uint64(len(m.Entries))
	if c := min(m.Commit, lastNew); c > r.commit {
		r.commit = c
	}
	r.send(Message{Type: MsgAppResp, To: m.From, Term: r.term, Index: lastNew})
}

func (r *Raft) handleSnapshot(m Message) {
	s := *m.Snapshot
	if s.Index <= r.commit {
		r.send(Message{Type: MsgAppResp, To: m.From, Term: r.term, Index: r.commit})
		return
	}
	if t, ok := r.termAt(s.Index); ok && t == s.Term {
		// We already hold the entry the snapshot ends with: keep our log and
		// just learn the commit point (paper §7: retain following entries).
		r.commit = s.Index
		r.send(Message{Type: MsgAppResp, To: m.From, Term: r.term, Index: s.Index})
		return
	}
	r.snap = s
	r.entries = nil
	r.commit = s.Index
	r.stable = s.Index
	r.pendingSnap = &s
	r.send(Message{Type: MsgAppResp, To: m.From, Term: r.term, Index: s.Index})
}

func (r *Raft) handleAppendResp(m Message) {
	pr := r.prs[m.From]
	pr.recentActive = true
	pr.snapPending = false
	if len(m.Context) > 0 {
		r.ackRead(m.From, m.Context) // any answer in our term confirms leadership
	}
	if m.Reject {
		// Back off; the follower's hint skips straight past what it lacks.
		pr.next = max(pr.match+1, min(m.Index+1, pr.next-1))
		r.sendAppend(m.From, nil)
		return
	}
	if m.Index > pr.match {
		pr.match = m.Index
	}
	if m.Index+1 > pr.next {
		pr.next = m.Index + 1
	}
	if r.maybeCommit() {
		r.broadcastAppend() // let followers learn the new commit index
	} else if pr.next <= r.lastIndex() {
		r.sendAppend(m.From, nil)
	}
}

// maybeCommit advances commit to the highest index a majority has persisted,
// but only if that entry is from the current term (Figure 2): an old-term
// entry on a majority can still be overwritten by a later leader.
func (r *Raft) maybeCommit() bool {
	matches := make([]uint64, 0, len(r.peers))
	for _, p := range r.peers {
		matches = append(matches, r.prs[p].match)
	}
	slices.Sort(matches)
	n := matches[len(matches)-r.quorum()]
	if n <= r.commit {
		return false
	}
	if t, _ := r.termAt(n); t != r.term {
		return false
	}
	r.commit = n
	// The first commit of our own term: queued reads can be answered now.
	queued := r.readsQueue
	r.readsQueue = nil
	for _, req := range queued {
		r.startRead(req)
	}
	return true
}

// echoContext puts the read context of an append on the response handleAppend
// just queued, so the leader can count it toward that read.
func (r *Raft) echoContext(m Message) {
	if len(m.Context) == 0 || len(r.msgs) == 0 {
		return
	}
	if last := &r.msgs[len(r.msgs)-1]; last.Type == MsgAppResp && last.To == m.From {
		last.Context = m.Context
	}
}

func (r *Raft) send(m Message) {
	m.From = r.id
	r.msgs = append(r.msgs, m)
}

// ─────────────────────────── Ready / Advance ───────────────────────

func (r *Raft) hardState() HardState { return HardState{Term: r.term, Vote: r.vote, Commit: r.commit} }

// HasReady reports whether Ready would return any work.
func (r *Raft) HasReady() bool {
	return r.hardState() != r.prevHS || r.pendingSnap != nil || len(r.msgs) > 0 || len(r.readStates) > 0 ||
		r.lastIndex() > r.stable || r.commitLimit() > r.applied
}

// commitLimit is the highest index that may be handed out for applying.
func (r *Raft) commitLimit() uint64 { return min(r.commit, r.lastIndex()) }

// Ready returns the pending work. Handle it (see the package comment), then
// call Advance with it before calling Ready again.
func (r *Raft) Ready() Ready {
	rd := Ready{Messages: r.msgs, Snapshot: r.pendingSnap, ReadStates: r.readStates}
	r.msgs, r.readStates = nil, nil
	if hs := r.hardState(); hs != r.prevHS {
		rd.HardState, rd.HardStateChanged = hs, true
	}
	if last := r.lastIndex(); last > r.stable {
		rd.Entries = slices.Clone(r.slice(r.stable+1, last))
	}
	if r.pendingSnap != nil {
		// The stored log restarts from the snapshot: store what follows it.
		rd.Entries = slices.Clone(r.entries)
	}
	from := max(r.applied, r.snap.Index)
	if r.pendingSnap != nil {
		from = r.pendingSnap.Index
	}
	if hi := r.commitLimit(); hi > from {
		rd.CommittedEntries = slices.Clone(r.slice(from+1, hi))
	}
	return rd
}

// Advance marks rd as handled: persisted, sent and applied.
func (r *Raft) Advance(rd Ready) {
	if rd.HardStateChanged {
		r.prevHS = rd.HardState
	}
	if rd.Snapshot != nil {
		r.applied = max(r.applied, rd.Snapshot.Index)
		r.stable = max(r.stable, rd.Snapshot.Index)
		if r.pendingSnap == rd.Snapshot {
			r.pendingSnap = nil
		}
	}
	if n := len(rd.Entries); n > 0 {
		// Only entries still in the log at the same term count as persisted;
		// a later truncation may already have replaced them.
		if last := rd.Entries[n-1]; last.Index <= r.lastIndex() {
			if t, _ := r.termAt(last.Index); t == last.Term && last.Index > r.stable {
				r.stable = last.Index
			}
		}
	}
	if n := len(rd.CommittedEntries); n > 0 {
		r.applied = max(r.applied, rd.CommittedEntries[n-1].Index)
	}
	if r.role == leader {
		// The leader counts itself toward a majority only for entries it has
		// persisted; counting unpersisted ones could commit an entry that a
		// crash then erases from a majority.
		r.prs[r.id].match = r.stable
		if r.maybeCommit() {
			r.broadcastAppend()
		}
	}
}

// Compact discards log entries up to index, which must already be applied,
// replacing them with a snapshot whose Data the caller produced from its state
// machine at that index. The caller compacts its own storage the same way.
func (r *Raft) Compact(index uint64, data []byte) error {
	if index <= r.snap.Index {
		return nil
	}
	if index > r.applied || index > r.stable {
		return fmt.Errorf("raft: compact %d beyond applied %d / stable %d", index, r.applied, r.stable)
	}
	t, _ := r.termAt(index)
	r.entries = slices.Clone(r.entries[index-r.snap.Index:])
	r.snap = Snapshot{Index: index, Term: t, Data: data}
	return nil
}

// ─────────────────────────── introspection ─────────────────────────

// Status is a read-only view for callers and tests.
type Status struct {
	ID, Term, Lead, Commit, Applied, LastIndex uint64
	Role                                       string
}

// Status returns the node's current status.
func (r *Raft) Status() Status {
	return Status{ID: r.id, Term: r.term, Lead: r.lead, Commit: r.commit, Applied: r.applied,
		LastIndex: r.lastIndex(), Role: r.role.String()}
}

// Snapshot returns the current snapshot (the compaction point).
func (r *Raft) Snapshot() Snapshot { return r.snap }

// IsLeader reports whether this node currently believes it is the leader.
func (r *Raft) IsLeader() bool { return r.role == leader }

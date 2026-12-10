package memory

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	mrand "math/rand"
	"path/filepath"
	"sync"
	"time"

	"github.com/onipixel/oniworks/framework/memory/internal/raft"
)

// ErrNoQuorum is returned by a coordinated operation that this node can't
// get agreed: there is no leader it can reach (it is on the minority side of
// a partition, or the cluster lost its majority).
var ErrNoQuorum = errors.New("memory: no quorum: this node can't reach a majority of the cluster")

// coordinator runs the consensus node for the cluster's coordinated
// operations (locks, compare-and-swap): the Raft core, its WAL, and the
// consensus traffic on the gossip links. One goroutine (run) owns the Raft
// core; everything else talks to it through channels.
type coordinator struct {
	store  *Store
	g      *gossipTransport
	r      *raft.Raft
	wal    *raft.WAL
	logger *slog.Logger

	self  uint64
	ids   map[string]uint64 // node ID -> raft ID
	names map[uint64]string

	recvc  chan gossipMsg
	propc  chan proposal
	stopc  chan struct{}
	donec  chan struct{}
	failed chan struct{} // closed when the loop stops on a WAL error
	tick   time.Duration
	init   raft.Snapshot // the WAL's snapshot, restored by start

	readc chan readWait

	chunks chunkAssembler // large snapshot messages being reassembled (loop only)

	mu             sync.Mutex
	waiters        map[reqID]chan any // proposer waiting for its command's result
	reads          map[string]readWait
	applied        uint64 // last applied index, under mu
	appliedWaiters []appliedWait
	expiring       map[string]time.Time // expire commands proposed, by key+arming (loop only)
	leader         uint64               // last known leader, read by callers (under mu)
	snapAt         uint64               // last compaction index, for status (under mu)
	nextReq        uint64
	nonce          uint64 // random per process: request IDs never repeat across restarts

	sm           coordStateMachine
	compactEvery uint64 // applied entries between snapshots
}

// coordStateMachine is what the consensus log drives. apply runs each
// committed command, in log order, on every node; snapshot and restore
// serialize it for log compaction and for followers that fall behind.
type coordStateMachine interface {
	apply(index uint64, cmd []byte) any // result handed to the proposer
	snapshot() []byte
	restore(data []byte)
}

type proposal struct {
	data []byte
	errc chan error
}

type readWait struct {
	ctx  string
	errc chan error
	idx  chan uint64
}

type appliedWait struct {
	idx uint64
	ch  chan struct{}
}

// reqID identifies a proposal cluster-wide: proposing node, process nonce,
// counter. Every command carries one, so the node that proposed it (or had
// it forwarded) can tell its caller when it is applied.
type reqID [24]byte

const defaultCoordTick = 100 * time.Millisecond

// coordNow is the clock behind lease, visibility and queue-availability
// deadlines. Tests replace it to give a node a skewed clock.
var coordNow = time.Now

func raftID(nodeID string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(nodeID))
	if id := h.Sum64(); id != 0 {
		return id
	}
	return 1
}

// newCoordinator opens the WAL in dir and builds the Raft node for members.
func newCoordinator(s *Store, g *gossipTransport, members []string, dir string, tick time.Duration, sm coordStateMachine) (*coordinator, error) {
	if sm == nil {
		sm = newCoordSM()
	}
	c := &coordinator{
		store: s, g: g, logger: slog.Default(),
		ids: map[string]uint64{}, names: map[uint64]string{},
		recvc: make(chan gossipMsg, 4096), propc: make(chan proposal),
		stopc: make(chan struct{}), donec: make(chan struct{}), failed: make(chan struct{}),
		tick: tick, waiters: map[reqID]chan any{}, compactEvery: 10000, sm: sm,
		readc: make(chan readWait), reads: map[string]readWait{}, expiring: map[string]time.Time{},
		chunks: chunkAssembler{},
	}
	if c.tick <= 0 {
		c.tick = defaultCoordTick
	}
	var peers []uint64
	for _, m := range members {
		id := raftID(m)
		if other, dup := c.names[id]; dup {
			return nil, fmt.Errorf("memory: node IDs %q and %q collide; rename one", other, m)
		}
		c.ids[m], c.names[id] = id, m
		peers = append(peers, id)
	}
	c.self = c.ids[s.nodeID]
	var nonce [8]byte
	_, _ = rand.Read(nonce[:])
	c.nonce = binary.BigEndian.Uint64(nonce[:])

	w, st, err := raft.OpenWAL(dir)
	if err != nil {
		return nil, fmt.Errorf("memory: coordination WAL in %s: %w", dir, err)
	}
	c.wal, c.init = w, st.Snapshot
	c.r = raft.New(raft.Config{
		ID: c.self, Peers: peers, ElectionTick: 10, HeartbeatTick: 1,
		Rand: mrand.New(mrand.NewSource(int64(c.nonce))),
	}, st)
	return c, nil
}

// defaultDataDir is per node, so nodes sharing a machine (or a test) never
// share a log: two Raft nodes on one WAL would corrupt it.
func defaultDataDir(nodeID string) string { return filepath.Join("storage", "oni-memory", nodeID) }

// start restores the state machine from the WAL's snapshot and runs the loop.
// The committed entries after the snapshot are re-applied by the loop.
func (c *coordinator) start() {
	if len(c.init.Data) > 0 {
		c.sm.restore(c.init.Data)
	}
	go c.run()
}

func (c *coordinator) stop() {
	select {
	case <-c.stopc:
	default:
		close(c.stopc)
	}
	<-c.donec
}

// recv hands a consensus message from the transport to the loop. Never
// blocks the transport's read loop: Raft tolerates the loss.
func (c *coordinator) recv(m gossipMsg) {
	select {
	case c.recvc <- m:
	default:
	}
}

func (c *coordinator) run() {
	defer close(c.donec)
	defer c.wal.Close()
	t := time.NewTicker(c.tick)
	defer t.Stop()
	for {
		select {
		case <-c.stopc:
			return
		case <-t.C:
			c.r.Tick()
			c.proposeExpiries()
		case m := <-c.recvc:
			c.handle(m)
		case p := <-c.propc:
			p.errc <- c.propose(p.data)
		case rw := <-c.readc:
			if err := c.r.ReadIndex([]byte(rw.ctx)); err != nil {
				rw.errc <- ErrNoQuorum
			} else {
				c.mu.Lock()
				c.reads[rw.ctx] = rw
				c.mu.Unlock()
				rw.errc <- nil
			}
		}
		if err := c.processReady(); err != nil {
			// A failed disk write leaves the WAL in an unknown state:
			// continuing could break promises already made to peers.
			c.logger.Error("memory: coordination stopped: WAL write failed; restart the node", "error", err)
			close(c.failed)
			c.failWaiters()
			<-c.stopc
			return
		}
	}
}

func (c *coordinator) handle(m gossipMsg) {
	switch m.Type {
	case "raft":
		if m.Raft != nil {
			c.r.Step(*m.Raft)
		}
	case "raft-fwd":
		if c.r.IsLeader() {
			_ = c.r.Propose(m.Data) // lost if we just stepped down: the caller times out
		}
	case "raft-chunk":
		if full := c.chunks.add(m.Chunk); full != nil {
			c.r.Step(*full)
		}
	}
}

// ─────────────────────────── large snapshots ─────────────────────────

const (
	// snapChunkBytes splits snapshot messages well under the 8 MiB gossip
	// frame limit.
	snapChunkBytes = 4 << 20
	// maxSnapshotBytes bounds what a receiver will reassemble.
	maxSnapshotBytes = 1 << 30
)

// snapChunk is one part of a snapshot message too big for one frame. The
// first carries the message itself (Head) with its data removed.
type snapChunk struct {
	From  uint64 // sender's raft ID
	ID    uint64 // the transfer
	Seq   int
	Total int
	Data  []byte
	Head  *raft.Message
}

// sendRaft sends a consensus message, splitting a large snapshot into chunks.
// A lost chunk needs no retry logic: the follower never answers, and the
// leader resends the whole snapshot after an election timeout.
func (c *coordinator) sendRaft(m raft.Message) {
	to := c.names[m.To]
	if m.Type != raft.MsgSnap || m.Snapshot == nil || len(m.Snapshot.Data) <= snapChunkBytes {
		c.g.sendTo(to, gossipMsg{Type: "raft", Raft: &m})
		return
	}
	if len(m.Snapshot.Data) > maxSnapshotBytes {
		c.logger.Error("memory: coordination snapshot over the transfer limit; a lagging node can't catch up",
			"bytes", len(m.Snapshot.Data), "limit", maxSnapshotBytes, "to", to)
		return
	}
	// Raft re-sends an unanswered snapshot every election timeout. One that
	// takes longer than that to transmit would queue copies behind itself
	// (and overflow the queue, tearing them), so wait for the link to drain.
	if c.g.raftBacklog(to) > 0 {
		return
	}
	for _, ch := range splitSnapshot(m, c.self, snapChunkBytes) {
		c.g.sendTo(to, gossipMsg{Type: "raft-chunk", Chunk: ch})
	}
}

// splitSnapshot cuts a snapshot message into chunks of at most size bytes.
func splitSnapshot(m raft.Message, from uint64, size int) []*snapChunk {
	data := m.Snapshot.Data
	snap := *m.Snapshot
	snap.Data = nil
	head := m
	head.Snapshot = &snap
	var idb [8]byte
	_, _ = rand.Read(idb[:])
	id := binary.BigEndian.Uint64(idb[:])
	total := (len(data) + size - 1) / size
	out := make([]*snapChunk, total)
	for i := range total {
		out[i] = &snapChunk{From: from, ID: id, Seq: i, Total: total, Data: data[i*size : min((i+1)*size, len(data))]}
	}
	out[0].Head = &head
	return out
}

// chunkAssembler rebuilds chunked snapshot messages, one transfer per sender.
// Loop-owned: not safe for concurrent use.
type chunkAssembler map[uint64]*assembly

type assembly struct {
	id    uint64
	parts [][]byte
	got   int
	size  int
	head  *raft.Message
}

// add records ch and returns the full message once every chunk arrived.
func (ca chunkAssembler) add(ch *snapChunk) *raft.Message {
	if ch == nil || ch.Total <= 0 || ch.Seq < 0 || ch.Seq >= ch.Total ||
		ch.Total > maxSnapshotBytes/snapChunkBytes+1 {
		return nil
	}
	a := ca[ch.From]
	if a == nil || a.id != ch.ID {
		if ch.Seq != 0 {
			return nil // a stray chunk of an abandoned transfer
		}
		a = &assembly{id: ch.ID, parts: make([][]byte, ch.Total)} // a new transfer replaces the old
		ca[ch.From] = a
	}
	if len(a.parts) != ch.Total || a.parts[ch.Seq] != nil {
		return nil // inconsistent, or a duplicate
	}
	a.parts[ch.Seq] = ch.Data
	a.got++
	a.size += len(ch.Data)
	if ch.Head != nil {
		a.head = ch.Head
	}
	if a.size > maxSnapshotBytes {
		delete(ca, ch.From)
		return nil
	}
	if a.got < len(a.parts) || a.head == nil || a.head.Snapshot == nil {
		return nil
	}
	delete(ca, ch.From)
	full := *a.head
	snap := *full.Snapshot
	snap.Data = make([]byte, 0, a.size)
	for _, p := range a.parts {
		snap.Data = append(snap.Data, p...)
	}
	full.Snapshot = &snap
	return &full
}

// propose runs on the loop: propose locally when leading, else forward to
// the known leader. Returning nil means "accepted", not "applied".
func (c *coordinator) propose(data []byte) error {
	if c.r.IsLeader() {
		return c.r.Propose(data)
	}
	lead := c.r.Status().Lead
	if lead == 0 {
		return ErrNoQuorum
	}
	c.g.sendTo(c.names[lead], gossipMsg{Type: "raft-fwd", Data: data})
	return nil
}

func (c *coordinator) processReady() error {
	for c.r.HasReady() {
		rd := c.r.Ready()
		if err := c.wal.Save(rd); err != nil { // 1. persist
			return err
		}
		for i := range rd.Messages { // 2. send
			c.sendRaft(rd.Messages[i])
		}
		if rd.Snapshot != nil { // 3. apply
			c.sm.restore(rd.Snapshot.Data)
		}
		for _, e := range rd.CommittedEntries {
			c.applyEntry(e)
		}
		c.mu.Lock()
		for _, rs := range rd.ReadStates {
			if rw, ok := c.reads[string(rs.Context)]; ok {
				delete(c.reads, string(rs.Context))
				rw.idx <- rs.Index
			}
		}
		c.mu.Unlock()
		c.r.Advance(rd) // 4.
	}
	st := c.r.Status()
	c.mu.Lock()
	c.leader, c.snapAt, c.applied = st.Lead, c.snapIndex(), st.Applied
	kept := c.appliedWaiters[:0]
	for _, w := range c.appliedWaiters {
		if w.idx <= c.applied {
			close(w.ch)
		} else {
			kept = append(kept, w)
		}
	}
	c.appliedWaiters = kept
	c.mu.Unlock()
	return c.maybeCompact(st.Applied)
}

func (c *coordinator) applyEntry(e raft.Entry) {
	if len(e.Data) < len(reqID{}) {
		return // a leader's no-op
	}
	var id reqID
	copy(id[:], e.Data)
	res := c.sm.apply(e.Index, e.Data[len(id):])
	c.mu.Lock()
	if w, ok := c.waiters[id]; ok {
		w <- res
		delete(c.waiters, id)
	}
	c.mu.Unlock()
}

// maybeCompact snapshots the state machine every compactEvery entries so the
// WAL and the in-memory log stay bounded.
func (c *coordinator) maybeCompact(applied uint64) error {
	if c.compactEvery == 0 || applied < c.snapIndex()+c.compactEvery {
		return nil
	}
	data := c.sm.snapshot()
	if err := c.r.Compact(applied, data); err != nil {
		return nil // not yet persisted that far; try on a later round
	}
	return c.wal.Compact(c.r.Snapshot())
}

func (c *coordinator) snapIndex() uint64 { return c.r.Snapshot().Index }

// snapIndexSafe reads the compaction point from outside the loop.
func (c *coordinator) snapIndexSafe() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapAt
}

func (c *coordinator) failWaiters() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, w := range c.waiters {
		close(w)
		delete(c.waiters, id)
	}
}

// newReqID returns a cluster-unique request ID.
func (c *coordinator) newReqID() reqID {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextReq++
	var id reqID
	binary.BigEndian.PutUint64(id[0:8], c.self)
	binary.BigEndian.PutUint64(id[8:16], c.nonce)
	binary.BigEndian.PutUint64(id[16:24], c.nextReq)
	return id
}

// Propose submits cmd and waits until it is applied on this node (and so
// committed cluster-wide), returning the state machine's result. ctx bounds
// the wait: on expiry the command may still be applied later.
func (c *coordinator) Propose(ctx context.Context, cmd []byte) (any, error) {
	id := c.newReqID()
	done := make(chan any, 1)
	c.mu.Lock()
	c.waiters[id] = done
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.waiters, id)
		c.mu.Unlock()
	}()

	p := proposal{data: append(id[:], cmd...), errc: make(chan error, 1)}
	select {
	case c.propc <- p:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.failed:
		return nil, ErrNoQuorum
	case <-c.donec:
		return nil, ErrNoQuorum
	}
	if err := <-p.errc; err != nil {
		return nil, err
	}
	select {
	case res := <-done:
		select {
		case <-c.failed:
			return nil, ErrNoQuorum // woken by failWaiters, not applied
		default:
			return res, nil
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.failed:
		return nil, ErrNoQuorum
	case <-c.donec:
		return nil, ErrNoQuorum
	}
}

// Read waits until this node's state machine reflects every write committed
// before the call (ReadIndex), then the caller can read it: linearizable.
func (c *coordinator) Read(ctx context.Context) error {
	id := c.newReqID()
	rw := readWait{ctx: string(id[:]), errc: make(chan error, 1), idx: make(chan uint64, 1)}
	defer func() {
		c.mu.Lock()
		delete(c.reads, rw.ctx)
		c.mu.Unlock()
	}()
	select {
	case c.readc <- rw:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.failed:
		return ErrNoQuorum
	case <-c.donec:
		return ErrNoQuorum
	}
	if err := <-rw.errc; err != nil {
		return err
	}
	var index uint64
	select {
	case index = <-rw.idx:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.failed:
		return ErrNoQuorum
	case <-c.donec:
		return ErrNoQuorum
	}
	c.mu.Lock()
	if c.applied >= index {
		c.mu.Unlock()
		return nil
	}
	w := appliedWait{idx: index, ch: make(chan struct{})}
	c.appliedWaiters = append(c.appliedWaiters, w)
	c.mu.Unlock()
	select {
	case <-w.ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-c.donec:
		return ErrNoQuorum
	}
}

// proposeExpiries runs on the loop each tick: the leader turns its passed
// local deadlines into expire commands (re-proposing one not yet applied
// after a second, in case the proposal was lost).
func (c *coordinator) proposeExpiries() {
	sm, ok := c.sm.(interface{ expired(time.Time) []coordCmd })
	if !ok || !c.r.IsLeader() {
		return
	}
	now := coordNow()
	for _, cmd := range sm.expired(now) {
		key := fmt.Sprintf("%s\x00%d", cmd.Key, cmd.Token) // per arming
		if at, ok := c.expiring[key]; ok && now.Sub(at) < time.Second {
			continue
		}
		data, err := encodeCmd(cmd)
		if err != nil {
			continue
		}
		id := c.newReqID()
		if c.r.Propose(append(id[:], data...)) == nil {
			c.expiring[key] = now
		}
	}
	for k, at := range c.expiring {
		if now.Sub(at) > time.Minute {
			delete(c.expiring, k)
		}
	}
}

// isLeader reports whether this node currently leads (for tests and status).
func (c *coordinator) isLeader() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.leader == c.self
}

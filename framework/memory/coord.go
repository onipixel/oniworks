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

	mu      sync.Mutex
	waiters map[reqID]chan struct{}
	leader  uint64 // last known leader, read by callers (under mu)
	snapAt  uint64 // last compaction index, for status (under mu)
	nextReq uint64
	nonce   uint64 // random per process: request IDs never repeat across restarts

	sm           coordStateMachine
	compactEvery uint64 // applied entries between snapshots
}

// coordStateMachine is what the consensus log drives. apply runs each
// committed command, in log order, on every node; snapshot and restore
// serialize it for log compaction and for followers that fall behind.
type coordStateMachine interface {
	apply(cmd []byte)
	snapshot() []byte
	restore(data []byte)
}

// nopStateMachine stands in until the coordinated operations exist.
type nopStateMachine struct{}

func (nopStateMachine) apply([]byte)     {}
func (nopStateMachine) snapshot() []byte { return nil }
func (nopStateMachine) restore([]byte)   {}

type proposal struct {
	data []byte
	errc chan error
}

// reqID identifies a proposal cluster-wide: proposing node, process nonce,
// counter. Every command carries one, so the node that proposed it (or had
// it forwarded) can tell its caller when it is applied.
type reqID [24]byte

const defaultCoordTick = 100 * time.Millisecond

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
		sm = nopStateMachine{}
	}
	c := &coordinator{
		store: s, g: g, logger: slog.Default(),
		ids: map[string]uint64{}, names: map[uint64]string{},
		recvc: make(chan gossipMsg, 4096), propc: make(chan proposal),
		stopc: make(chan struct{}), donec: make(chan struct{}), failed: make(chan struct{}),
		tick: tick, waiters: map[reqID]chan struct{}{}, compactEvery: 10000, sm: sm,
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
		case m := <-c.recvc:
			c.handle(m)
		case p := <-c.propc:
			p.errc <- c.propose(p.data)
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
	}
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
			// shortcut: a snapshot message larger than the 8 MiB gossip frame
			// is dropped by the writer, so a follower that needs it never
			// catches up; chunk MsgSnap once the state machine can get that big.
			m := rd.Messages[i]
			c.g.sendTo(c.names[m.To], gossipMsg{Type: "raft", Raft: &m})
		}
		if rd.Snapshot != nil { // 3. apply
			c.sm.restore(rd.Snapshot.Data)
		}
		for _, e := range rd.CommittedEntries {
			c.applyEntry(e)
		}
		c.r.Advance(rd) // 4.
	}
	st := c.r.Status()
	c.mu.Lock()
	c.leader, c.snapAt = st.Lead, c.snapIndex()
	c.mu.Unlock()
	return c.maybeCompact(st.Applied)
}

func (c *coordinator) applyEntry(e raft.Entry) {
	if len(e.Data) < len(reqID{}) {
		return // a leader's no-op
	}
	var id reqID
	copy(id[:], e.Data)
	c.sm.apply(e.Data[len(id):])
	c.mu.Lock()
	if w, ok := c.waiters[id]; ok {
		close(w)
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

// Propose submits cmd and waits until it is applied on this node (and so
// committed cluster-wide). ctx bounds the wait: on expiry the command may
// still be applied later; callers needing exactly-once make cmd idempotent.
func (c *coordinator) Propose(ctx context.Context, cmd []byte) error {
	c.mu.Lock()
	c.nextReq++
	var id reqID
	binary.BigEndian.PutUint64(id[0:8], c.self)
	binary.BigEndian.PutUint64(id[8:16], c.nonce)
	binary.BigEndian.PutUint64(id[16:24], c.nextReq)
	done := make(chan struct{})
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
		return ctx.Err()
	case <-c.failed:
		return ErrNoQuorum
	case <-c.donec:
		return ErrNoQuorum
	}
	if err := <-p.errc; err != nil {
		return err
	}
	select {
	case <-done:
		select {
		case <-c.failed:
			return ErrNoQuorum // woken by failWaiters, not applied
		default:
			return nil
		}
	case <-ctx.Done():
		return ctx.Err()
	case <-c.failed:
		return ErrNoQuorum
	case <-c.donec:
		return ErrNoQuorum
	}
}

// isLeader reports whether this node currently leads (for tests and status).
func (c *coordinator) isLeader() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.leader == c.self
}

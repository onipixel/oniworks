package memory

import (
	"context"
	"encoding/gob"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Options configures a Store instance.
type Options struct {
	// NodeID uniquely identifies this node. Auto-generated if empty.
	NodeID string

	// BindAddr is the TCP address this node listens on for gossip (e.g. "0.0.0.0:7946").
	// Leave empty to run in single-node mode (no gossip, no cross-node sync).
	BindAddr string

	// Peers lists the other nodes, as "<nodeID>@<host:port>" or a plain
	// "<host:port>". Every node dials every peer (full mesh). On connect, nodes
	// exchange IDs and refuse a peer that shares their NodeID, answers at an
	// address configured for another node, or (when every entry has an ID)
	// has a different member list. An entry with this node's own ID is
	// skipped, so all nodes can share one list.
	//
	// The list is also who may connect: a node accepts cluster connections
	// only from the addresses these entries resolve to, and (with IDs) only
	// from a node whose ID is listed. If peers reach each other through NAT
	// or a proxy, list the address the other nodes see.
	// Example: []string{"node-2@10.0.0.2:7946", "node-3@10.0.0.3:7946"}
	Peers []string

	// GossipSecret is a pre-shared secret used to authenticate peer connections.
	// Every node in a cluster must share the same value. If empty, gossip runs
	// UNAUTHENTICATED (any host that can reach BindAddr can read and inject data)
	// and a loud warning is logged — set this for any non-trusted network.
	GossipSecret string

	// Persist enables snapshot-to-disk on shutdown.
	Persist bool
	// SnapshotPath is the file path for the snapshot (default: "storage/memory.snap").
	SnapshotPath string

	// GracefulSave saves snapshot on SIGTERM/SIGINT.
	GracefulSave bool

	// RedisURL enables the Redis sync adapter instead of the built-in gossip.
	// When set, gossip is disabled and Redis pub/sub is used for cross-node sync.
	// Example: "redis://localhost:6379"
	RedisURL string

	// MaxKeys caps the number of stored keys (0 = unlimited).
	MaxKeys int

	// EvictInterval is how often the TTL eviction loop runs (default: 30s).
	EvictInterval time.Duration

	// DataDir holds the coordination log (Raft WAL and snapshots), used when
	// every Peers entry carries a node ID. Default "storage/oni-memory/<NodeID>".
	// It must survive restarts: a node that loses it must not rejoin as if
	// nothing happened.
	DataDir string

	coordTick time.Duration     // tests only: consensus tick (default 100ms)
	coordSM   coordStateMachine // tests only: replaces the coordination state machine
	coordSnap uint64            // tests only: entries between coordination snapshots
}

// entry is a single KV entry with TTL metadata.
type entry struct {
	Value     any
	ExpiresAt time.Time // zero means no expiry
	// Clock is the write's clock. For a counter it is the epoch: the clock of
	// the Set or Delete the counter started from (zero for a never-written
	// key). Increments don't tick it; they merge through Counter instead.
	Clock   ClockValue
	Counter *counter // non-nil for keys written by Incr/Decr
}

// defaultTombstoneTTL is how long delete tombstones are retained before the
// eviction tick garbage-collects them. Peers push their full state on every
// reconnect, so a tombstone must outlive any disconnect it should survive: a
// peer cut off for longer could re-push a key deleted meanwhile. Tombstones of
// keys that had a TTL are dropped once that TTL passes (resurrecting an
// expired key is harmless), so only keys without a TTL pay for the full day.
const defaultTombstoneTTL = 24 * time.Hour

// tombstone records a delete with its clock so late-arriving, causally older
// sets cannot resurrect the key (and so a stale delete cannot kill a newer set).
type tombstone struct {
	clock ClockValue
	until time.Time // when the eviction tick may drop it
}

// newTombstone records a delete at clock of old (nil if absent locally). until,
// if set, is the GC time the deleting node chose: catch-up carries it so
// peers re-pushing a tombstone never extend its life.
func (s *Store) newTombstone(clock ClockValue, old *entry, until time.Time) tombstone {
	t := tombstone{clock: clock, until: time.Now().Add(s.tombstoneTTL)}
	if old != nil && !old.ExpiresAt.IsZero() && old.ExpiresAt.Before(t.until) {
		t.until = old.ExpiresAt
	}
	if !until.IsZero() && until.Before(t.until) {
		t.until = until
	}
	return t
}

func (e *entry) expired() bool {
	return !e.ExpiresAt.IsZero() && time.Now().After(e.ExpiresAt)
}

// Store is the OniWorks distributed in-memory database.
// It provides KV storage, pub/sub, TTL eviction, snapshot persistence,
// and cross-node sync via TCP gossip (or Redis as optional adapter).
type Store struct {
	opts   Options
	nodeID string
	clock  *VectorClock

	mu   sync.RWMutex
	data map[string]*entry
	// tombs records recent deletes (key → tombstone) for conflict resolution
	// against reordered remote sets. GC'd by evict after tombstoneTTL.
	tombs        map[string]tombstone
	tombstoneTTL time.Duration

	pubsub *PubSub
	gossip *gossipTransport  // nil in single-node mode
	redis  *redisSyncAdapter // nil when not configured
	coord  *coordinator      // nil unless Peers carry node IDs (see Options.Peers)
	local  *localCoord       // single node: coordinated operations without consensus
	csm    *coordSM          // the coordination state machine (Lock, CAS, CGet)

	ctx    context.Context
	cancel context.CancelFunc
}

// New creates and starts a Store.
func New(opts Options) *Store {
	nodeID := opts.NodeID
	if nodeID == "" {
		nodeID = generateNodeID()
		if _, members := parsePeers("", opts.Peers); members != nil && opts.RedisURL == "" {
			slog.Error("memory: Peers carry node IDs but NodeID is empty; peers will refuse this node — set NodeID to this node's ID from the list")
		}
		if opts.BindAddr != "" || opts.RedisURL != "" {
			slog.Warn("memory: NodeID not set; each restart adds a permanent vector-clock entry to every value and sync message — set a stable NodeID per node", "node_id", nodeID)
		}
	}
	if opts.SnapshotPath == "" {
		opts.SnapshotPath = "storage/memory.snap"
	}
	if opts.EvictInterval <= 0 {
		opts.EvictInterval = 30 * time.Second
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &Store{
		opts:         opts,
		nodeID:       nodeID,
		clock:        NewVectorClock(nodeID),
		data:         make(map[string]*entry),
		tombs:        make(map[string]tombstone),
		tombstoneTTL: defaultTombstoneTTL,
		ctx:          ctx,
		cancel:       cancel,
	}
	s.pubsub = newPubSub()

	// Load snapshot if it exists
	if opts.Persist {
		_ = s.loadSnapshot()
	}

	// Start TTL eviction loop
	go s.evictLoop()

	// Start cross-node transport
	s.csm = newCoordSM()
	if opts.RedisURL == "" && opts.BindAddr == "" {
		s.local = newLocalCoord(s.csm)
	}
	if opts.RedisURL != "" {
		s.redis = newRedisSyncAdapter(s, opts.RedisURL)
	} else if opts.BindAddr != "" {
		s.gossip = newGossipTransport(s, opts.BindAddr, opts.Peers, opts.GossipSecret)
		if _, members := parsePeers(nodeID, opts.Peers); members != nil {
			dir := opts.DataDir
			if dir == "" {
				dir = defaultDataDir(nodeID)
			}
			sm := coordStateMachine(s.csm)
			if opts.coordSM != nil {
				sm = opts.coordSM
			}
			c, err := newCoordinator(s, s.gossip, members, dir, opts.coordTick, sm)
			if err == nil && opts.coordSnap > 0 {
				c.compactEvery = opts.coordSnap
			}
			if err != nil {
				// Gossip still works; only coordinated operations are off.
				slog.Error("memory: cluster coordination disabled", "error", err)
			} else {
				s.coord = c
				c.start()
			}
		}
	}

	// Graceful shutdown
	if opts.GracefulSave {
		go s.watchShutdown()
	}

	return s
}

// ─────────────────────────── KV operations ────────────────────────

// Set stores key with value and an optional TTL (0 = no expiry).
//
// If Options.MaxKeys is set, a Set that would create a NEW key while the store
// is at capacity is rejected (updates to existing keys always succeed). The
// rejection is logged; callers that need a guaranteed write should provision a
// larger cap. A zero MaxKeys means unlimited.
func (s *Store) Set(key string, value any, ttl time.Duration) {
	e := &entry{Value: value}
	if ttl > 0 {
		e.ExpiresAt = time.Now().Add(ttl)
	}
	s.mu.Lock()
	if s.opts.MaxKeys > 0 {
		if _, exists := s.data[key]; !exists && len(s.data) >= s.opts.MaxKeys {
			s.mu.Unlock()
			slog.Warn("memory: MaxKeys reached, rejecting new key", "key", key, "max_keys", s.opts.MaxKeys)
			return
		}
	}
	// Tick under s.mu: ticking before the lock let a racing older write land
	// last here while peers kept the newer one.
	e.Clock = s.clock.Tick()
	s.data[key] = e
	// A fresh local write supersedes any prior delete of this key: its clock
	// ticks past everything this node has merged, so clear the tombstone.
	delete(s.tombs, key)
	s.mu.Unlock()

	// Notify pub/sub subscribers for this key
	s.pubsub.publish("key:"+key, value)

	// Sync to peers
	s.syncSet(key, e)
}

// Get retrieves a value. Returns (nil, false) if absent or expired.
func (s *Store) Get(key string) (any, bool) {
	s.mu.RLock()
	e, ok := s.data[key]
	s.mu.RUnlock()
	if !ok {
		return nil, false
	}
	if e.expired() {
		// Best-effort lazy eviction; evictLoop will clean it up.
		s.mu.Lock()
		if cur, still := s.data[key]; still && cur.expired() {
			delete(s.data, key)
		}
		s.mu.Unlock()
		return nil, false
	}
	return e.Value, true
}

// GetString retrieves a string value. Returns ("", false) if absent or wrong type.
func (s *Store) GetString(key string) (string, bool) {
	v, ok := s.Get(key)
	if !ok {
		return "", false
	}
	str, ok := v.(string)
	return str, ok
}

// GetInt64 retrieves an int64 value.
func (s *Store) GetInt64(key string) (int64, bool) {
	v, ok := s.Get(key)
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	}
	return 0, false
}

// TTL returns the remaining lifetime of key. ok is false if the key is absent
// or expired; a key with no expiry returns (0, true).
func (s *Store) TTL(key string) (ttl time.Duration, ok bool) {
	s.mu.RLock()
	e, found := s.data[key]
	s.mu.RUnlock()
	if !found || e.expired() {
		return 0, false
	}
	if e.ExpiresAt.IsZero() {
		return 0, true
	}
	return time.Until(e.ExpiresAt), true
}

// Has reports whether a key exists and is not expired.
func (s *Store) Has(key string) bool {
	_, ok := s.Get(key)
	return ok
}

// Delete removes a key. The delete is stamped with a fresh clock and recorded
// as a tombstone so a reordered (causally older) remote set cannot resurrect
// the key here or on peers.
func (s *Store) Delete(key string) {
	s.mu.Lock()
	cv := s.clock.Tick() // under s.mu, same reason as Set
	s.tombs[key] = s.newTombstone(cv, s.data[key], time.Time{})
	delete(s.data, key)
	s.mu.Unlock()
	s.syncDelete(key, cv)
}

// Expire updates the TTL of an existing, unexpired key and syncs it to peers.
// Returns false if the key is absent or expired.
func (s *Store) Expire(key string, ttl time.Duration) bool {
	s.mu.Lock()
	old, ok := s.data[key]
	if !ok || old.expired() {
		s.mu.Unlock()
		return false
	}
	// Store a fresh copy rather than mutating: Get reads entries outside the
	// lock, and peers only accept the new TTL with a newer clock.
	e := &entry{Value: old.Value, Clock: s.clock.Tick()}
	if old.Counter != nil {
		// A counter keeps its epoch (a new clock would make peers treat this
		// as a reset and drop increments they hold); the TTL merges instead.
		e.Clock, e.Counter = old.Clock, old.Counter
	}
	if ttl > 0 {
		e.ExpiresAt = time.Now().Add(ttl)
	}
	s.data[key] = e
	s.mu.Unlock()
	if e.Counter != nil {
		s.syncCounter(key, e)
	} else {
		s.syncSet(key, e)
	}
	return true
}

// ─────────────────────────── Atomic operations ─────────────────────

// Incr atomically increments a counter key by 1. Creates with value 1 if absent.
// Returns the new value.
func (s *Store) Incr(key string) int64 {
	return s.IncrBy(key, 1)
}

// IncrBy atomically increments a counter key by n and returns the new value.
//
// Counters are cluster-wide: concurrent increments on different nodes add up
// (see counter). An existing TTL is kept. A Set or Delete of the key resets
// the counter; when a reset and increments race across nodes, the reset wins.
func (s *Store) IncrBy(key string, n int64) int64 {
	s.mu.Lock()
	var e *entry
	switch old, ok := s.data[key]; {
	case ok && !old.expired() && old.Counter != nil:
		e = &entry{Clock: old.Clock, ExpiresAt: old.ExpiresAt, Counter: old.Counter.add(s.nodeID, n)}
	case ok && !old.expired():
		// A plain value becomes the base; its clock is the epoch, so every node
		// converting the same Set builds on the same base.
		e = &entry{Clock: old.Clock, ExpiresAt: old.ExpiresAt, Counter: (&counter{Base: toInt64(old.Value)}).add(s.nodeID, n)}
	default:
		// A fresh key: after a delete the epoch is the delete's clock (peers
		// holding that tombstone accept it), otherwise the zero clock, which
		// every node shares so concurrent first increments merge.
		// shortcut: a counter that expires and is re-created reuses the zero
		// epoch, so a node whose clock lags past the expiry can merge old
		// counts into the new one; use window-scoped keys (e.g. "rl:ip:<minute>")
		// for rate limits, or add an incarnation number if this bites.
		var epoch ClockValue
		if t, ok := s.tombs[key]; ok {
			epoch = t.clock
		}
		e = &entry{Clock: epoch, Counter: (&counter{}).add(s.nodeID, n)}
	}
	e.Value = e.Counter.value()
	s.data[key] = e
	delete(s.tombs, key) // the counter's epoch already supersedes the delete
	s.mu.Unlock()
	s.syncCounter(key, e)
	return e.Value.(int64)
}

// Decr atomically decrements a counter key by 1.
func (s *Store) Decr(key string) int64 { return s.IncrBy(key, -1) }

// CompareAndSwap atomically updates key to newValue only if it currently equals expected.
// Returns true if the swap occurred.
func (s *Store) CompareAndSwap(key string, expected, newValue any, ttl time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	e, exists := s.data[key]
	currentVal := any(nil)
	if exists && !e.expired() {
		currentVal = e.Value
	}

	if !reflect.DeepEqual(currentVal, expected) {
		return false
	}

	cv := s.clock.Tick()
	ne := &entry{Value: newValue, Clock: cv}
	if ttl > 0 {
		ne.ExpiresAt = time.Now().Add(ttl)
	}
	s.data[key] = ne
	delete(s.tombs, key) // local write supersedes any prior delete
	return true
}

// ─────────────────────────── Key scanning ──────────────────────────

// Keys returns all non-expired keys matching the given glob prefix pattern.
// Use "*" to match all keys. Use "session:*" to match all session keys.
func (s *Store) Keys(pattern string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var keys []string
	for k, e := range s.data {
		if e.expired() {
			continue
		}
		if globMatch(pattern, k) {
			keys = append(keys, k)
		}
	}
	return keys
}

// globMatch reports whether s matches a glob pattern where "*" matches any run
// of characters (including none). Unlike a trailing-only prefix match, "*" may
// appear anywhere — e.g. "oni:presence:*:conn5" matches a connection's presence
// keys across every channel.
func globMatch(pattern, s string) bool {
	if pattern == "*" {
		return true
	}
	if !strings.Contains(pattern, "*") {
		return pattern == s
	}
	parts := strings.Split(pattern, "*")
	// The first segment must be a prefix.
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	// Middle segments must appear in order.
	for _, mid := range parts[1 : len(parts)-1] {
		idx := strings.Index(s, mid)
		if idx < 0 {
			return false
		}
		s = s[idx+len(mid):]
	}
	// The last segment must be a suffix of what remains.
	return strings.HasSuffix(s, parts[len(parts)-1])
}

// Count returns the number of non-expired keys matching a pattern.
func (s *Store) Count(pattern string) int { return len(s.Keys(pattern)) }

// Flush removes all keys. Use only in development/tests.
func (s *Store) Flush() {
	s.mu.Lock()
	s.data = make(map[string]*entry)
	s.tombs = make(map[string]tombstone)
	s.mu.Unlock()
}

// ─────────────────────────── Pub/Sub ──────────────────────────────

// Publish broadcasts payload to all subscribers of topic.
// Cross-node: the gossip/Redis transport propagates this to peer nodes.
func (s *Store) Publish(topic string, payload any) {
	s.pubsub.publish(topic, payload)
	s.syncPublish(topic, payload)
}

// Subscribe registers handler to receive messages on topic.
// Topic can include wildcards: "user.*" matches "user.login", "user.logout".
// Returns a cancel function that unsubscribes the handler.
func (s *Store) Subscribe(topic string, handler func(topic string, payload any)) func() {
	return s.pubsub.subscribe(topic, handler)
}

// ─────────────────────────── Lifecycle ────────────────────────────

// Shutdown stops the store, saves snapshot if configured, and closes gossip connections.
func (s *Store) Shutdown() error {
	s.cancel()
	if s.coord != nil {
		s.coord.stop()
	}
	if s.local != nil {
		s.local.close()
	}
	if s.gossip != nil {
		s.gossip.stop()
	}
	if s.redis != nil {
		s.redis.stop()
	}
	// Stop all pub/sub subscriber delivery goroutines so they don't leak.
	if s.pubsub != nil {
		s.pubsub.closeAll()
	}
	if s.opts.Persist {
		return s.saveSnapshot()
	}
	return nil
}

// ─────────────────────────── internal ──────────────────────────────

func (s *Store) evictLoop() {
	ticker := time.NewTicker(s.opts.EvictInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.evict()
		}
	}
}

func (s *Store) evict() {
	now := time.Now()
	s.mu.Lock()
	for k, e := range s.data {
		if !e.ExpiresAt.IsZero() && now.After(e.ExpiresAt) {
			delete(s.data, k)
		}
	}
	// GC delete tombstones once they outlive the reordering window.
	for k, t := range s.tombs {
		if now.After(t.until) {
			delete(s.tombs, k)
		}
	}
	s.mu.Unlock()
}

func (s *Store) watchShutdown() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)
	// Always release the signal registration so we don't leak an OS signal
	// handler when the store shuts down via ctx cancellation.
	defer signal.Stop(ch)
	select {
	case <-ch:
		_ = s.Shutdown()
	case <-s.ctx.Done():
	}
}

// applyRemoteSet applies a write received from a peer node (gossip or Redis).
// It reports whether the write actually won the last-write-wins comparison and
// was applied, so callers only fire the key notification on a real change.
func (s *Store) applyRemoteSet(key string, value any, expiresAt time.Time, clock ClockValue) bool {
	s.clock.Merge(clock)
	s.mu.Lock()
	// Consult delete tombstones first: if the key was deleted with a clock that
	// wins against this write, the set is stale — do not resurrect the key.
	// Otherwise the set is newer than the delete and clears the tombstone.
	if t, ok := s.tombs[key]; ok {
		if t.clock.After(clock) {
			s.mu.Unlock()
			return false
		}
		delete(s.tombs, key)
	}
	existing, ok := s.data[key]
	// Last-write-wins: only apply if received clock is newer. A re-delivered
	// Set that a local counter was built on (same clock) must not undo it.
	applied := !ok || (!existing.Clock.After(clock) && !(existing.Counter != nil && sameClock(existing.Clock, clock)))
	if applied {
		s.data[key] = &entry{Value: value, ExpiresAt: expiresAt, Clock: clock}
	}
	s.mu.Unlock()
	// Notify local subscribers only when the write actually took effect —
	// otherwise a stale remote set would spuriously wake watchers.
	if applied {
		s.pubsub.publish("key:"+key, value)
	}
	return applied
}

// applyRemoteDelete applies a delete received from a peer, using the delete's
// clock to resolve conflicts: a delete that lost to a newer local set is
// ignored, and a winning delete leaves a tombstone so a reordered older set
// arriving later cannot resurrect the key.
func (s *Store) applyRemoteDelete(key string, clock ClockValue, until time.Time) {
	if len(clock.Vector) == 0 {
		// Unclocked delete (older peer / legacy wire format): apply
		// unconditionally, preserving the previous behavior.
		s.mu.Lock()
		delete(s.data, key)
		s.mu.Unlock()
		return
	}
	s.clock.Merge(clock)
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.data[key]
	if ok && existing.Clock.After(clock) {
		// The local value is newer than the delete — the delete lost.
		return
	}
	delete(s.data, key)
	if t, ok := s.tombs[key]; !ok || clock.After(t.clock) {
		s.tombs[key] = s.newTombstone(clock, existing, until)
	}
}

// applyRemotePublish delivers a pub/sub message from a peer to local subscribers.
func (s *Store) applyRemotePublish(topic string, payload any) {
	s.pubsub.publish(topic, payload)
}

// applyRemoteCounter merges a peer's counter state for key. Copies with the
// same epoch merge slot-by-slot; otherwise the newer epoch (a later reset)
// replaces the older one, exactly like last-write-wins for plain values.
func (s *Store) applyRemoteCounter(key string, epoch ClockValue, expiresAt time.Time, c *counter) {
	if c == nil || (!expiresAt.IsZero() && time.Now().After(expiresAt)) {
		return // nothing to merge, or a dead incarnation
	}
	s.clock.Merge(epoch)
	s.mu.Lock()
	defer s.mu.Unlock()
	if t, ok := s.tombs[key]; ok {
		if t.clock.After(epoch) {
			return // deleted after this counter started
		}
		delete(s.tombs, key)
	}
	var e *entry
	switch old, ok := s.data[key]; {
	case !ok || old.expired():
		e = &entry{Clock: epoch, ExpiresAt: expiresAt, Counter: c}
	case sameClock(old.Clock, epoch):
		merged := c
		if old.Counter != nil {
			merged = old.Counter.merge(c)
		} // else: the local plain value is this counter's base Set
		e = &entry{Clock: epoch, ExpiresAt: laterExpiry(old.ExpiresAt, expiresAt), Counter: merged}
	case epoch.After(old.Clock):
		e = &entry{Clock: epoch, ExpiresAt: expiresAt, Counter: c}
	default:
		return // the local value is a newer reset
	}
	e.Value = e.Counter.value()
	s.data[key] = e
}

// catchUpState returns this node's full state as gossip items: every live
// entry and every tombstone. Entries are immutable, so this only copies
// pointers under the read lock.
//
// shortcut: the full state is pushed on every (re)connect; switch to a
// digest exchange (send only what the peer lacks) once state reaches the
// hundreds of thousands of keys.
func (s *Store) catchUpState() []gossipMsg {
	s.mu.RLock()
	defer s.mu.RUnlock()
	items := make([]gossipMsg, 0, len(s.data)+len(s.tombs))
	for k, e := range s.data {
		if e.expired() {
			continue
		}
		if e.Counter != nil {
			items = append(items, gossipMsg{Type: "counter", Key: k, ExpiresAt: e.ExpiresAt, Clock: e.Clock, Counter: e.Counter})
		} else {
			items = append(items, gossipMsg{Type: "set", Key: k, Value: e.Value, ExpiresAt: e.ExpiresAt, Clock: e.Clock})
		}
	}
	for k, t := range s.tombs {
		items = append(items, gossipMsg{Type: "delete", Key: k, Clock: t.clock, ExpiresAt: t.until})
	}
	return items
}

// syncCounter sends a counter's full state (it is small: one slot per node).
func (s *Store) syncCounter(key string, e *entry) {
	if s.gossip != nil {
		s.gossip.broadcastCounter(key, e)
	} else if s.redis != nil {
		s.redis.broadcastCounter(key, e)
	}
}

// syncSet sends a set delta to all peers.
func (s *Store) syncSet(key string, e *entry) {
	if s.gossip != nil {
		s.gossip.broadcastSet(key, e)
	} else if s.redis != nil {
		s.redis.broadcastSet(key, e)
	}
}

// syncDelete sends a delete delta (with its clock) to all peers.
func (s *Store) syncDelete(key string, clock ClockValue) {
	if s.gossip != nil {
		s.gossip.broadcastDelete(key, clock)
	} else if s.redis != nil {
		s.redis.broadcastDelete(key, clock)
	}
}

// syncPublish sends a pub/sub event to all peers.
func (s *Store) syncPublish(topic string, payload any) {
	if s.gossip != nil {
		s.gossip.broadcastPublish(topic, payload)
	} else if s.redis != nil {
		s.redis.broadcastPublish(topic, payload)
	}
}

// ─────────────────────────── snapshot ─────────────────────────────

// snapshotData is the serialized form of the in-memory store. Clocks and
// counter state are kept so a restarted cluster node's new writes still win
// over its old ones on peers, and a reloaded counter merges instead of being
// counted twice. Older snapshots (without them) still load.
type snapshotData struct {
	Entries map[string]snapshotEntry
	Clock   map[string]uint64 // this node's vector clock
	SavedAt time.Time
}

type snapshotEntry struct {
	Value     any
	ExpiresAt time.Time
	Clock     ClockValue
	Counter   *counter
}

func init() {
	// Register common types for gob encoding
	// Register common types for gob encoding: values of any other concrete
	// type can't cross the gossip link (or a snapshot) until the app calls
	// gob.Register for it.
	gob.Register(map[string]any{})
	gob.Register([]any{})
	gob.Register(int64(0))
	gob.Register(float64(0))
	gob.Register(bool(false))
	gob.Register("")
	gob.Register(int(0))
	gob.Register([]string{})
	gob.Register(map[string]string{})
	gob.Register(time.Time{})
}

func (s *Store) saveSnapshot() error {
	dir := filepath.Dir(s.opts.SnapshotPath)
	_ = os.MkdirAll(dir, 0755)

	f, err := os.Create(s.opts.SnapshotPath)
	if err != nil {
		return fmt.Errorf("memory: snapshot save: %w", err)
	}
	defer f.Close()

	s.mu.RLock()
	now := time.Now()
	snap := snapshotData{Entries: make(map[string]snapshotEntry, len(s.data)), Clock: s.clock.state(), SavedAt: now}
	for k, e := range s.data {
		if !e.ExpiresAt.IsZero() && now.After(e.ExpiresAt) {
			continue
		}
		snap.Entries[k] = snapshotEntry{Value: e.Value, ExpiresAt: e.ExpiresAt, Clock: e.Clock, Counter: e.Counter}
	}
	s.mu.RUnlock()

	return gob.NewEncoder(f).Encode(snap)
}

func (s *Store) loadSnapshot() error {
	f, err := os.Open(s.opts.SnapshotPath)
	if err != nil {
		return nil // snapshot doesn't exist yet — that's fine
	}
	defer f.Close()

	var snap snapshotData
	if err := gob.NewDecoder(f).Decode(&snap); err != nil {
		return fmt.Errorf("memory: snapshot load: %w", err)
	}

	// A clustered node that was gone longer than tombstones live could
	// re-push keys the cluster deleted meanwhile: start empty and catch up.
	clustered := s.opts.BindAddr != "" || s.opts.RedisURL != ""
	if clustered && !snap.SavedAt.IsZero() && time.Since(snap.SavedAt) > s.tombstoneTTL {
		slog.Warn("memory: snapshot older than the tombstone window, not loading it; peers will catch this node up",
			"saved_at", snap.SavedAt, "path", s.opts.SnapshotPath)
		return nil
	}
	s.clock.restore(snap.Clock)
	now := time.Now()
	s.mu.Lock()
	for k, se := range snap.Entries {
		if !se.ExpiresAt.IsZero() && now.After(se.ExpiresAt) {
			continue // skip expired entries
		}
		e := &entry{Value: se.Value, ExpiresAt: se.ExpiresAt, Clock: se.Clock, Counter: se.Counter}
		if e.Counter != nil {
			e.Value = e.Counter.value()
		}
		s.data[k] = e
	}
	s.mu.Unlock()
	return nil
}

// generateNodeID creates a random node identifier.
func generateNodeID() string {
	b := make([]byte, 8)
	_, _ = randReader.Read(b)
	return fmt.Sprintf("node-%x", b)
}

package memory

import (
	"bytes"
	"encoding/gob"
	"slices"
	"sort"
	"sync"
	"time"
)

// The coordination state machine: keys written only through the consensus
// log (Lock, CompareAndSwapCtx, CDelete), separate from the gossip KV so the
// two consistency models never mix on one key.
//
// apply is a pure function of the log (no clocks, no randomness), so every
// node reaches the same state. Time enters only through expire commands,
// which the leader proposes when its own local deadline for a key passes;
// expiry is therefore itself a log entry, and all nodes agree on when a lock
// became free. A new leader starts deadlines from its own apply times, which
// are never earlier than the old leader's: leases can run long, never short.

const (
	opCAS uint8 = iota + 1
	opLock
	opRenew
	opUnlock
	opExpire
	opDelete
	// Queue commands (the Oni Memory queue driver). Key is the queue name.
	opQPush
	opQPop
	opQAck
	opQRelease
	opQDead
	opQReap // the leader's: a reservation's visibility timeout passed
)

// maxDeadLetters caps each queue's dead-letter list (oldest dropped).
const maxDeadLetters = 10000

type coordCmd struct {
	Op     uint8
	Key    string
	Value  any
	TTL    time.Duration
	Holder string // lock/renew/unlock: the lease holder
	Token  uint64 // renew/unlock: the lease's fencing token; expire: the arming it ends
	Expect uint64 // cas: required current version (0 = key must be absent)

	// Queue commands.
	ID       string        // job ID
	Data     []byte        // job payload (opaque)
	Attempts int           // release: the attempt count to store
	At       time.Time     // push/release: available-at; pop: the proposer's now
	Vis      time.Duration // pop: visibility timeout of the reservation
}

type coordResult struct {
	OK      bool
	Version uint64 // the key's version after (or, on failure, at) the command
	Holder  string // lock: who holds it when refused
	Item    *qItem // pop: the reserved job
}

// qItem is one job in a queue. Token is the log index of the Pop that
// reserved it: only that reservation can Ack, Release or Dead it.
type qItem struct {
	ID       string
	Data     []byte
	Attempts int
	At       time.Time // available-at
	Seq      uint64    // log index of its push/release: FIFO among equal At
	Token    uint64
	Vis      time.Duration
}

type qState struct {
	Ready    []qItem // sorted by (At, Seq)
	Inflight map[string]qItem
	Dead     []qItem
}

type coordEntry struct {
	Value   any
	Version uint64 // log index of the last write; for a lock, its fencing token
	Armed   uint64 // log index of the last (re)arming of the TTL
	TTL     time.Duration
	Holder  string // non-empty for a lock
}

type deadline struct {
	at    time.Time
	armed uint64
}

type coordSM struct {
	mu   sync.RWMutex
	data map[string]coordEntry
	// due holds each TTL key's local deadline (monotonic time of apply +
	// TTL). Local, never replicated: only the leader acts on it.
	due    map[string]deadline
	queues map[string]*qState
	qdue   map[[2]string]deadline // (queue, job ID) -> reservation deadline
}

func newCoordSM() *coordSM {
	return &coordSM{data: map[string]coordEntry{}, due: map[string]deadline{},
		queues: map[string]*qState{}, qdue: map[[2]string]deadline{}}
}

func (sm *coordSM) queue(name string) *qState {
	q := sm.queues[name]
	if q == nil {
		q = &qState{Inflight: map[string]qItem{}}
		sm.queues[name] = q
	}
	return q
}

// insertReady keeps Ready sorted by (At, Seq).
func (q *qState) insertReady(it qItem) {
	i := sort.Search(len(q.Ready), func(i int) bool {
		r := q.Ready[i]
		return r.At.After(it.At) || (r.At.Equal(it.At) && r.Seq > it.Seq)
	})
	q.Ready = slices.Insert(q.Ready, i, it)
}

func (q *qState) has(id string) bool {
	if _, ok := q.Inflight[id]; ok {
		return true
	}
	return slices.ContainsFunc(q.Ready, func(it qItem) bool { return it.ID == id })
}

// applyQueue runs a queue command. Caller holds sm.mu.
func (sm *coordSM) applyQueue(index uint64, c coordCmd) coordResult {
	q := sm.queue(c.Key)
	key := [2]string{c.Key, c.ID}
	switch c.Op {
	case opQPush:
		if q.has(c.ID) {
			return coordResult{} // already queued: a retried push is a no-op
		}
		q.insertReady(qItem{ID: c.ID, Data: c.Data, At: c.At, Seq: index})
		return coordResult{OK: true}
	case opQPop:
		// Readiness uses the proposer's clock carried in the command, so
		// every node picks the same job.
		if len(q.Ready) == 0 || q.Ready[0].At.After(c.At) {
			return coordResult{}
		}
		it := q.Ready[0]
		q.Ready = slices.Delete(q.Ready, 0, 1)
		it.Attempts++ // counted here: survives a worker crash
		it.Token, it.Vis = index, c.Vis
		q.Inflight[it.ID] = it
		// Keyed by the chosen job: a pop command carries no ID.
		sm.qdue[[2]string{c.Key, it.ID}] = deadline{at: time.Now().Add(c.Vis), armed: index}
		cp := it
		return coordResult{OK: true, Item: &cp}
	}
	it, held := q.Inflight[c.ID]
	if !held || it.Token != c.Token {
		return coordResult{} // not this reservation's to settle (it timed out and moved on)
	}
	delete(q.Inflight, c.ID)
	delete(sm.qdue, key)
	switch c.Op {
	case opQRelease:
		it.Data, it.Attempts, it.At, it.Seq, it.Token = c.Data, c.Attempts, c.At, index, 0
		q.insertReady(it)
	case opQDead:
		it.Data, it.Token = c.Data, 0
		q.Dead = append(q.Dead, it)
		if len(q.Dead) > maxDeadLetters {
			q.Dead = slices.Delete(q.Dead, 0, len(q.Dead)-maxDeadLetters)
		}
	case opQReap:
		it.At, it.Seq, it.Token = time.Time{}, index, 0 // ready now, attempts kept
		q.insertReady(it)
	}
	return coordResult{OK: true}
}

func encodeCmd(c coordCmd) ([]byte, error) {
	var b bytes.Buffer
	err := gob.NewEncoder(&b).Encode(c)
	return b.Bytes(), err
}

// apply runs one committed command. index is its log position.
func (sm *coordSM) apply(index uint64, data []byte) any {
	var c coordCmd
	if err := gob.NewDecoder(bytes.NewReader(data)).Decode(&c); err != nil {
		return coordResult{} // undecodable (a type not gob-registered on this node): no-op everywhere alike
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if c.Op >= opQPush {
		return sm.applyQueue(index, c)
	}
	e, exists := sm.data[c.Key]
	switch c.Op {
	case opCAS:
		// A held lock is never overwritten by CAS, even with its version.
		if e.Version != c.Expect || e.Holder != "" {
			return coordResult{Version: e.Version, Holder: e.Holder}
		}
		sm.set(c.Key, coordEntry{Value: c.Value, Version: index, Armed: index, TTL: c.TTL})
		return coordResult{OK: true, Version: index}
	case opLock:
		if exists {
			return coordResult{Version: e.Version, Holder: e.Holder}
		}
		sm.set(c.Key, coordEntry{Version: index, Armed: index, TTL: c.TTL, Holder: c.Holder})
		return coordResult{OK: true, Version: index}
	case opRenew:
		if !exists || e.Holder != c.Holder || e.Version != c.Token {
			return coordResult{Version: e.Version}
		}
		e.TTL, e.Armed = c.TTL, index // the token (Version) stays: same lease
		sm.set(c.Key, e)
		return coordResult{OK: true, Version: e.Version}
	case opUnlock:
		if !exists || e.Holder != c.Holder || e.Version != c.Token {
			return coordResult{Version: e.Version}
		}
		sm.remove(c.Key)
		return coordResult{OK: true}
	case opExpire:
		// Only the arming it was proposed for: a renew in between wins.
		if exists && e.Armed == c.Token {
			sm.remove(c.Key)
			return coordResult{OK: true}
		}
		return coordResult{}
	case opDelete:
		sm.remove(c.Key)
		return coordResult{OK: exists}
	}
	return coordResult{}
}

func (sm *coordSM) set(key string, e coordEntry) {
	sm.data[key] = e
	if e.TTL > 0 {
		sm.due[key] = deadline{at: time.Now().Add(e.TTL), armed: e.Armed}
	} else {
		delete(sm.due, key)
	}
}

func (sm *coordSM) remove(key string) {
	delete(sm.data, key)
	delete(sm.due, key)
}

// expired returns expire commands for keys whose local deadline has passed.
func (sm *coordSM) expired(now time.Time) []coordCmd {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	var out []coordCmd
	for k, d := range sm.due {
		if now.After(d.at) {
			out = append(out, coordCmd{Op: opExpire, Key: k, Token: d.armed})
		}
	}
	for k, d := range sm.qdue {
		if now.After(d.at) {
			out = append(out, coordCmd{Op: opQReap, Key: k[0], ID: k[1], Token: d.armed})
		}
	}
	return out
}

func (sm *coordSM) get(key string) (coordEntry, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	e, ok := sm.data[key]
	return e, ok
}

type coordSnapshot struct {
	Data   map[string]coordEntry
	Queues map[string]*qState
}

func (sm *coordSM) snapshot() []byte {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	var b bytes.Buffer
	_ = gob.NewEncoder(&b).Encode(coordSnapshot{Data: sm.data, Queues: sm.queues})
	return b.Bytes()
}

// restore replaces the state from a snapshot. Every TTL and reservation
// restarts in full from now: it can only run long, never short.
func (sm *coordSM) restore(data []byte) {
	var snap coordSnapshot
	if len(data) > 0 {
		_ = gob.NewDecoder(bytes.NewReader(data)).Decode(&snap)
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.data, sm.due = map[string]coordEntry{}, map[string]deadline{}
	sm.queues, sm.qdue = map[string]*qState{}, map[[2]string]deadline{}
	for k, e := range snap.Data {
		sm.set(k, e)
	}
	now := time.Now()
	for name, q := range snap.Queues {
		if q.Inflight == nil {
			q.Inflight = map[string]qItem{}
		}
		sm.queues[name] = q
		for id, it := range q.Inflight {
			sm.qdue[[2]string{name, id}] = deadline{at: now.Add(it.Vis), armed: it.Token}
		}
	}
}

// queueReady reports from local state whether name has a job available at
// now: a cheap check before paying for a consensus Pop. Local state can lag
// by the replication delay, which only delays a job by one poll.
func (sm *coordSM) queueReady(name string, now time.Time) bool {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	q := sm.queues[name]
	return q != nil && len(q.Ready) > 0 && !q.Ready[0].At.After(now)
}

// deadLetters returns a copy of name's dead-letter list, oldest first.
func (sm *coordSM) deadLetters(name string) []qItem {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if q := sm.queues[name]; q != nil {
		return slices.Clone(q.Dead)
	}
	return nil
}

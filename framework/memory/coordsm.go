package memory

import (
	"bytes"
	"encoding/gob"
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
)

type coordCmd struct {
	Op     uint8
	Key    string
	Value  any
	TTL    time.Duration
	Holder string // lock/renew/unlock: the lease holder
	Token  uint64 // renew/unlock: the lease's fencing token; expire: the arming it ends
	Expect uint64 // cas: required current version (0 = key must be absent)
}

type coordResult struct {
	OK      bool
	Version uint64 // the key's version after (or, on failure, at) the command
	Holder  string // lock: who holds it when refused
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
	due map[string]deadline
}

func newCoordSM() *coordSM {
	return &coordSM{data: map[string]coordEntry{}, due: map[string]deadline{}}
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
	return out
}

func (sm *coordSM) get(key string) (coordEntry, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	e, ok := sm.data[key]
	return e, ok
}

func (sm *coordSM) snapshot() []byte {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	var b bytes.Buffer
	_ = gob.NewEncoder(&b).Encode(sm.data)
	return b.Bytes()
}

// restore replaces the state from a snapshot. Every TTL restarts in full from
// now: a restored lease can only run long, never short.
func (sm *coordSM) restore(data []byte) {
	m := map[string]coordEntry{}
	if len(data) > 0 {
		_ = gob.NewDecoder(bytes.NewReader(data)).Decode(&m)
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.data, sm.due = map[string]coordEntry{}, map[string]deadline{}
	for k, e := range m {
		sm.set(k, e)
	}
}

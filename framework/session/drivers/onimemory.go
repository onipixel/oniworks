package drivers

import (
	"context"
	"time"

	"github.com/onipixel/oniworks/framework/memory"
	"github.com/onipixel/oniworks/framework/session"
)

// oniMemoryPrefix namespaces session keys inside the shared Oni Memory store.
const oniMemoryPrefix = "oni:session:"

// OniMemory is a session store on Oni Memory. On one node it behaves like
// MemoryStore; when the memory store is clustered (gossip), every session is
// replicated to every node, so any node can serve any request and no sticky
// load balancer is needed.
//
// Replication is asynchronous: a request that reaches another node before a
// session write has crossed the link (sub-millisecond on a LAN) still sees the
// previous state. Values must be types the memory store can encode: strings,
// numbers, bools, time.Time, []string, map[string]string, and nested
// map[string]any / []any of those (gob.Register anything else).
type OniMemory struct{ mem *memory.Store }

var _ session.Store = (*OniMemory)(nil)

// NewOniMemory returns a session store backed by mem.
func NewOniMemory(mem *memory.Store) *OniMemory { return &OniMemory{mem: mem} }

func (o *OniMemory) Get(_ context.Context, id string) (map[string]any, error) {
	v, ok := o.mem.Get(oniMemoryPrefix + id)
	data, isMap := v.(map[string]any)
	if !ok || !isMap {
		return nil, session.ErrNotFound
	}
	// The memory store hands out the stored map itself: copy it so concurrent
	// requests on one session never share (and race on) the same map.
	return deepCopyMap(data), nil
}

func (o *OniMemory) Set(_ context.Context, id string, data map[string]any, ttl time.Duration) error {
	if ttl <= 0 {
		ttl = 2 * time.Hour
	}
	o.mem.Set(oniMemoryPrefix+id, deepCopyMap(data), ttl)
	return nil
}

func (o *OniMemory) Delete(_ context.Context, id string) error {
	o.mem.Delete(oniMemoryPrefix + id)
	return nil
}

// Regenerate moves the session to a fresh ID, keeping its remaining lifetime.
// The new key is written before the old one is deleted, so a failure in
// between never loses the session.
func (o *OniMemory) Regenerate(ctx context.Context, oldID string) (string, error) {
	newID, err := generateSessionID()
	if err != nil {
		return "", err
	}
	if data, err := o.Get(ctx, oldID); err == nil {
		if ttl, ok := o.mem.TTL(oniMemoryPrefix + oldID); ok { // 0 = no expiry
			o.mem.Set(oniMemoryPrefix+newID, data, ttl)
		}
	}
	o.mem.Delete(oniMemoryPrefix + oldID)
	return newID, nil
}

package memory

import "time"

// counter is the replicated state of an Incr/Decr key: a PN-counter CRDT.
// Each node only ever raises its own slot's P (increments) or N (decrements),
// so merging two copies takes the per-node max, and the value
// Base + ΣP − ΣN converges to the true sum on every node regardless of
// delivery order, duplication, or which node saw which update first.
//
// Base is the integer value of the Set the counter started from (0 for a key
// created by Incr). Every node that converts the same Set agrees on it, because
// the counter's epoch (entry.Clock) is that Set's clock.
//
// Slots is a slice, not a map: a cluster has a handful of nodes, and copying a
// few slots is cheaper than cloning a map on every Incr. Values are immutable:
// add and merge return new counters, because Get reads entries outside the
// store lock.
type counter struct {
	Base  int64
	Slots []counterSlot
}

type counterSlot struct {
	Node string
	P, N uint64
}

func (c *counter) value() int64 {
	v := c.Base
	for _, sl := range c.Slots {
		v += int64(sl.P) - int64(sl.N)
	}
	return v
}

// add returns a copy of c with n added to node's own slot.
func (c *counter) add(node string, n int64) *counter {
	out := &counter{Base: c.Base, Slots: make([]counterSlot, len(c.Slots), len(c.Slots)+1)}
	copy(out.Slots, c.Slots)
	i := slotIndex(out.Slots, node)
	if i < 0 {
		out.Slots = append(out.Slots, counterSlot{Node: node})
		i = len(out.Slots) - 1
	}
	if n >= 0 {
		out.Slots[i].P += uint64(n)
	} else {
		out.Slots[i].N += uint64(-n)
	}
	return out
}

// merge returns the join of c and o: the per-node max of every slot.
func (c *counter) merge(o *counter) *counter {
	out := &counter{Base: c.Base, Slots: append([]counterSlot(nil), c.Slots...)}
	for _, sl := range o.Slots {
		i := slotIndex(out.Slots, sl.Node)
		if i < 0 {
			out.Slots = append(out.Slots, sl)
			continue
		}
		out.Slots[i].P = max(out.Slots[i].P, sl.P)
		out.Slots[i].N = max(out.Slots[i].N, sl.N)
	}
	return out
}

func slotIndex(slots []counterSlot, node string) int {
	for i := range slots {
		if slots[i].Node == node {
			return i
		}
	}
	return -1
}

// sameClock reports whether a and b identify the same write (the same epoch).
func sameClock(a, b ClockValue) bool { return a.NodeID == b.NodeID && a.TS == b.TS }

// laterExpiry merges two counter TTLs: zero means "no TTL set", and a set TTL
// wins over none, so a TTL can be extended cluster-wide but not removed.
func laterExpiry(a, b time.Time) time.Time {
	if a.IsZero() || b.After(a) {
		return b
	}
	return a
}

func toInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	}
	return 0
}

package realtime

import (
	"testing"
	"time"
)

// TestEventBufferEvictsIdleRings verifies rings untouched beyond idleTTL are
// evicted (the unbounded-memory regression with per-user channels).
func TestEventBufferEvictsIdleRings(t *testing.T) {
	eb := NewEventBuffer(8, time.Minute)
	eb.idleTTL = 50 * time.Millisecond

	eb.Push("user.1", ev("1"))
	eb.Push("user.2", ev("2"))
	if got := eb.channelCount(); got != 2 {
		t.Fatalf("channelCount = %d, want 2", got)
	}

	// Within the TTL nothing is evicted.
	if n := eb.evictIdle(time.Now()); n != 0 {
		t.Fatalf("evicted %d rings before the TTL elapsed", n)
	}

	// Past the TTL both rings go (deterministic: pass a future "now").
	if n := eb.evictIdle(time.Now().Add(100 * time.Millisecond)); n != 2 {
		t.Fatalf("evicted %d rings, want 2", n)
	}
	if got := eb.channelCount(); got != 0 {
		t.Fatalf("channelCount after eviction = %d, want 0", got)
	}
	if got := eb.Since("user.1", ""); got != nil {
		t.Fatalf("evicted channel still returned events: %v", ids(got))
	}
}

// TestEventBufferTouchKeepsRingAlive verifies both pushes and resume reads
// count as activity and defer eviction.
func TestEventBufferTouchKeepsRingAlive(t *testing.T) {
	eb := NewEventBuffer(8, time.Minute)
	eb.idleTTL = 50 * time.Millisecond

	eb.Push("chat", ev("1"))

	// A resume read re-touches the ring.
	_ = eb.Since("chat", "")
	if n := eb.evictIdle(time.Now().Add(40 * time.Millisecond)); n != 0 {
		t.Fatalf("recently read ring was evicted (%d)", n)
	}

	// A push re-touches too.
	eb.Push("chat", ev("2"))
	if n := eb.evictIdle(time.Now().Add(40 * time.Millisecond)); n != 0 {
		t.Fatalf("recently pushed ring was evicted (%d)", n)
	}

	// Once truly idle, it goes.
	if n := eb.evictIdle(time.Now().Add(200 * time.Millisecond)); n != 1 {
		t.Fatalf("idle ring not evicted (%d)", n)
	}
}

// TestEventBufferJanitorEvicts runs the real janitor goroutine end-to-end and
// verifies it evicts an idle ring, then stops when told to.
func TestEventBufferJanitorEvicts(t *testing.T) {
	eb := NewEventBuffer(8, time.Minute)
	eb.idleTTL = 20 * time.Millisecond

	stop := make(chan struct{})
	defer close(stop)
	go eb.janitor(stop, 10*time.Millisecond)

	eb.Push("chat", ev("1"))

	deadline := time.Now().Add(2 * time.Second)
	for eb.channelCount() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("janitor did not evict the idle ring (channels=%d)", eb.channelCount())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestJanitorInterval pins the sweep-interval clamping.
func TestJanitorInterval(t *testing.T) {
	cases := []struct {
		ttl  time.Duration
		want time.Duration
	}{
		{10 * time.Minute, time.Minute},        // clamped to max
		{2 * time.Second, time.Second},         // clamped to min
		{40 * time.Second, 10 * time.Second},   // ttl/4
		{0, time.Second},                       // degenerate
	}
	for _, c := range cases {
		if got := janitorInterval(c.ttl); got != c.want {
			t.Errorf("janitorInterval(%v) = %v, want %v", c.ttl, got, c.want)
		}
	}
}

package realtime

import (
	"fmt"
	"log/slog"
	"testing"
	"time"
)

// indexHas reports whether the hub's broadcast index maps channel → c.
func indexHas(h *Hub, channel string, c *Conn) bool {
	h.chanMu.RLock()
	defer h.chanMu.RUnlock()
	_, ok := h.chanSubs[channel][c]
	return ok
}

// indexChannels returns the number of channels present in the broadcast index.
func indexChannels(h *Hub) int {
	h.chanMu.RLock()
	defer h.chanMu.RUnlock()
	return len(h.chanSubs)
}

// TestBroadcastIndexSubscribeUnsubscribe verifies the channel→conns index is
// maintained on subscribe and unsubscribe, and that a channel entry is removed
// entirely once its last subscriber leaves.
func TestBroadcastIndexSubscribeUnsubscribe(t *testing.T) {
	h := New(Options{})
	defer h.Shutdown()

	c := newConn(nil, h, 0)
	h.register(c)

	c.Subscribe("chat.a")
	if !indexHas(h, "chat.a", c) {
		t.Fatal("subscribe did not add the conn to the broadcast index")
	}
	if !c.IsSubscribed("chat.a") {
		t.Fatal("conn subs map not updated")
	}

	// Subscribing twice must not break anything.
	c.Subscribe("chat.a")
	if !indexHas(h, "chat.a", c) {
		t.Fatal("double subscribe broke the index")
	}

	c.Unsubscribe("chat.a")
	if indexHas(h, "chat.a", c) {
		t.Fatal("unsubscribe did not remove the conn from the index")
	}
	if indexChannels(h) != 0 {
		t.Fatalf("empty channel entry should be dropped from the index, %d remain", indexChannels(h))
	}
}

// TestBroadcastIndexConnCloseRemoves verifies a closing connection is removed
// from every index entry, and a racing late Subscribe cannot re-insert it.
func TestBroadcastIndexConnCloseRemoves(t *testing.T) {
	h := New(Options{})
	defer h.Shutdown()

	c := newConn(nil, h, 0)
	h.register(c)
	c.Subscribe("chat.a")
	c.Subscribe("chat.b")
	if indexChannels(h) != 2 {
		t.Fatalf("expected 2 indexed channels, got %d", indexChannels(h))
	}

	h.unregister(c)
	if indexChannels(h) != 0 {
		t.Fatalf("conn close should clear its index entries, %d remain", indexChannels(h))
	}

	// A Subscribe arriving after unregister (detached conn) must not resurrect
	// an index entry pointing at a dead connection.
	c.Subscribe("chat.c")
	if indexHas(h, "chat.c", c) {
		t.Fatal("detached conn re-inserted itself into the broadcast index")
	}
}

// TestPushToChannelOnlySubscribers verifies delivery goes only to subscribers.
func TestPushToChannelOnlySubscribers(t *testing.T) {
	h := New(Options{})
	defer h.Shutdown()

	sub := newConn(nil, h, 0)
	other := newConn(nil, h, 0)
	h.register(sub)
	h.register(other)
	sub.Subscribe("room.1")
	other.Subscribe("room.2")

	e := &Event{ID: "e1", Type: "msg", Channel: "room.1", Ts: time.Now().Unix()}
	h.pushToChannel("room.1", e)

	select {
	case <-sub.send:
	default:
		t.Fatal("subscriber did not receive the pushed event")
	}
	select {
	case <-other.send:
		t.Fatal("non-subscriber received an event")
	default:
	}

	// RoomSize local fallback (no presence manager) uses the index too.
	if got := h.RoomSize("room.1"); got != 1 {
		t.Fatalf("RoomSize = %d, want 1", got)
	}
}

// TestSlowConsumerIsClosed verifies a full send buffer closes the connection
// (so the client reconnects and resumes) instead of silently dropping events.
func TestSlowConsumerIsClosed(t *testing.T) {
	h := New(Options{})
	defer h.Shutdown()
	c := newConn(nil, h, 0)
	h.register(c)
	c.Subscribe("room.1")

	e := &Event{ID: "e1", Type: "msg", Channel: "room.1", Ts: time.Now().Unix()}
	for i := 0; i < sendBufSize; i++ {
		h.pushToChannel("room.1", e)
	}
	if c.ctx.Err() != nil {
		t.Fatal("conn closed before its buffer overflowed")
	}
	h.pushToChannel("room.1", e)
	if c.ctx.Err() == nil {
		t.Fatal("slow consumer was not closed on overflow")
	}
}

// ─────────────────────────── Benchmark ────────────────────────────

// benchmarkBroadcast measures pushToChannel with a fixed subscriber count and
// a varying number of non-subscriber connections. With the broadcast index the
// cost must be independent of the non-subscriber count (previously it scanned
// every connection on the node per event).
func benchmarkBroadcast(b *testing.B, nonSubscribers int) {
	// Silence the "send buffer full" warning: at benchmark speed the drain
	// goroutines can't always keep up, and logging each drop would dominate
	// (and distort) the measurement.
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	b.Cleanup(func() { slog.SetDefault(prev) })

	h := New(Options{})
	defer h.Shutdown()

	done := make(chan struct{})
	defer close(done)

	const subscribers = 8
	for i := 0; i < subscribers; i++ {
		c := newConn(nil, h, 0)
		h.register(c)
		c.Subscribe("bench.hot")
		go func(ch chan []byte) { // drain so send buffers never fill
			for {
				select {
				case <-done:
					return
				case <-ch:
				}
			}
		}(c.send)
	}
	for i := 0; i < nonSubscribers; i++ {
		c := newConn(nil, h, 0)
		h.register(c)
		c.Subscribe(fmt.Sprintf("bench.cold.%d", i))
	}

	e := &Event{ID: "bench", Type: "msg", Channel: "bench.hot", Ts: time.Now().Unix()}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		h.pushToChannel("bench.hot", e)
	}
}

func BenchmarkBroadcast_0_NonSubscribers(b *testing.B)     { benchmarkBroadcast(b, 0) }
func BenchmarkBroadcast_1000_NonSubscribers(b *testing.B)  { benchmarkBroadcast(b, 1_000) }
func BenchmarkBroadcast_10000_NonSubscribers(b *testing.B) { benchmarkBroadcast(b, 10_000) }

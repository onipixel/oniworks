package memory

import (
	"bufio"
	"bytes"
	"encoding/gob"
	"log/slog"
	"net"
	"runtime"
	"strconv"
	"testing"
	"time"
)

// TestPeerConnPreservesSendOrder verifies the single-writer-per-peer design:
// messages enqueued in order arrive on the wire in the same order (the old
// goroutine-per-message broadcast gave no ordering guarantee at all).
func TestPeerConnPreservesSendOrder(t *testing.T) {
	client, serverCh := dialPair(t)
	server := <-serverCh
	defer server.Close()

	pc := newPeerConn(client, slog.Default(), nil)
	defer pc.close()

	const n = 200
	// Read concurrently so socket buffers can never stall the writer.
	type result struct {
		keys []string
		err  error
	}
	resCh := make(chan result, 1)
	go func() {
		r := bufio.NewReader(server)
		keys := make([]string, 0, n)
		for i := 0; i < n; i++ {
			_ = server.SetReadDeadline(time.Now().Add(5 * time.Second))
			frame, err := readMsgFrame(r)
			if err != nil {
				resCh <- result{keys: keys, err: err}
				return
			}
			var msg gossipMsg
			if err := gob.NewDecoder(bytes.NewReader(frame)).Decode(&msg); err != nil {
				resCh <- result{keys: keys, err: err}
				return
			}
			keys = append(keys, msg.Key)
		}
		resCh <- result{keys: keys}
	}()

	for i := 0; i < n; i++ {
		if !pc.enqueue(gossipMsg{Type: "set", Key: strconv.Itoa(i)}) {
			t.Fatalf("enqueue %d failed", i)
		}
	}

	select {
	case res := <-resCh:
		if res.err != nil {
			t.Fatalf("reading frames: %v (got %d)", res.err, len(res.keys))
		}
		for i, k := range res.keys {
			if k != strconv.Itoa(i) {
				t.Fatalf("order violated at %d: got key %q", i, k)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timeout waiting for frames")
	}
}

// TestPeerConnOverflowDropsPeer verifies a peer that stops reading is dropped
// once its bounded queue overflows, instead of accumulating goroutines or an
// unbounded backlog.
func TestPeerConnOverflowDropsPeer(t *testing.T) {
	a, b := net.Pipe() // unbuffered: with no reader on b, the first write blocks
	defer b.Close()

	pc := newPeerConn(a, slog.New(slog.DiscardHandler), nil)
	defer pc.close()

	for i := 0; i < peerQueueSize+8; i++ {
		pc.enqueue(gossipMsg{Type: "set", Key: "k"})
	}

	select {
	case <-pc.done:
		// dropped as expected
	case <-time.After(3 * time.Second):
		t.Fatal("stuck peer was not dropped on queue overflow")
	}
}

// freeLoopbackAddr reserves and returns a free 127.0.0.1 address.
func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// waitGossipLinked publishes from `from` until `to` receives, proving the
// gossip pipe from→to is up.
func waitGossipLinked(t *testing.T, from, to *Store) {
	t.Helper()
	got := make(chan struct{}, 1)
	cancel := to.Subscribe("gossip.ready", func(string, any) {
		select {
		case got <- struct{}{}:
		default:
		}
	})
	defer cancel()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		from.Publish("gossip.ready", "ping")
		select {
		case <-got:
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Fatal("gossip link did not come up in time")
}

// TestGossipShutdownNoGoroutineLeak is the shutdown regression: stopping two
// gossiping stores (one of which also retries an unreachable peer, exercising
// the done-aware reconnect sleeps) must return promptly and leave no transport
// goroutines behind — writer loops, read loops (outbound AND inbound), accept
// loops, and maintainConn retry loops all have to exit.
func TestGossipShutdownNoGoroutineLeak(t *testing.T) {
	before := runtime.NumGoroutine()

	addr1 := freeLoopbackAddr(t)
	addr2 := freeLoopbackAddr(t)
	bogus := freeLoopbackAddr(t) // nothing listening: exercises the retry path

	s1 := New(Options{NodeID: "leak-n1", BindAddr: addr1, GossipSecret: "s", Peers: []string{bogus}})
	s2 := New(Options{NodeID: "leak-n2", BindAddr: addr2, GossipSecret: "s", Peers: []string{addr1}})

	waitGossipLinked(t, s2, s1)
	s2.Set("leak-key", "v", 0) // push a delta through the writer path

	start := time.Now()
	_ = s1.Shutdown()
	_ = s2.Shutdown()
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("shutdown stalled: took %v", took)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= before+2 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("goroutine leak after shutdown: before=%d after=%d", before, runtime.NumGoroutine())
}

// TestGossipDeltaOrderAcrossStores drives real sets through two linked stores
// and verifies the receiving side applies them in send order (single writer,
// single reader — later sets always land last).
func TestGossipDeltaOrderAcrossStores(t *testing.T) {
	addr1 := freeLoopbackAddr(t)
	addr2 := freeLoopbackAddr(t)

	s1 := New(Options{NodeID: "ord-n1", BindAddr: addr1, GossipSecret: "s"})
	defer s1.Shutdown()
	s2 := New(Options{NodeID: "ord-n2", BindAddr: addr2, GossipSecret: "s", Peers: []string{addr1}})
	defer s2.Shutdown()

	waitGossipLinked(t, s2, s1)

	const n = 100
	for i := 0; i <= n; i++ {
		s2.Set("ordered", int64(i), 0)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if v, ok := s1.GetInt64("ordered"); ok && v == n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	v, _ := s1.Get("ordered")
	t.Fatalf("final value on receiver = %v, want %d (ordering or delivery broken)", v, n)
}

// TestExpireReplicatesAcrossStores: a TTL refresh on the origin must reach
// peers, or their copy expires on the original TTL (presence vanished remotely).
func TestExpireReplicatesAcrossStores(t *testing.T) {
	addr1 := freeLoopbackAddr(t)
	addr2 := freeLoopbackAddr(t)

	s1 := New(Options{NodeID: "exp-n1", BindAddr: addr1, GossipSecret: "s"})
	defer s1.Shutdown()
	s2 := New(Options{NodeID: "exp-n2", BindAddr: addr2, GossipSecret: "s", Peers: []string{addr1}})
	defer s2.Shutdown()

	waitGossipLinked(t, s2, s1)
	s2.Set("presence", "v", time.Minute)
	s2.Expire("presence", time.Hour)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s1.mu.RLock()
		e, ok := s1.data["presence"]
		s1.mu.RUnlock()
		if ok && time.Until(e.ExpiresAt) > 30*time.Minute {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("peer never received the refreshed TTL")
}

package realtime_test

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/onipixel/oniworks/framework/memory"
	"github.com/onipixel/oniworks/framework/realtime"
)

// freeLoopbackAddr reserves and returns a free 127.0.0.1 address for gossip.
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

// waitStoresLinked publishes from `from` until `to` receives, proving the
// gossip pipe from→to is up before the test proceeds.
func waitStoresLinked(t *testing.T, from, to *memory.Store) {
	t.Helper()
	got := make(chan struct{}, 1)
	cancel := to.Subscribe("link.ready", func(string, any) {
		select {
		case got <- struct{}{}:
		default:
		}
	})
	defer cancel()

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		from.Publish("link.ready", "ping")
		select {
		case <-got:
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Fatal("gossip link did not come up in time")
}

// assertNoMoreEvents fails if another frame arrives on conn within wait.
// The connection is unusable afterwards (read deadline tripped) — call last.
func assertNoMoreEvents(t *testing.T, conn *websocket.Conn, wait time.Duration) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(wait))
	_, msg, err := conn.ReadMessage()
	if err == nil {
		t.Fatalf("unexpected extra event (duplicate delivery?): %s", msg)
	}
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("expected read timeout while asserting no more events, got: %v", err)
	}
}

// subscribeChannel performs an oni:subscribe on conn and waits for the ack.
func subscribeChannel(t *testing.T, conn *websocket.Conn, channel string) {
	t.Helper()
	sendEvent(t, conn, &realtime.Event{Type: realtime.EventTypeSubscribe, Channel: channel})
	if e := readEvent(t, conn, 3*time.Second); e.Type != realtime.EventTypeAck {
		t.Fatalf("subscribe %s: expected ack, got %q", channel, e.Type)
	}
}

// TestMultiNodeBroadcastAndPresence is the end-to-end hub→store→gossip→store→hub
// test: two memory stores linked over TCP gossip on loopback, one hub per
// store, one websocket client per hub. A broadcast originating on node 2 must
// arrive exactly once at the subscriber on node 1 (and exactly once at the
// local subscriber on node 2 — no pub/sub loopback duplicate), and node 1 must
// see cross-node presence membership for chat.room1.
func TestMultiNodeBroadcastAndPresence(t *testing.T) {
	if testing.Short() {
		t.Skip("multi-node integration test (skipped in -short)")
	}

	addr1 := freeLoopbackAddr(t)
	addr2 := freeLoopbackAddr(t)

	// Node 1 comes up first with no peers; node 2 dials node 1 immediately, so
	// the link is up without waiting out any reconnect backoff. One gossip
	// direction (node2 → node1) is all this test needs: the broadcast
	// originates on node 2 and presence is asserted on node 1.
	store1 := memory.New(memory.Options{NodeID: "rt-node1", BindAddr: addr1, GossipSecret: "test-secret"})
	t.Cleanup(func() { _ = store1.Shutdown() })
	store2 := memory.New(memory.Options{
		NodeID: "rt-node2", BindAddr: addr2, Peers: []string{addr1}, GossipSecret: "test-secret",
	})
	t.Cleanup(func() { _ = store2.Shutdown() })

	waitStoresLinked(t, store2, store1)

	hub1 := realtime.New(realtime.Options{Memory: store1})
	t.Cleanup(hub1.Shutdown)
	hub1.Presence("chat.{room}")
	hub2 := realtime.New(realtime.Options{Memory: store2})
	t.Cleanup(hub2.Shutdown)
	hub2.Presence("chat.{room}")

	srv1 := httptest.NewServer(http.HandlerFunc(hub1.ServeHTTP))
	defer srv1.Close()
	srv2 := httptest.NewServer(http.HandlerFunc(hub2.ServeHTTP))
	defer srv2.Close()

	// Client A on node 1 subscribes chat.room1.
	connA := dialWS(t, srv1.URL)
	defer connA.Close()
	readEvent(t, connA, 3*time.Second) // connect ack
	subscribeChannel(t, connA, "chat.room1")

	// Client B on node 2 subscribes chat.room1 too.
	connB := dialWS(t, srv2.URL)
	defer connB.Close()
	readEvent(t, connB, 3*time.Second) // connect ack
	subscribeChannel(t, connB, "chat.room1")

	// Broadcast originates on node 2.
	if err := hub2.Broadcast("chat.room1", map[string]any{"msg": "hello-cross-node"}); err != nil {
		t.Fatalf("Broadcast: %v", err)
	}

	// Client A (remote node) receives exactly one copy.
	eA := readEvent(t, connA, 3*time.Second)
	if eA.Channel != "chat.room1" || !strings.Contains(string(eA.Payload), "hello-cross-node") {
		t.Fatalf("client A: wrong event: channel=%q payload=%s", eA.Channel, eA.Payload)
	}

	// Client B (originating node) receives exactly one copy — the hub must
	// ignore its own broadcast looping back through the store's pub/sub.
	eB := readEvent(t, connB, 3*time.Second)
	if eB.Channel != "chat.room1" || !strings.Contains(string(eB.Payload), "hello-cross-node") {
		t.Fatalf("client B: wrong event: channel=%q payload=%s", eB.Channel, eB.Payload)
	}

	// Cross-node presence: node 1 must see BOTH members of chat.room1 —
	// client A (local) and client B (replicated from node 2 via gossip).
	deadline := time.Now().Add(3 * time.Second)
	for {
		if n := len(hub1.Members("chat.room1")); n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("presence: node1 sees %d members of chat.room1, want 2", len(hub1.Members("chat.room1")))
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Exactly-once assertions last (they burn the read deadline).
	assertNoMoreEvents(t, connA, 500*time.Millisecond)
	assertNoMoreEvents(t, connB, 500*time.Millisecond)
}

// TestBroadcastWithMemoryDeliversOnce is the single-node loopback regression:
// a hub attached to a memory store publishes broadcasts to the store AND is
// itself subscribed to the broadcast topic, so without origin filtering every
// local broadcast was delivered to local subscribers twice.
func TestBroadcastWithMemoryDeliversOnce(t *testing.T) {
	store := memory.New(memory.Options{NodeID: "solo"})
	t.Cleanup(func() { _ = store.Shutdown() })
	hub := realtime.New(realtime.Options{Memory: store})
	t.Cleanup(hub.Shutdown)

	srv := httptest.NewServer(http.HandlerFunc(hub.ServeHTTP))
	defer srv.Close()

	conn := dialWS(t, srv.URL)
	defer conn.Close()
	readEvent(t, conn, 3*time.Second) // connect ack
	subscribeChannel(t, conn, "feed.x")

	if err := hub.Broadcast("feed.x", map[string]any{"n": 1}); err != nil {
		t.Fatalf("Broadcast: %v", err)
	}

	e := readEvent(t, conn, 3*time.Second)
	if e.Channel != "feed.x" {
		t.Fatalf("expected broadcast on feed.x, got %+v", e)
	}
	assertNoMoreEvents(t, conn, 500*time.Millisecond)
}

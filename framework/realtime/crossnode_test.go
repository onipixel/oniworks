package realtime

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/onipixel/oniworks/framework/memory"
)

// TestConnIDsDistinctAcrossHubs: conn IDs feed cluster-shared presence keys, so
// the first conn on two different nodes must not share an ID.
func TestConnIDsDistinctAcrossHubs(t *testing.T) {
	h1, h2 := New(Options{}), New(Options{})
	defer h1.Shutdown()
	defer h2.Shutdown()
	a, b := newConn(nil, h1, 0), newConn(nil, h2, 0)
	if a.ID() == b.ID() {
		t.Fatalf("conn IDs collide across hubs: %q", a.ID())
	}
	if !strings.HasPrefix(a.ID(), h1.id+"-") {
		t.Fatalf("conn ID %q not prefixed with hub id %q", a.ID(), h1.id)
	}
}

// TestRemoteBroadcastSurvivesJSONTransport: the Redis transport JSON-encodes
// published payloads. A broadcast must still decode on the receiving hub after
// that round trip (a []byte payload became base64 and was silently dropped).
func TestRemoteBroadcastSurvivesJSONTransport(t *testing.T) {
	mem := memory.New(memory.Options{NodeID: "json-rt"})
	defer mem.Shutdown()
	sender := New(Options{Memory: mem})
	defer sender.Shutdown()

	type msg struct {
		topic string
		wire  []byte
	}
	got := make(chan msg, 1)
	cancel := mem.Subscribe(broadcastTopicPattern, func(tp string, payload any) {
		wire, _ := json.Marshal(payload) // what the Redis transport does
		got <- msg{tp, wire}
	})
	defer cancel()

	receiver := New(Options{})
	defer receiver.Shutdown()
	c := newConn(nil, receiver, 0)
	receiver.register(c)
	c.Subscribe("room.1")

	if err := sender.Broadcast("room.1", map[string]string{"text": "hi"}); err != nil {
		t.Fatal(err)
	}
	var m msg
	select {
	case m = <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("broadcast was not published to memory")
	}
	var decoded any
	if err := json.Unmarshal(m.wire, &decoded); err != nil {
		t.Fatal(err)
	}
	receiver.handleRemoteBroadcast(m.topic, decoded)

	select {
	case b := <-c.send:
		if !strings.Contains(string(b), `"hi"`) {
			t.Fatalf("unexpected event: %s", b)
		}
	default:
		t.Fatal("remote broadcast was dropped after JSON round trip")
	}
	// Remote events must be resumable on this node too.
	if got := receiver.buffer.Since("room.1", ""); len(got) != 1 {
		t.Fatalf("remote broadcast not buffered for resume: %d events", len(got))
	}
}

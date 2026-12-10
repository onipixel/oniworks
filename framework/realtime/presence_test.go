package realtime

import (
	"testing"

	"github.com/onipixel/oniworks/framework/memory"
)

// TestToPresenceInfoFromMap is the cross-node regression: presence entries that
// arrive from another node as map[string]any (JSON) must still decode, or
// remote members are silently dropped from Members/Count.
func TestToPresenceInfoFromMap(t *testing.T) {
	// Simulate a JSON-decoded entry from a remote node.
	remote := map[string]any{
		"user_id": float64(42), // JSON numbers are float64
		"conn_id": "conn-remote",
		"meta":    map[string]any{"name": "alice"},
	}
	pi, ok := toPresenceInfo(remote)
	if !ok {
		t.Fatal("remote map entry should decode to PresenceInfo")
	}
	if pi.UserID != 42 || pi.ConnID != "conn-remote" {
		t.Fatalf("decoded fields wrong: %+v", pi)
	}
}

// TestPresenceMembersCountsLocalAndMap verifies Members counts both concrete and
// map-shaped entries living in the store.
func TestPresenceMembersCountsLocalAndMap(t *testing.T) {
	mem := memory.New(memory.Options{})
	pm := newPresenceManager(mem)

	// Local concrete entry.
	pm.Join("room.1", PresenceInfo{UserID: 1, ConnID: "local"})
	// Simulate a remote entry stored as a map (as the Redis adapter would).
	mem.Set(presenceKey("room.1", "remote"), map[string]any{
		"user_id": float64(2), "conn_id": "remote",
	}, presenceTTL)

	if got := pm.Count("room.1"); got != 2 {
		t.Fatalf("Count = %d, want 2 (local + remote)", got)
	}
}

// TestUnregisterLeavesPresence verifies a closing conn leaves every presence
// channel it joined (walks its own subs) and no one else's.
func TestUnregisterLeavesPresence(t *testing.T) {
	mem := memory.New(memory.Options{})
	defer mem.Shutdown()
	h := New(Options{Memory: mem})
	defer h.Shutdown()
	h.Presence("room.{id}")

	c1, c2 := newConn(nil, h, 1), newConn(nil, h, 2)
	h.register(c1)
	h.register(c2)
	h.updatePresence(c1, "room.1", true)
	h.updatePresence(c1, "room.2", true)
	h.updatePresence(c2, "room.1", true)

	h.unregister(c1)

	if got := h.RoomSize("room.1"); got != 1 {
		t.Fatalf("room.1 count = %d, want 1 (c2 remains)", got)
	}
	if got := h.RoomSize("room.2"); got != 0 {
		t.Fatalf("room.2 count = %d, want 0 (c1 left)", got)
	}
}

// TestValidChannelRejectsCollidingNames: names that collided under the old
// sanitizer or that glob into other channels' presence keys are rejected.
func TestValidChannelRejectsCollidingNames(t *testing.T) {
	for _, ch := range []string{"room.a b", "room.a/b", "room:1", "room.*", "", string(make([]byte, 256))} {
		if validChannel(ch) {
			t.Errorf("validChannel(%q) = true, want false", ch)
		}
	}
	for _, ch := range []string{"chat.room1", "notify.42", "a_b-c.D"} {
		if !validChannel(ch) {
			t.Errorf("validChannel(%q) = false, want true", ch)
		}
	}
	pm := newPresenceManager(memory.New(memory.Options{}))
	pm.Join("room.1", PresenceInfo{ConnID: "c1"})
	if got := pm.Members("room.*"); got != nil {
		t.Fatalf("Members with a glob leaked %v", got)
	}
}

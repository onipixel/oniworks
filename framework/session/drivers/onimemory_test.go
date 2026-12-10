package drivers_test

import (
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/onipixel/oniworks/framework/memory"
	"github.com/onipixel/oniworks/framework/session"
	"github.com/onipixel/oniworks/framework/session/drivers"
)

func newOniMemory(t *testing.T) *drivers.OniMemory {
	t.Helper()
	mem := memory.New(memory.Options{NodeID: "sess-test"})
	t.Cleanup(func() { _ = mem.Shutdown() })
	return drivers.NewOniMemory(mem)
}

func TestOniMemoryGetMissing(t *testing.T) {
	s := newOniMemory(t)
	if _, err := s.Get(context.Background(), "nope"); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
}

// TestOniMemoryGetReturnsCopy: the memory store hands out its stored map, so
// without a copy two requests on one session would share (and race on) it.
func TestOniMemoryGetReturnsCopy(t *testing.T) {
	s, ctx := newOniMemory(t), context.Background()
	_ = s.Set(ctx, "sid", map[string]any{"cart": map[string]any{"n": int64(1)}}, time.Minute)
	a, _ := s.Get(ctx, "sid")
	a["cart"].(map[string]any)["n"] = int64(99)
	b, _ := s.Get(ctx, "sid")
	if b["cart"].(map[string]any)["n"] != int64(1) {
		t.Fatal("mutating one Get's result leaked into the store")
	}
}

func TestOniMemoryRegenerateKeepsDataAndTTL(t *testing.T) {
	s, ctx := newOniMemory(t), context.Background()
	_ = s.Set(ctx, "old", map[string]any{"user": "7"}, 10*time.Minute)
	newID, err := s.Regenerate(ctx, "old")
	if err != nil || newID == "old" {
		t.Fatalf("Regenerate: %q, %v", newID, err)
	}
	if _, err := s.Get(ctx, "old"); !errors.Is(err, session.ErrNotFound) {
		t.Fatal("old session still readable after Regenerate")
	}
	data, err := s.Get(ctx, newID)
	if err != nil || data["user"] != "7" {
		t.Fatalf("new session: %v, %v", data, err)
	}
}

// TestOniMemorySessionServedByAnotherNode is the point of this driver: a user
// logs in on node A, and the next request, landing on node B, is still logged
// in — no sticky load balancer.
func TestOniMemorySessionServedByAnotherNode(t *testing.T) {
	addrA, addrB := freeAddr(t), freeAddr(t)
	memA := memory.New(memory.Options{NodeID: "sess-a", BindAddr: addrA, Peers: []string{addrB}, GossipSecret: "s"})
	t.Cleanup(func() { _ = memA.Shutdown() })
	memB := memory.New(memory.Options{NodeID: "sess-b", BindAddr: addrB, Peers: []string{addrA}, GossipSecret: "s"})
	t.Cleanup(func() { _ = memB.Shutdown() })
	mgrA := session.NewManager(drivers.NewOniMemory(memA))
	mgrB := session.NewManager(drivers.NewOniMemory(memB))
	ctx := context.Background()

	// Wait for the A→B link (catch-up makes this sufficient for later writes too).
	waitUntil(t, func() bool {
		memA.Set("link", "up", time.Minute)
		_, ok := memB.Get("link")
		return ok
	})

	// Login on A: start, rotate the ID, store the user, save.
	rec := httptest.NewRecorder()
	sess, err := mgrA.Start(ctx, httptest.NewRequest("POST", "/login", nil), rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Regenerate(ctx); err != nil {
		t.Fatal(err)
	}
	sess.Set("_auth_user_id", "42")
	if err := mgrA.Save(ctx, rec, sess); err != nil {
		t.Fatal(err)
	}
	cookies := rec.Result().Cookies()
	cookie := cookies[len(cookies)-1]
	if cookie.Value != sess.ID {
		t.Fatalf("cookie %q does not carry the rotated ID %q", cookie.Value, sess.ID)
	}

	// Next request, same cookie, served by B.
	waitUntil(t, func() bool {
		req := httptest.NewRequest("GET", "/dashboard", nil)
		req.AddCookie(cookie)
		got, err := mgrB.Start(ctx, req, httptest.NewRecorder())
		if err != nil || got.ID != sess.ID {
			return false
		}
		uid, _ := got.Get("_auth_user_id")
		return uid == "42"
	})
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("condition not met within 10s")
}

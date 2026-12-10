package session_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/onipixel/oniworks/framework/session"
	"github.com/onipixel/oniworks/framework/session/drivers"
)

func newManager() *session.Manager {
	return session.NewManager(drivers.NewMemoryStore())
}

func TestStartAndSave(t *testing.T) {
	m := newManager()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()

	sess, err := m.Start(context.Background(), req, w)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if sess == nil {
		t.Fatal("session is nil")
	}
	if !sess.IsNew() {
		t.Error("expected new session")
	}

	sess.Set("user_id", int64(99))
	if err := m.Save(context.Background(), w, sess); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// Cookie should be set
	resp := w.Result()
	cookies := resp.Cookies()
	if len(cookies) == 0 {
		t.Error("expected session cookie to be set")
	}
}

func TestGetSet(t *testing.T) {
	m := newManager()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()

	sess, _ := m.Start(context.Background(), req, w)
	sess.Set("name", "Alice")
	sess.Set("count", 42)

	name, ok := sess.Get("name")
	if !ok || name != "Alice" {
		t.Errorf("Get name: got %v, ok=%v", name, ok)
	}
	count, ok := sess.Get("count")
	if !ok || count != 42 {
		t.Errorf("Get count: got %v, ok=%v", count, ok)
	}
}

func TestDelete(t *testing.T) {
	m := newManager()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()

	sess, _ := m.Start(context.Background(), req, w)
	sess.Set("temp", "value")
	sess.Delete("temp")

	if sess.Has("temp") {
		t.Error("deleted key should not exist")
	}
}

func TestFlash(t *testing.T) {
	m := newManager()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()

	sess, _ := m.Start(context.Background(), req, w)
	sess.Flash("notice", "Login successful")

	msg, ok := sess.GetFlash("notice")
	if !ok {
		t.Fatal("flash message not found")
	}
	if msg != "Login successful" {
		t.Errorf("flash: got %v", msg)
	}

	// Flash consumed, should be gone
	_, ok2 := sess.GetFlash("notice")
	if ok2 {
		t.Error("flash should be consumed after first read")
	}
}

func TestDestroy(t *testing.T) {
	m := newManager()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()

	sess, _ := m.Start(context.Background(), req, w)
	sess.Set("data", "value")
	_ = m.Save(context.Background(), w, sess)

	if err := m.Destroy(context.Background(), w, sess); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
}

func TestReloadSession(t *testing.T) {
	m := newManager()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()

	// Create and save session
	sess, _ := m.Start(context.Background(), req, w)
	sess.Set("key", "value")
	_ = m.Save(context.Background(), w, sess)

	// Get the session cookie
	resp := w.Result()
	cookies := resp.Cookies()
	if len(cookies) == 0 {
		t.Skip("no session cookie set, skip reload test")
	}

	// Reload with the cookie
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.AddCookie(cookies[0])
	w2 := httptest.NewRecorder()

	sess2, err := m.Start(context.Background(), req2, w2)
	if err != nil {
		t.Fatalf("reload Start: %v", err)
	}
	if sess2.IsNew() {
		t.Error("reloaded session should not be new")
	}
	val, ok := sess2.Get("key")
	if !ok || val != "value" {
		t.Errorf("reloaded session key: got %v, ok=%v", val, ok)
	}
}

// ─── Store error handling (regression for silent mass-logout) ─────

// errStore is a session.Store whose Get always fails with the given error.
type errStore struct {
	getErr error
}

func (s *errStore) Get(context.Context, string) (map[string]any, error) { return nil, s.getErr }
func (s *errStore) Set(context.Context, string, map[string]any, time.Duration) error {
	return nil
}
func (s *errStore) Delete(context.Context, string) error { return nil }
func (s *errStore) Regenerate(context.Context, string) (string, error) {
	return "", nil
}

func requestWithSessionCookie(cfg session.Config) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: cfg.CookieName, Value: "existing-session-id"})
	return req
}

// TestStartPropagatesStoreError is the regression test for treating every
// store error as "no session": a transient store outage must surface as an
// error instead of silently issuing fresh sessions (mass logout).
func TestStartPropagatesStoreError(t *testing.T) {
	storeErr := errors.New("store connection refused")
	m := session.NewManager(&errStore{getErr: storeErr})

	w := httptest.NewRecorder()
	sess, err := m.Start(context.Background(), requestWithSessionCookie(session.DefaultConfig()), w)
	if err == nil {
		t.Fatal("expected error from failing store, got nil")
	}
	if !errors.Is(err, storeErr) {
		t.Fatalf("got %v, want wrapped store error", err)
	}
	if sess != nil {
		t.Error("no session should be issued on store failure")
	}
}

// TestStartNotFoundCreatesFreshSession verifies ErrNotFound still transparently
// creates a new session rather than surfacing an error.
func TestStartNotFoundCreatesFreshSession(t *testing.T) {
	m := session.NewManager(&errStore{getErr: session.ErrNotFound})

	w := httptest.NewRecorder()
	sess, err := m.Start(context.Background(), requestWithSessionCookie(session.DefaultConfig()), w)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if sess == nil || !sess.IsNew() {
		t.Fatal("expected a fresh session for ErrNotFound")
	}
}

// TestRegenerateSingleSetCookie verifies Start+Regenerate (the login flow)
// emits exactly one session Set-Cookie, carrying the new ID, and leaves other
// cookies alone.
func TestRegenerateSingleSetCookie(t *testing.T) {
	m := newManager()
	w := httptest.NewRecorder()
	http.SetCookie(w, &http.Cookie{Name: "other", Value: "x"})
	sess, err := m.Start(context.Background(), httptest.NewRequest(http.MethodGet, "/", nil), w)
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Regenerate(context.Background()); err != nil {
		t.Fatal(err)
	}
	var ids []string
	cookies := w.Result().Cookies()
	for _, c := range cookies {
		if c.Name == session.DefaultConfig().CookieName {
			ids = append(ids, c.Value)
		}
	}
	if len(ids) != 1 || ids[0] != sess.ID || len(cookies) != 2 {
		t.Fatalf("cookies = %v, want one session cookie with new ID %q plus other", cookies, sess.ID)
	}
}

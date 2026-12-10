package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/onipixel/oniworks/framework/auth"
	onihttp "github.com/onipixel/oniworks/framework/http"
	"github.com/onipixel/oniworks/framework/session"
)

// ─── test doubles ────────────────────────────────────────────────────────

// fakeSessionStore is an in-memory session.Store (no background goroutines).
type fakeSessionStore struct {
	mu   sync.Mutex
	data map[string]map[string]any
}

func newFakeSessionStore() *fakeSessionStore {
	return &fakeSessionStore{data: map[string]map[string]any{}}
}

func (s *fakeSessionStore) Get(_ context.Context, id string) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.data[id]
	if !ok {
		return nil, nil
	}
	cp := make(map[string]any, len(d))
	for k, v := range d {
		cp[k] = v
	}
	return cp, nil
}

func (s *fakeSessionStore) Set(_ context.Context, id string, data map[string]any, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make(map[string]any, len(data))
	for k, v := range data {
		cp[k] = v
	}
	s.data[id] = cp
	return nil
}

func (s *fakeSessionStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, id)
	return nil
}

func (s *fakeSessionStore) Regenerate(_ context.Context, oldID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	newID := oldID + "-regen"
	s.data[newID] = s.data[oldID]
	delete(s.data, oldID)
	return newID, nil
}

// get returns a stored session value (for assertions).
func (s *fakeSessionStore) get(id, key string) any {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.data[id]
	if !ok {
		return nil
	}
	return d[key]
}

type fakeUser struct{ id int64 }

func (u fakeUser) GetID() int64        { return u.id }
func (u fakeUser) GetEmail() string    { return "user@example.com" }
func (u fakeUser) GetPassword() string { return "" }

type fakeProvider struct{ user auth.User }

func (p fakeProvider) FindByID(_ context.Context, id int64) (auth.User, error) {
	if p.user != nil && p.user.GetID() == id {
		return p.user, nil
	}
	return nil, nil
}

func (p fakeProvider) FindByEmail(_ context.Context, _ string) (auth.User, error) {
	return p.user, nil
}

func authFixture(t *testing.T) (*fakeSessionStore, *session.Manager, *auth.Guard) {
	t.Helper()
	store := newFakeSessionStore()
	mgr := session.NewManager(store, session.Config{
		CookieName: "oni_session",
		Path:       "/",
		TTL:        time.Hour,
	})
	guard := auth.NewGuard(fakeProvider{user: fakeUser{id: 7}}, mgr, "")
	return store, mgr, guard
}

// ─── tests ───────────────────────────────────────────────────────────────

// TestAuthReusesSessionFromContext is the double-start regression: when
// SessionMiddleware already loaded the session, Auth must reuse THAT session
// (pointer identity) instead of calling sessions.Start again.
func TestAuthReusesSessionFromContext(t *testing.T) {
	store, mgr, guard := authFixture(t)
	store.data["sid1"] = map[string]any{"_auth_user_id": int64(7)}

	req := httptest.NewRequest("GET", "/", nil)
	req.AddCookie(&http.Cookie{Name: "oni_session", Value: "sid1"})
	c := onihttp.NewContext(httptest.NewRecorder(), req, nil)

	// Simulate SessionMiddleware having loaded the session.
	sess, err := mgr.Start(c.Ctx(), c.Request.Request, c.Response)
	if err != nil {
		t.Fatal(err)
	}
	c.Set(ctxKeySession, sess)

	var inHandler *session.Session
	h := Auth(guard, mgr)(func(c *onihttp.Context) error {
		inHandler = CurrentSession(c)
		return c.JSON(200, nil)
	})
	if err := h(c); err != nil {
		t.Fatal(err)
	}
	if inHandler != sess {
		t.Fatal("Auth must reuse the session already loaded into the context store")
	}
}

// TestAuthSavesSessionItStarted is the lost-mutation regression: when Auth
// starts the session itself (no SessionMiddleware), mutations made by the
// handler must be persisted after next().
func TestAuthSavesSessionItStarted(t *testing.T) {
	store, mgr, guard := authFixture(t)
	store.data["sid1"] = map[string]any{"_auth_user_id": int64(7)}

	req := httptest.NewRequest("GET", "/", nil)
	req.AddCookie(&http.Cookie{Name: "oni_session", Value: "sid1"})
	c := onihttp.NewContext(httptest.NewRecorder(), req, nil)

	h := Auth(guard, mgr)(func(c *onihttp.Context) error {
		CurrentSession(c).Set("greeting", "hello")
		return c.JSON(200, nil)
	})
	if err := h(c); err != nil {
		t.Fatal(err)
	}
	if got := store.get("sid1", "greeting"); got != "hello" {
		t.Fatalf("session mutation was not saved by Auth, store has %v", got)
	}
}

// TestAuthDoesNotSaveBorrowedSession verifies that when the session came from
// SessionMiddleware, Auth leaves saving to SessionMiddleware (no double save).
func TestAuthDoesNotSaveBorrowedSession(t *testing.T) {
	store, mgr, guard := authFixture(t)
	store.data["sid1"] = map[string]any{"_auth_user_id": int64(7)}

	req := httptest.NewRequest("GET", "/", nil)
	req.AddCookie(&http.Cookie{Name: "oni_session", Value: "sid1"})
	c := onihttp.NewContext(httptest.NewRecorder(), req, nil)

	// Stack SessionMiddleware over Auth, as an application would.
	h := SessionMiddleware(mgr)(Auth(guard, mgr)(func(c *onihttp.Context) error {
		CurrentSession(c).Set("greeting", "stacked")
		return c.JSON(200, nil)
	}))
	if err := h(c); err != nil {
		t.Fatal(err)
	}
	// The mutation must be persisted exactly once, under the original session ID.
	if got := store.get("sid1", "greeting"); got != "stacked" {
		t.Fatalf("stacked SessionMiddleware+Auth lost the session mutation, store has %v", got)
	}
	if len(store.data) != 1 {
		t.Fatalf("expected exactly one stored session (no double-start), got %d", len(store.data))
	}
}

// TestAuthNegotiatesOnAcceptHeader is the content-negotiation regression: an
// unauthenticated API GET with Accept: application/json must receive 401 JSON,
// not a 302 redirect (GETs have no Content-Type, so IsJSON was always false).
func TestAuthNegotiatesOnAcceptHeader(t *testing.T) {
	_, mgr, guard := authFixture(t) // store empty → unauthenticated

	// API client: Accept: application/json → 401
	req := httptest.NewRequest("GET", "/api/me", nil)
	req.Header.Set("Accept", "application/json")
	rr := httptest.NewRecorder()
	c := onihttp.NewContext(rr, req, nil)
	h := Auth(guard, mgr)(func(c *onihttp.Context) error { return c.JSON(200, nil) })
	if err := h(c); err != nil {
		t.Fatal(err)
	}
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("JSON client got status %d, want 401", rr.Code)
	}

	// fetch() default Accept: */* → 401, not a redirect to an HTML login page
	req = httptest.NewRequest("GET", "/api/me", nil)
	req.Header.Set("Accept", "*/*")
	rr = httptest.NewRecorder()
	if err := h(onihttp.NewContext(rr, req, nil)); err != nil {
		t.Fatal(err)
	}
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("fetch client got status %d, want 401", rr.Code)
	}

	// Browser client: no JSON Accept → 302 redirect to /login
	req = httptest.NewRequest("GET", "/dashboard", nil)
	req.Header.Set("Accept", "text/html")
	rr = httptest.NewRecorder()
	c = onihttp.NewContext(rr, req, nil)
	if err := h(c); err != nil {
		t.Fatal(err)
	}
	if rr.Code != http.StatusFound {
		t.Fatalf("browser client got status %d, want 302", rr.Code)
	}
	if loc := rr.Header().Get("Location"); loc != "/login" {
		t.Fatalf("redirect Location = %q, want /login", loc)
	}
}

// TestLoginSticksAcrossRequests is the "login doesn't stick" regression: the
// rotated session cookie must be set before the handler writes its (unbuffered)
// response, so the next request carrying it is still authenticated.
func TestLoginSticksAcrossRequests(t *testing.T) {
	_, mgr, guard := authFixture(t)

	login := SessionMiddleware(mgr)(func(c *onihttp.Context) error {
		sess := CurrentSession(c)
		if err := sess.Regenerate(c.Ctx()); err != nil {
			return err
		}
		sess.Set("_auth_user_id", int64(7))
		return c.JSON(200, nil)
	})
	rr := httptest.NewRecorder() // snapshots headers at WriteHeader, like a real conn
	if err := login(onihttp.NewContext(rr, httptest.NewRequest("POST", "/login", nil), nil)); err != nil {
		t.Fatal(err)
	}
	var cookie *http.Cookie
	for _, ck := range rr.Result().Cookies() {
		if ck.Name == "oni_session" {
			cookie = ck // last one wins, as in a browser
		}
	}
	if cookie == nil {
		t.Fatal("login response set no session cookie")
	}

	req := httptest.NewRequest("GET", "/me", nil)
	req.AddCookie(cookie)
	rr2 := httptest.NewRecorder()
	protected := SessionMiddleware(mgr)(Auth(guard, mgr)(func(c *onihttp.Context) error {
		return c.JSON(200, nil)
	}))
	if err := protected(onihttp.NewContext(rr2, req, nil)); err != nil {
		t.Fatal(err)
	}
	if rr2.Code != 200 {
		t.Fatalf("second request got %d, want 200 (session lost after login)", rr2.Code)
	}
}

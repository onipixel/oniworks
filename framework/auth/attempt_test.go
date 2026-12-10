package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/onipixel/oniworks/framework/database"
	"github.com/onipixel/oniworks/framework/session"
	"golang.org/x/crypto/bcrypt"
)

// memStore is a minimal in-memory session.Store for testing Regenerate.
type memStore struct{ data map[string]map[string]any }

func newMemStore() *memStore { return &memStore{data: map[string]map[string]any{}} }

func (s *memStore) Get(_ context.Context, id string) (map[string]any, error) {
	return s.data[id], nil
}
func (s *memStore) Set(_ context.Context, id string, d map[string]any, _ time.Duration) error {
	s.data[id] = d
	return nil
}
func (s *memStore) Delete(_ context.Context, id string) error { delete(s.data, id); return nil }
func (s *memStore) Regenerate(_ context.Context, oldID string) (string, error) {
	newID := oldID + "-rotated"
	if d, ok := s.data[oldID]; ok {
		s.data[newID] = d
		delete(s.data, oldID)
	}
	return newID, nil
}

type provider struct{ u User }

func (p provider) FindByID(context.Context, int64) (User, error) { return p.u, nil }
func (p provider) FindByEmail(_ context.Context, email string) (User, error) {
	if p.u != nil && p.u.GetEmail() == email {
		return p.u, nil
	}
	return nil, nil // not found
}

type acct struct {
	id    int64
	email string
	hash  string
}

func (a acct) GetID() int64        { return a.id }
func (a acct) GetEmail() string    { return a.email }
func (a acct) GetPassword() string { return a.hash }

// TestAttemptRegeneratesSessionOnLogin is the session-fixation regression: the
// session ID must change after a successful login.
func TestAttemptRegeneratesSessionOnLogin(t *testing.T) {
	hash, _ := bcrypt.GenerateFromPassword([]byte("correct-horse"), bcrypt.DefaultCost)
	g := NewGuard(provider{u: acct{id: 7, email: "a@b.com", hash: string(hash)}}, nil, goodSecret)

	store := newMemStore()
	mgr := session.NewManager(store)
	sess, err := mgr.Start(context.Background(), httptest.NewRequest("POST", "/login", nil), httptest.NewRecorder())
	if err != nil {
		t.Fatalf("session start: %v", err)
	}
	// Persist the new session so Regenerate has data to carry over.
	if err := mgr.Save(context.Background(), httptest.NewRecorder(), sess); err != nil {
		t.Fatalf("session save: %v", err)
	}
	originalID := sess.ID

	if _, err := g.Attempt(context.Background(), "a@b.com", "correct-horse", sess); err != nil {
		t.Fatalf("Attempt: %v", err)
	}
	if sess.ID == originalID {
		t.Fatal("session ID was not rotated on login (session-fixation risk)")
	}
	if v, ok := sess.Get("_auth_user_id"); !ok || v != "7" {
		t.Fatalf("auth user id not set on rotated session: %v ok=%v", v, ok)
	}
}

// TestAttemptUnknownUserStillFails verifies an unknown email returns invalid
// credentials (and exercises the constant-time dummy-compare path).
func TestAttemptUnknownUserStillFails(t *testing.T) {
	g := NewGuard(provider{u: acct{id: 1, email: "real@b.com", hash: "x"}}, nil, goodSecret)
	_, err := g.Attempt(context.Background(), "ghost@b.com", "whatever", nil)
	if !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("got %v, want ErrInvalidCredentials", err)
	}
}

type errProvider struct{ err error }

func (p errProvider) FindByID(context.Context, int64) (User, error)     { return nil, p.err }
func (p errProvider) FindByEmail(context.Context, string) (User, error) { return nil, p.err }

// TestAttemptProviderErrorReturnsWrapped verifies a provider that reports an
// unknown email as an error (database.ErrNotFound style) still fails with that
// error, now after the dummy bcrypt compare (same timing as a wrong password).
func TestAttemptProviderErrorReturnsWrapped(t *testing.T) {
	notFound := errors.New("record not found")
	g := NewGuard(errProvider{err: notFound}, nil, goodSecret)
	if _, err := g.Attempt(context.Background(), "ghost@b.com", "whatever", nil); !errors.Is(err, notFound) {
		t.Fatalf("got %v, want wrapped provider error", err)
	}
}

// TestAttemptNotFoundLooksLikeWrongPassword: an unknown email must return the
// same error as a wrong password, or apps leak which emails exist.
func TestAttemptNotFoundLooksLikeWrongPassword(t *testing.T) {
	for _, nf := range []error{database.ErrNotFound, sql.ErrNoRows} {
		g := NewGuard(errProvider{err: nf}, nil, goodSecret)
		if _, err := g.Attempt(context.Background(), "ghost@b.com", "x", nil); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("%v: got %v, want ErrInvalidCredentials", nf, err)
		}
	}
}

type idProvider struct{ got *int64 }

func (p idProvider) FindByID(_ context.Context, id int64) (User, error) {
	*p.got = id
	return acct{id: id}, nil
}
func (p idProvider) FindByEmail(context.Context, string) (User, error) { return nil, nil }

// TestUserFromSessionIDSurvivesJSON verifies a user ID above 2^53 survives a
// JSON round trip (what the Redis store does) and loads the same account, and
// that legacy int64 values still work.
func TestUserFromSessionIDSurvivesJSON(t *testing.T) {
	const big = int64(9007199254740993) // 2^53 + 1: not representable as float64
	hash, _ := bcrypt.GenerateFromPassword([]byte("pw"), bcrypt.MinCost)
	g := NewGuard(provider{u: acct{id: big, email: "a@b.com", hash: string(hash)}}, nil, goodSecret)
	mgr := session.NewManager(newMemStore())
	sess, _ := mgr.Start(context.Background(), httptest.NewRequest("POST", "/login", nil), httptest.NewRecorder())
	if _, err := g.Attempt(context.Background(), "a@b.com", "pw", sess); err != nil {
		t.Fatal(err)
	}
	v, _ := sess.Get("_auth_user_id")
	raw, _ := json.Marshal(map[string]any{"_auth_user_id": v})
	var data map[string]any
	_ = json.Unmarshal(raw, &data)

	var got int64
	store := newMemStore()
	store.data["sid"] = data
	m := session.NewManager(store)
	req := httptest.NewRequest("GET", "/", nil)
	req.AddCookie(&http.Cookie{Name: session.DefaultConfig().CookieName, Value: "sid"})
	loaded, err := m.Start(context.Background(), req, httptest.NewRecorder())
	if err != nil {
		t.Fatal(err)
	}
	gi := NewGuard(idProvider{got: &got}, nil, goodSecret)
	if _, err := gi.UserFromSession(context.Background(), loaded); err != nil || got != big {
		t.Fatalf("FindByID got %d (err %v), want %d", got, err, big)
	}

	got = 0
	loaded.Set("_auth_user_id", big) // legacy int64 value (memory store)
	if _, err := gi.UserFromSession(context.Background(), loaded); err != nil || got != big {
		t.Fatalf("legacy int64: FindByID got %d, want %d", got, big)
	}
}

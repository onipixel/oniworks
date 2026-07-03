package auth

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/onipixel/oniworks/framework/session"
	"golang.org/x/crypto/bcrypt"
)

// TestLogoutInvalidatesSession is the lingering-session regression: after
// Logout the auth key must be gone AND the old session ID must be unusable.
func TestLogoutInvalidatesSession(t *testing.T) {
	g := NewGuard(provider{}, nil, goodSecret)

	store := newMemStore()
	mgr := session.NewManager(store)
	sess, err := mgr.Start(context.Background(), httptest.NewRequest("POST", "/x", nil), httptest.NewRecorder())
	if err != nil {
		t.Fatalf("session start: %v", err)
	}
	sess.Set("_auth_user_id", int64(7))
	sess.Set("cart", "abc")
	if err := mgr.Save(context.Background(), httptest.NewRecorder(), sess); err != nil {
		t.Fatalf("session save: %v", err)
	}
	oldID := sess.ID

	if err := g.Logout(context.Background(), sess); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if sess.Has("_auth_user_id") {
		t.Fatal("auth user id still present after logout")
	}
	if sess.ID == oldID {
		t.Fatal("session ID was not rotated on logout")
	}
	if _, ok := store.data[oldID]; ok {
		t.Fatal("old session ID still valid in store after logout")
	}
}

// TestHashPasswordCost verifies the configurable bcrypt cost.
func TestHashPasswordCost(t *testing.T) {
	h, err := HashPassword("pw", bcrypt.MinCost)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if c, _ := bcrypt.Cost([]byte(h)); c != bcrypt.MinCost {
		t.Fatalf("cost = %d, want %d", c, bcrypt.MinCost)
	}

	// Default cost preserved for the no-arg form.
	h, err = HashPassword("pw")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if c, _ := bcrypt.Cost([]byte(h)); c != bcrypt.DefaultCost {
		t.Fatalf("default cost = %d, want %d", c, bcrypt.DefaultCost)
	}

	// Out-of-range cost is rejected.
	if _, err := HashPassword("pw", 99); err == nil {
		t.Fatal("expected error for out-of-range cost")
	}
}

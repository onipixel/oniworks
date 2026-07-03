package roles

import (
	"context"
	"testing"
)

// TestPreloadMemoizesRoleLookups is the N-queries regression: after Preload,
// Can/HasRole/AllPermissions must not hit userRolesFn again.
func TestPreloadMemoizesRoleLookups(t *testing.T) {
	calls := 0
	m := New(func(_ context.Context, userID int64) ([]string, error) {
		calls++
		if userID == 7 {
			return []string{"editor"}, nil
		}
		return nil, nil
	})
	m.Define("editor", "posts:create", "posts:update")

	ctx, err := m.Preload(context.Background(), 7)
	if err != nil {
		t.Fatalf("Preload: %v", err)
	}
	if calls != 1 {
		t.Fatalf("Preload should query once, got %d calls", calls)
	}

	if ok, err := m.Can(ctx, 7, "posts:update"); err != nil || !ok {
		t.Fatalf("Can = %v, %v", ok, err)
	}
	if ok, err := m.HasRole(ctx, 7, "editor"); err != nil || !ok {
		t.Fatalf("HasRole = %v, %v", ok, err)
	}
	if perms, err := m.AllPermissions(ctx, 7); err != nil || len(perms) != 2 {
		t.Fatalf("AllPermissions = %v, %v", perms, err)
	}
	if calls != 1 {
		t.Fatalf("cached checks still hit userRolesFn: %d calls", calls)
	}

	// A different (non-preloaded) user still resolves via userRolesFn.
	if _, err := m.Can(ctx, 8, "posts:update"); err != nil {
		t.Fatalf("Can(other user): %v", err)
	}
	if calls != 2 {
		t.Fatalf("non-preloaded user should query, got %d calls", calls)
	}
}

// TestPreloadComposes verifies preloading a second user keeps the first cached.
func TestPreloadComposes(t *testing.T) {
	calls := 0
	m := New(func(_ context.Context, userID int64) ([]string, error) {
		calls++
		return []string{"viewer"}, nil
	})
	m.Define("viewer", "posts:read")

	ctx, err := m.Preload(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	ctx, err = m.Preload(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("expected 2 preload queries, got %d", calls)
	}
	if ok, _ := m.Can(ctx, 1, "posts:read"); !ok {
		t.Fatal("user 1 lost preloaded roles")
	}
	if ok, _ := m.Can(ctx, 2, "posts:read"); !ok {
		t.Fatal("user 2 not preloaded")
	}
	if calls != 2 {
		t.Fatalf("cached checks re-queried: %d calls", calls)
	}
}

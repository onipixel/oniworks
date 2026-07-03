package middleware

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	onihttp "github.com/onipixel/oniworks/framework/http"
)

func quietRecovery() onihttp.MiddlewareFunc {
	return Recovery(RecoveryConfig{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
}

// TestRecoveryRepanicsOnErrAbortHandler verifies the stdlib convention:
// http.ErrAbortHandler is the sentinel for aborting a response cleanly (used
// by httputil.ReverseProxy) and must be re-panicked for net/http to handle,
// not logged and converted into a 500.
func TestRecoveryRepanicsOnErrAbortHandler(t *testing.T) {
	h := quietRecovery()(func(c *onihttp.Context) error {
		panic(http.ErrAbortHandler)
	})
	c := onihttp.NewContext(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), nil)

	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected http.ErrAbortHandler to propagate, but nothing panicked")
		}
		if r != http.ErrAbortHandler {
			t.Fatalf("re-panicked with %v, want http.ErrAbortHandler", r)
		}
	}()
	_ = h(c)
	t.Fatal("unreachable: handler should have panicked")
}

// TestRecoveryStillCatchesOrdinaryPanics guards the normal path alongside the
// ErrAbortHandler special case.
func TestRecoveryStillCatchesOrdinaryPanics(t *testing.T) {
	h := quietRecovery()(func(c *onihttp.Context) error {
		panic("ordinary panic")
	})
	rr := httptest.NewRecorder()
	c := onihttp.NewContext(rr, httptest.NewRequest("GET", "/", nil), nil)
	if err := h(c); err != nil {
		t.Fatalf("recovered handler returned err: %v", err)
	}
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("got status %d, want 500", rr.Code)
	}
}

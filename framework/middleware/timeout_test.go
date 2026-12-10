package middleware

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	onihttp "github.com/onipixel/oniworks/framework/http"
)

func runTimeout(t *testing.T, d time.Duration, h onihttp.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	c := onihttp.NewContext(rr, httptest.NewRequest("GET", "/", nil), nil)
	wrapped := Timeout(d)(h)
	if err := wrapped(c); err != nil {
		// Fast handlers may return an error that the error handler would render;
		// for these tests handlers write their own responses and return nil.
		t.Logf("handler returned err: %v", err)
	}
	return rr
}

// TestTimeoutFastHandlerPassesThrough verifies a handler that finishes in time
// has its response replayed to the client unchanged.
func TestTimeoutFastHandlerPassesThrough(t *testing.T) {
	rr := runTimeout(t, 200*time.Millisecond, func(c *onihttp.Context) error {
		return c.JSON(http.StatusCreated, onihttp.Map{"ok": true})
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("got status %d, want 201", rr.Code)
	}
	if rr.Body.Len() == 0 {
		t.Fatal("expected buffered body to be flushed")
	}
}

// TestTimeoutSlowHandlerReturns503 verifies a handler exceeding the deadline
// yields a 503 and the slow handler's eventual write does not corrupt it.
func TestTimeoutSlowHandlerReturns503(t *testing.T) {
	wrote := make(chan struct{})
	rr := runTimeout(t, 30*time.Millisecond, func(c *onihttp.Context) error {
		time.Sleep(120 * time.Millisecond)
		// This write happens AFTER the timeout; it must be discarded.
		_ = c.JSON(http.StatusOK, onihttp.Map{"late": true})
		close(wrote)
		return nil
	})
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("got status %d, want 503", rr.Code)
	}
	// Wait for the slow handler to finish writing into the dead buffer.
	select {
	case <-wrote:
	case <-time.After(time.Second):
		t.Fatal("slow handler never completed")
	}
	if got := rr.Body.String(); got != `{"error":"request timeout"}` {
		t.Fatalf("body was corrupted by the late write: %q", got)
	}
}

// TestTimeoutPanicReachesOuterRecovery is the cross-goroutine panic
// regression: a panicking handler under Timeout used to panic on the child
// goroutine, killing the whole process because Recovery (which wraps outside)
// cannot recover a panic on another goroutine. Timeout must forward the panic
// to the request goroutine so Recovery returns a 500.
func TestTimeoutPanicReachesOuterRecovery(t *testing.T) {
	quiet := RecoveryConfig{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h := Recovery(quiet)(Timeout(200 * time.Millisecond)(func(c *onihttp.Context) error {
		panic("boom in handler")
	}))

	rr := httptest.NewRecorder()
	c := onihttp.NewContext(rr, httptest.NewRequest("GET", "/", nil), nil)
	if err := h(c); err != nil {
		t.Logf("handler returned err: %v", err)
	}
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("got status %d, want 500 from Recovery", rr.Code)
	}
}

// TestTimeoutOuterMiddlewareSees503 verifies that on timeout the 503 is
// observable on c.Response by OUTER middleware (e.g. Logger), instead of the
// handler's buffered status.
func TestTimeoutOuterMiddlewareSees503(t *testing.T) {
	var observed int
	outer := func(next onihttp.HandlerFunc) onihttp.HandlerFunc {
		return func(c *onihttp.Context) error {
			err := next(c)
			observed = c.Response.Status() // what Logger would log
			return err
		}
	}

	rr := httptest.NewRecorder()
	c := onihttp.NewContext(rr, httptest.NewRequest("GET", "/", nil), nil)
	h := outer(Timeout(20 * time.Millisecond)(func(c *onihttp.Context) error {
		time.Sleep(200 * time.Millisecond)
		return c.JSON(http.StatusOK, onihttp.Map{"late": true})
	}))
	if err := h(c); err != nil {
		t.Logf("handler returned err: %v", err)
	}
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("client got status %d, want 503", rr.Code)
	}
	if observed != http.StatusServiceUnavailable {
		t.Fatalf("outer middleware observed status %d, want 503", observed)
	}
}

// TestTimeoutOuterMiddlewareSeesSuccessStatus verifies the success path also
// surfaces the handler's real status to outer middleware.
func TestTimeoutOuterMiddlewareSeesSuccessStatus(t *testing.T) {
	var observed int
	outer := func(next onihttp.HandlerFunc) onihttp.HandlerFunc {
		return func(c *onihttp.Context) error {
			err := next(c)
			observed = c.Response.Status()
			return err
		}
	}

	rr := httptest.NewRecorder()
	c := onihttp.NewContext(rr, httptest.NewRequest("GET", "/", nil), nil)
	h := outer(Timeout(200 * time.Millisecond)(func(c *onihttp.Context) error {
		return c.JSON(http.StatusCreated, onihttp.Map{"ok": true})
	}))
	if err := h(c); err != nil {
		t.Fatalf("handler: %v", err)
	}
	if observed != http.StatusCreated {
		t.Fatalf("outer middleware observed status %d, want 201", observed)
	}
}

// TestTimeoutPreservesHeaderOnlyResponse verifies headers set by a handler
// that never wrote a status or body are still copied to the real response
// (they used to be dropped by the wroteHeader guard).
func TestTimeoutPreservesHeaderOnlyResponse(t *testing.T) {
	rr := runTimeout(t, 200*time.Millisecond, func(c *onihttp.Context) error {
		c.Response.Header().Set("X-Handler-Header", "present")
		return nil // no WriteHeader, no body
	})
	if got := rr.Header().Get("X-Handler-Header"); got != "present" {
		t.Fatalf("header-only response lost its header, got %q", got)
	}
}

// TestTimeoutConcurrentNoPanic runs many timing-out and fast handlers
// concurrently to shake out write races/panics.
func TestTimeoutConcurrentNoPanic(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			d := 20 * time.Millisecond
			runTimeout(t, d, func(c *onihttp.Context) error {
				if n%2 == 0 {
					time.Sleep(60 * time.Millisecond) // times out
				}
				return c.JSON(http.StatusOK, onihttp.Map{"n": n})
			})
		}(i)
	}
	wg.Wait()
}

// TestTimeoutKeepsOuterHeaders verifies headers set by outer middleware before
// Timeout (session Set-Cookie, CORS Vary) survive when the handler adds values
// under the same keys.
func TestTimeoutKeepsOuterHeaders(t *testing.T) {
	rr := httptest.NewRecorder()
	c := onihttp.NewContext(rr, httptest.NewRequest("GET", "/", nil), nil)
	rr.Header().Add("Set-Cookie", "session=abc")
	rr.Header().Add("Vary", "Origin")
	_ = Timeout(200 * time.Millisecond)(func(c *onihttp.Context) error {
		c.Response.Header().Add("Set-Cookie", "flash=1")
		c.Response.Header().Add("Vary", "Accept-Encoding")
		return c.NoContent()
	})(c)
	if got := rr.Header().Values("Set-Cookie"); len(got) != 2 || got[0] != "session=abc" {
		t.Fatalf("Set-Cookie = %q, want outer session cookie kept plus handler's", got)
	}
	if got := rr.Header().Values("Vary"); len(got) != 2 || got[0] != "Origin" {
		t.Fatalf("Vary = %q, want Origin kept", got)
	}
}

// TestTimeoutKeepsDirectWritesToUntouchedKeys verifies the replay does not
// revert a header an outer session wrote straight to the real writer during
// the handler (Regenerate's rotated cookie) back to the pre-handler snapshot.
func TestTimeoutKeepsDirectWritesToUntouchedKeys(t *testing.T) {
	rr := httptest.NewRecorder()
	c := onihttp.NewContext(rr, httptest.NewRequest("GET", "/", nil), nil)
	rr.Header().Set("Set-Cookie", "session=old")
	_ = Timeout(200 * time.Millisecond)(func(c *onihttp.Context) error {
		rr.Header().Set("Set-Cookie", "session=new") // outer session's writer
		return c.NoContent()
	})(c)
	if got := rr.Header().Values("Set-Cookie"); len(got) != 1 || got[0] != "session=new" {
		t.Fatalf("Set-Cookie = %q, want [session=new]", got)
	}
}

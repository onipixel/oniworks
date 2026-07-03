package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	onihttp "github.com/onipixel/oniworks/framework/http"
)

func rateLimitRequest(t *testing.T, h onihttp.HandlerFunc, ip string) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = ip
	c := onihttp.NewContext(rr, req, nil)
	if err := h(c); err != nil {
		t.Logf("handler returned err: %v", err)
	}
	return rr
}

// TestRateLimitHeaders verifies X-RateLimit-Limit / -Remaining / -Reset are
// emitted with correct values (Reset = unix seconds of the window reset).
func TestRateLimitHeaders(t *testing.T) {
	window := time.Minute
	h := RateLimit(3, window)(func(c *onihttp.Context) error {
		return c.JSON(200, nil)
	})

	before := time.Now()
	rr := rateLimitRequest(t, h, "8.8.8.8:1000")

	if got := rr.Header().Get("X-RateLimit-Limit"); got != "3" {
		t.Fatalf("X-RateLimit-Limit = %q, want 3", got)
	}
	if got := rr.Header().Get("X-RateLimit-Remaining"); got != "2" {
		t.Fatalf("X-RateLimit-Remaining = %q, want 2", got)
	}
	resetStr := rr.Header().Get("X-RateLimit-Reset")
	reset, err := strconv.ParseInt(resetStr, 10, 64)
	if err != nil {
		t.Fatalf("X-RateLimit-Reset = %q, not a unix timestamp: %v", resetStr, err)
	}
	// The window started at the first request, so reset ≈ before + window.
	lo := before.Add(window - 2*time.Second).Unix()
	hi := before.Add(window + 2*time.Second).Unix()
	if reset < lo || reset > hi {
		t.Fatalf("X-RateLimit-Reset = %d, want within [%d, %d]", reset, lo, hi)
	}
}

// TestRateLimitHeadersWhenExceeded verifies the 429 response also carries the
// rate-limit headers with Remaining = 0.
func TestRateLimitHeadersWhenExceeded(t *testing.T) {
	h := RateLimit(1, time.Minute)(func(c *onihttp.Context) error {
		return c.JSON(200, nil)
	})

	_ = rateLimitRequest(t, h, "8.8.4.4:1000") // uses up the limit
	rr := rateLimitRequest(t, h, "8.8.4.4:1000")

	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("got status %d, want 429", rr.Code)
	}
	if got := rr.Header().Get("X-RateLimit-Remaining"); got != "0" {
		t.Fatalf("X-RateLimit-Remaining = %q, want 0", got)
	}
	if rr.Header().Get("X-RateLimit-Reset") == "" {
		t.Fatal("429 response must include X-RateLimit-Reset")
	}
	if rr.Header().Get("Retry-After") == "" {
		t.Fatal("429 response must include Retry-After")
	}
}

// TestRateLimitCleanupGoroutineStops is the goroutine-leak regression: the
// store's cleanup goroutine must exit when the configured context is canceled.
func TestRateLimitCleanupGoroutineStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := newSlidingWindowStore(ctx, 1, 10*time.Millisecond)
	cancel()
	select {
	case <-s.done:
		// cleanup goroutine exited
	case <-time.After(2 * time.Second):
		t.Fatal("cleanup goroutine did not stop after context cancellation")
	}
}

// TestRateLimitConfigContext verifies the public Context option is plumbed
// through: the limiter still works, and canceling the context afterwards does
// not break enforcement (the in-memory counters remain usable).
func TestRateLimitConfigContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := RateLimit(1, time.Minute, RateLimitConfig{Context: ctx})(func(c *onihttp.Context) error {
		return c.JSON(200, nil)
	})

	if rr := rateLimitRequest(t, h, "1.1.1.1:1"); rr.Code != 200 {
		t.Fatalf("first request got %d, want 200", rr.Code)
	}
	cancel() // stop the cleanup goroutine
	if rr := rateLimitRequest(t, h, "1.1.1.1:1"); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("second request got %d, want 429 (limits enforced after cancel)", rr.Code)
	}
}

// TestRateLimitAllowSinglePass verifies Allow returns allowed/remaining/reset
// consistently as the window fills.
func TestRateLimitAllowSinglePass(t *testing.T) {
	s := newSlidingWindowStore(context.Background(), 2, time.Minute)

	allowed, remaining, _ := s.Allow("k")
	if !allowed || remaining != 1 {
		t.Fatalf("first: got allowed=%v remaining=%d, want true/1", allowed, remaining)
	}
	allowed, remaining, _ = s.Allow("k")
	if !allowed || remaining != 0 {
		t.Fatalf("second: got allowed=%v remaining=%d, want true/0", allowed, remaining)
	}
	allowed, remaining, reset := s.Allow("k")
	if allowed || remaining != 0 {
		t.Fatalf("third: got allowed=%v remaining=%d, want false/0", allowed, remaining)
	}
	if reset.Before(time.Now()) {
		t.Fatal("reset time of a full window must be in the future")
	}
}

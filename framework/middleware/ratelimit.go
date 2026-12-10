package middleware

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	onihttp "github.com/onipixel/oniworks/framework/http"
)

// RateLimitConfig configures the rate limiter.
type RateLimitConfig struct {
	// Max is the maximum number of requests allowed in the window.
	Max int
	// Window is the sliding window duration.
	Window time.Duration
	// KeyFunc extracts the rate-limit key from the request (default: client IP).
	KeyFunc func(c *onihttp.Context) string
	// OnExceeded is called when the limit is exceeded (default: 429 JSON response).
	OnExceeded func(c *onihttp.Context) error
	// Context bounds the lifetime of the limiter's background cleanup
	// goroutine: cancel it (e.g. on server shutdown) and the goroutine exits.
	// Defaults to context.Background(), i.e. the goroutine lives for the
	// process lifetime — appropriate for a server-wide limiter.
	Context context.Context
}

// RateLimit returns a sliding-window rate limiter middleware.
//
//	middleware.RateLimit(100, time.Minute)  // 100 req/min per IP
func RateLimit(max int, window time.Duration, opts ...RateLimitConfig) onihttp.MiddlewareFunc {
	if max <= 0 || window <= 0 {
		panic(fmt.Sprintf("middleware: RateLimit requires max > 0 and window > 0, got max=%d window=%s", max, window))
	}
	retryAfter := strconv.Itoa(int(window.Seconds()))
	cfg := RateLimitConfig{
		Max:    max,
		Window: window,
		KeyFunc: func(c *onihttp.Context) string {
			return c.IP()
		},
		OnExceeded: func(c *onihttp.Context) error {
			c.Response.Header().Set("Retry-After", retryAfter)
			return c.JSON(http.StatusTooManyRequests, onihttp.Map{
				"error":       "rate limit exceeded",
				"retry_after": window.Seconds(),
			})
		},
		Context: context.Background(),
	}
	if len(opts) > 0 {
		o := opts[0]
		if o.KeyFunc != nil {
			cfg.KeyFunc = o.KeyFunc
		}
		if o.OnExceeded != nil {
			cfg.OnExceeded = o.OnExceeded
		}
		if o.Context != nil {
			cfg.Context = o.Context
		}
	}

	store := newSlidingWindowStore(cfg.Context, max, window)
	limitStr := strconv.Itoa(max) // constant per limiter — precomputed

	return func(next onihttp.HandlerFunc) onihttp.HandlerFunc {
		return func(c *onihttp.Context) error {
			key := cfg.KeyFunc(c)
			allowed, remaining, reset := store.Allow(key)

			h := c.Response.Header()
			h.Set("X-RateLimit-Limit", limitStr)
			h.Set("X-RateLimit-Remaining", strconv.Itoa(remaining))
			h.Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))

			if !allowed {
				return cfg.OnExceeded(c)
			}
			return next(c)
		}
	}
}

// ─────────────────────────── sliding window counter ────────────────

// windowEntry is a sliding-window counter for one key: request counts for the
// previous and current fixed windows, so memory per key is O(1) regardless of
// the limit (a timestamp per request would be ~1 GB for 1000/h × 50k IPs).
type windowEntry struct {
	mu    sync.Mutex
	start time.Time // start of the current fixed window
	prev  int       // requests in the previous window
	cur   int       // requests in the current window
}

// slidingWindowStore holds per-key sliding window state.
type slidingWindowStore struct {
	mu      sync.RWMutex
	entries map[string]*windowEntry
	max     int
	window  time.Duration
	done    chan struct{} // closed when the cleanup goroutine exits
}

// newSlidingWindowStore creates the store and starts its background cleanup
// goroutine. The goroutine exits when ctx is canceled.
func newSlidingWindowStore(ctx context.Context, max int, window time.Duration) *slidingWindowStore {
	s := &slidingWindowStore{
		entries: make(map[string]*windowEntry),
		max:     max,
		window:  window,
		done:    make(chan struct{}),
	}
	go s.cleanup(ctx)
	return s
}

// Allow reports whether the request is within the rate limit, counting it when
// it is. The sliding-window estimate weights the previous window's count by how
// much of it still overlaps the sliding window. It also returns the remaining
// requests and when the current window ends (reset).
func (s *slidingWindowStore) Allow(key string) (allowed bool, remaining int, reset time.Time) {
	entry := s.getOrCreate(key)
	entry.mu.Lock()
	defer entry.mu.Unlock()

	now := time.Now()
	s.advance(entry, now)
	reset = entry.start.Add(s.window)

	elapsed := float64(now.Sub(entry.start)) / float64(s.window)
	estimate := float64(entry.prev)*(1-elapsed) + float64(entry.cur)
	if estimate >= float64(s.max) {
		return false, 0, reset
	}
	entry.cur++
	remaining = s.max - int(math.Ceil(estimate+1))
	if remaining < 0 {
		remaining = 0
	}
	return true, remaining, reset
}

// advance rolls the entry's fixed windows forward to now.
func (s *slidingWindowStore) advance(e *windowEntry, now time.Time) {
	switch elapsed := now.Sub(e.start); {
	case elapsed < s.window:
	case elapsed < 2*s.window:
		e.prev, e.cur = e.cur, 0
		e.start = e.start.Add(s.window)
	default: // idle for 2+ windows (or a new entry): nothing left to weigh
		e.prev, e.cur = 0, 0
		e.start = now
	}
}

func (s *slidingWindowStore) getOrCreate(key string) *windowEntry {
	s.mu.RLock()
	e, ok := s.entries[key]
	s.mu.RUnlock()
	if ok {
		return e
	}
	s.mu.Lock()
	if e, ok = s.entries[key]; !ok {
		e = &windowEntry{}
		s.entries[key] = e
	}
	s.mu.Unlock()
	return e
}

func (s *slidingWindowStore) cleanup(ctx context.Context) {
	defer close(s.done)
	ticker := time.NewTicker(s.window)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Entries idle for 2+ windows carry no state; O(1) check per key.
			cutoff := time.Now().Add(-2 * s.window)
			s.mu.Lock()
			for key, entry := range s.entries {
				entry.mu.Lock()
				if entry.start.Before(cutoff) {
					delete(s.entries, key)
				}
				entry.mu.Unlock()
			}
			s.mu.Unlock()
		}
	}
}

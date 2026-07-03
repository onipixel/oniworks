package middleware

import (
	"context"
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

// windowEntry tracks request timestamps for one key.
type windowEntry struct {
	mu         sync.Mutex
	timestamps []time.Time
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

// Allow reports whether the request is within the rate limit, recording the
// timestamp when it is. It also returns the number of remaining requests in
// the current window and the time the window resets (when the oldest recorded
// request falls out of the window) — all computed in a single pass under the
// entry lock.
func (s *slidingWindowStore) Allow(key string) (allowed bool, remaining int, reset time.Time) {
	entry := s.getOrCreate(key)
	entry.mu.Lock()
	defer entry.mu.Unlock()

	now := time.Now()
	cutoff := now.Add(-s.window)

	// Evict expired timestamps (sliding window)
	valid := entry.timestamps[:0]
	for _, t := range entry.timestamps {
		if t.After(cutoff) {
			valid = append(valid, t)
		}
	}
	entry.timestamps = valid

	if len(entry.timestamps) >= s.max {
		return false, 0, entry.timestamps[0].Add(s.window)
	}
	entry.timestamps = append(entry.timestamps, now)

	remaining = s.max - len(entry.timestamps)
	if remaining < 0 {
		remaining = 0
	}
	return true, remaining, entry.timestamps[0].Add(s.window)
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
			cutoff := time.Now().Add(-s.window)
			s.mu.Lock()
			for key, entry := range s.entries {
				entry.mu.Lock()
				valid := entry.timestamps[:0]
				for _, t := range entry.timestamps {
					if t.After(cutoff) {
						valid = append(valid, t)
					}
				}
				entry.timestamps = valid
				if len(entry.timestamps) == 0 {
					delete(s.entries, key)
				}
				entry.mu.Unlock()
			}
			s.mu.Unlock()
		}
	}
}

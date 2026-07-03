// Package drivers provides session store implementations.
package drivers

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"

	"github.com/onipixel/oniworks/framework/session"
)

// entry is a stored session with its expiry time.
type entry struct {
	data      map[string]any
	expiresAt time.Time
}

// MemoryStore is a fast in-process session store backed by a sync.Map.
// It is the default session store in development and is suitable for single-node production.
// Use a database or Redis store for multi-node deployments.
type MemoryStore struct {
	mu        sync.RWMutex
	entries   map[string]entry
	done      chan struct{}
	closeOnce sync.Once
}

// NewMemoryStore creates a MemoryStore and starts the background eviction
// goroutine. Call Close when the store is no longer needed to stop it.
func NewMemoryStore() *MemoryStore {
	s := &MemoryStore{
		entries: make(map[string]entry),
		done:    make(chan struct{}),
	}
	go s.evict()
	return s
}

// Close stops the background eviction goroutine and its ticker. It is safe to
// call multiple times. Wire it into application shutdown (e.g. defer store.Close()).
func (s *MemoryStore) Close() error {
	s.closeOnce.Do(func() { close(s.done) })
	return nil
}

func (s *MemoryStore) Get(_ context.Context, id string) (map[string]any, error) {
	s.mu.RLock()
	e, ok := s.entries[id]
	s.mu.RUnlock()
	if !ok || time.Now().After(e.expiresAt) {
		return nil, session.ErrNotFound
	}
	// Return a deep copy so nested maps/slices are not shared across requests.
	return deepCopyMap(e.data), nil
}

func (s *MemoryStore) Set(_ context.Context, id string, data map[string]any, ttl time.Duration) error {
	if ttl <= 0 {
		ttl = 2 * time.Hour
	}
	// Store a defensive deep copy so later caller mutations can't leak in.
	cp := deepCopyMap(data)
	s.mu.Lock()
	s.entries[id] = entry{data: cp, expiresAt: time.Now().Add(ttl)}
	s.mu.Unlock()
	return nil
}

func (s *MemoryStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	delete(s.entries, id)
	s.mu.Unlock()
	return nil
}

func (s *MemoryStore) Regenerate(ctx context.Context, oldID string) (string, error) {
	newID, err := generateSessionID()
	if err != nil {
		return "", err
	}

	s.mu.RLock()
	e, ok := s.entries[oldID]
	s.mu.RUnlock()

	// Store the new session first, and only then delete the old one: if the
	// store failed (or a concurrent request raced us) after a delete-first,
	// the session data would be lost entirely.
	if ok && time.Now().Before(e.expiresAt) {
		if err := s.Set(ctx, newID, e.data, time.Until(e.expiresAt)); err != nil {
			return "", err
		}
	}
	if err := s.Delete(ctx, oldID); err != nil {
		return "", err
	}
	return newID, nil
}

func (s *MemoryStore) evict() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			now := time.Now()
			s.mu.Lock()
			for id, e := range s.entries {
				if now.After(e.expiresAt) {
					delete(s.entries, id)
				}
			}
			s.mu.Unlock()
		}
	}
}

// deepCopyMap recursively copies a session data map so nested maps and slices
// are never aliased between the store and callers (or between two requests).
func deepCopyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = deepCopyValue(v)
	}
	return out
}

func deepCopyValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		return deepCopyMap(t)
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = deepCopyValue(e)
		}
		return out
	default:
		return v
	}
}

func generateSessionID() (string, error) {
	b := make([]byte, 32)
	_, err := rand.Read(b)
	return hex.EncodeToString(b), err
}

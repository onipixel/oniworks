// Package session provides server-side session management for OniWorks.
// The default store is Oni Memory (in-process, fast). A database store is also available.
package session

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// ErrNotFound is returned by Store.Get when no session exists for the given
// ID (or it has expired). It lets the Manager distinguish "no session" —
// which should transparently create a fresh one — from a real store failure,
// which must be surfaced instead of silently logging users out.
var ErrNotFound = errors.New("session: not found")

// Store is the interface all session stores must implement.
type Store interface {
	// Get returns the session data for id. When no session exists (or it has
	// expired) it should return ErrNotFound; returning (nil, nil) is also
	// accepted for backward compatibility. Any other error is treated as a
	// store failure and propagated to the caller.
	Get(ctx context.Context, id string) (map[string]any, error)
	Set(ctx context.Context, id string, data map[string]any, ttl time.Duration) error
	Delete(ctx context.Context, id string) error
	Regenerate(ctx context.Context, oldID string) (string, error)
}

// Config holds session configuration.
type Config struct {
	CookieName string
	Domain     string
	Path       string
	Secure     bool
	HTTPOnly   bool
	SameSite   http.SameSite
	TTL        time.Duration
}

// DefaultConfig returns production-safe session defaults.
func DefaultConfig() Config {
	return Config{
		CookieName: "oni_session",
		Path:       "/",
		HTTPOnly:   true,
		Secure:     true,
		SameSite:   http.SameSiteLaxMode,
		TTL:        2 * time.Hour,
	}
}

// Session represents a single user session.
type Session struct {
	ID    string
	data  map[string]any
	store Store
	cfg   Config
	dirty bool // true if data was modified (needs save)
	isNew bool
	w     http.ResponseWriter // from Start: Regenerate sets the new cookie before the handler writes
}

// Manager manages session lifecycle.
type Manager struct {
	store Store
	cfg   Config
}

// NewManager creates a session Manager.
func NewManager(store Store, cfg ...Config) *Manager {
	c := DefaultConfig()
	if len(cfg) > 0 {
		c = cfg[0]
	}
	return &Manager{store: store, cfg: c}
}

// Start reads or creates the session for the current request. A missing or
// expired session transparently creates a fresh one; a store failure (e.g. a
// transient backend outage) is returned as an error so callers don't silently
// log users out.
func (m *Manager) Start(ctx context.Context, r *http.Request, w http.ResponseWriter) (*Session, error) {
	cookie, err := r.Cookie(m.cfg.CookieName)
	if err != nil || cookie.Value == "" {
		return m.create(ctx, w)
	}

	data, err := m.store.Get(ctx, cookie.Value)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return m.create(ctx, w)
		}
		return nil, fmt.Errorf("session: load: %w", err)
	}
	if data == nil {
		// Legacy stores signal "not found" with (nil, nil).
		return m.create(ctx, w)
	}

	// Refresh the cookie's MaxAge now: Start runs before the handler writes,
	// whereas Save runs after the (unbuffered) response is already sent.
	setCookie(w, m.cfg, cookie.Value)
	return &Session{
		ID:    cookie.Value,
		data:  data,
		store: m.store,
		cfg:   m.cfg,
		w:     w,
	}, nil
}

func (m *Manager) create(ctx context.Context, w http.ResponseWriter) (*Session, error) {
	id, err := generateID()
	if err != nil {
		return nil, err
	}
	sess := &Session{
		ID:    id,
		data:  make(map[string]any),
		store: m.store,
		cfg:   m.cfg,
		isNew: true, // not dirty: an empty session is only stored once it gets data
		w:     w,
	}
	setCookie(w, m.cfg, id)
	return sess, nil
}

func setCookie(w http.ResponseWriter, cfg Config, id string) {
	http.SetCookie(w, &http.Cookie{
		Name:     cfg.CookieName,
		Value:    id,
		Path:     cfg.Path,
		Domain:   cfg.Domain,
		MaxAge:   int(cfg.TTL.Seconds()),
		Secure:   cfg.Secure,
		HttpOnly: cfg.HTTPOnly,
		SameSite: cfg.SameSite,
	})
}

// Save persists the session data to the store. Call this at the end of each
// request. The cookie is not set here (the response is usually already
// written by now); Start and Regenerate set it before the handler writes.
func (m *Manager) Save(ctx context.Context, _ http.ResponseWriter, sess *Session) error {
	if !sess.dirty {
		return nil
	}
	if err := m.store.Set(ctx, sess.ID, sess.data, m.cfg.TTL); err != nil {
		return fmt.Errorf("session: save: %w", err)
	}
	sess.dirty = false
	return nil
}

// Destroy deletes the session and clears the cookie.
func (m *Manager) Destroy(ctx context.Context, w http.ResponseWriter, sess *Session) error {
	if err := m.store.Delete(ctx, sess.ID); err != nil {
		return fmt.Errorf("session: destroy: %w", err)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     m.cfg.CookieName,
		Value:    "",
		Path:     m.cfg.Path,
		MaxAge:   -1,
		HttpOnly: true,
	})
	sess.data = nil
	return nil
}

// ─────────────────────────── Session data access ───────────────────

func (s *Session) Get(key string) (any, bool) {
	v, ok := s.data[key]
	return v, ok
}

func (s *Session) Set(key string, value any) {
	if s.data == nil {
		s.data = make(map[string]any)
	}
	s.data[key] = value
	s.dirty = true
}

func (s *Session) Delete(key string) {
	delete(s.data, key)
	s.dirty = true
}

func (s *Session) Has(key string) bool {
	_, ok := s.data[key]
	return ok
}

func (s *Session) Flash(key string, value any) {
	s.Set("_flash_"+key, value)
}

func (s *Session) GetFlash(key string) (any, bool) {
	v, ok := s.Get("_flash_" + key)
	if ok {
		s.Delete("_flash_" + key)
	}
	return v, ok
}

func (s *Session) IsNew() bool { return s.isNew }

// Regenerate rotates the session ID while preserving the session data. Call it
// on any privilege change — especially after login — to prevent session
// fixation, where an attacker fixes a victim's pre-auth session ID and reuses
// it once authenticated. The new cookie is set immediately (call Regenerate
// before writing the response); the data is persisted on the next Save.
func (s *Session) Regenerate(ctx context.Context) error {
	if s.store == nil {
		return fmt.Errorf("session: regenerate: no store bound to session")
	}
	newID, err := s.store.Regenerate(ctx, s.ID)
	if err != nil {
		return fmt.Errorf("session: regenerate: %w", err)
	}
	s.ID = newID
	s.dirty = true
	if s.w != nil {
		// Drop the cookie Start already queued so the client gets one
		// unambiguous Set-Cookie with the new ID.
		h := s.w.Header()
		h["Set-Cookie"] = slices.DeleteFunc(h["Set-Cookie"], func(v string) bool {
			return strings.HasPrefix(v, s.cfg.CookieName+"=")
		})
		setCookie(s.w, s.cfg, newID)
	}
	return nil
}

// ─────────────────────────── helpers ──────────────────────────────

func generateID() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

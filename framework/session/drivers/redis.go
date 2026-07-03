package drivers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/onipixel/oniworks/framework/session"
)

// redisKeyPrefix namespaces all session keys so they never collide with other
// framework users of the same Redis database (queue, cache, ...).
const redisKeyPrefix = "oni:session:"

// defaultRedisTTL mirrors the memory driver's fallback when the caller passes
// a non-positive TTL.
const defaultRedisTTL = 2 * time.Hour

// redisConn is the minimal command surface the Redis store needs. It exists so
// unit tests can substitute an in-memory fake without a live Redis server; the
// production implementation is a thin adapter over *redis.Client.
type redisConn interface {
	// Get returns the raw value for key. found=false (with nil error) means the
	// key does not exist; a non-nil error is a transport/server failure.
	Get(ctx context.Context, key string) (value string, found bool, err error)
	Set(ctx context.Context, key, value string, ttl time.Duration) error
	Del(ctx context.Context, key string) error
	// TTL returns the remaining time-to-live for key. Non-positive values mean
	// "unknown" (missing key or no expiry) and callers fall back to the default.
	TTL(ctx context.Context, key string) (time.Duration, error)
}

// goRedisConn adapts *redis.Client to redisConn.
type goRedisConn struct{ c *redis.Client }

func (g goRedisConn) Get(ctx context.Context, key string) (string, bool, error) {
	v, err := g.c.Get(ctx, key).Result()
	if errors.Is(err, redis.Nil) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

func (g goRedisConn) Set(ctx context.Context, key, value string, ttl time.Duration) error {
	return g.c.Set(ctx, key, value, ttl).Err()
}

func (g goRedisConn) Del(ctx context.Context, key string) error {
	return g.c.Del(ctx, key).Err()
}

func (g goRedisConn) TTL(ctx context.Context, key string) (time.Duration, error) {
	return g.c.PTTL(ctx, key).Result()
}

// Redis is a session store backed by Redis, suitable for multi-node
// deployments where sessions must be shared across processes.
//
// Sessions are stored as JSON under "oni:session:<id>" with a TTL equal to the
// session lifetime; every Save refreshes the TTL (sliding expiration). Note
// that JSON round-tripping means numeric session values come back as float64
// and concrete types are flattened to their JSON forms.
type Redis struct {
	conn   redisConn
	client *redis.Client // set when constructed from a real client; used by Close
}

// Compile-time interface check.
var _ session.Store = (*Redis)(nil)

// NewRedis creates a Redis session store from a Redis URL, e.g.
// "redis://:password@localhost:6379/0". The connection is established lazily
// on first use; an invalid URL fails immediately.
func NewRedis(url string) (*Redis, error) {
	opts, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("session: redis: parse url: %w", err)
	}
	return NewRedisFromClient(redis.NewClient(opts)), nil
}

// NewRedisFromClient wraps an existing go-redis client, letting applications
// share one client between sessions, cache, and queues.
func NewRedisFromClient(c *redis.Client) *Redis {
	return &Redis{conn: goRedisConn{c: c}, client: c}
}

// newRedisWithConn is the test seam: it builds a store over any redisConn.
func newRedisWithConn(conn redisConn) *Redis { return &Redis{conn: conn} }

// Close closes the underlying Redis client. It is safe to call on stores built
// via NewRedisFromClient too — only do so once the client is no longer shared.
func (r *Redis) Close() error {
	if r.client != nil {
		return r.client.Close()
	}
	return nil
}

func redisKey(id string) string { return redisKeyPrefix + id }

// Get returns the session data for id. A missing or expired key yields
// session.ErrNotFound (the Manager then issues a fresh session); transport
// errors are returned verbatim so callers can distinguish an outage from a
// logged-out user. Corrupt payloads are treated as not-found so a bad record
// self-heals into a fresh session instead of wedging the user.
func (r *Redis) Get(ctx context.Context, id string) (map[string]any, error) {
	raw, found, err := r.conn.Get(ctx, redisKey(id))
	if err != nil {
		return nil, fmt.Errorf("session: redis: get: %w", err)
	}
	if !found {
		return nil, session.ErrNotFound
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		return nil, session.ErrNotFound
	}
	return data, nil
}

// Set stores the session data as JSON with the given TTL, refreshing the
// expiry on every call (Manager.Save calls this with the session lifetime).
func (r *Redis) Set(ctx context.Context, id string, data map[string]any, ttl time.Duration) error {
	if ttl <= 0 {
		ttl = defaultRedisTTL
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("session: redis: encode: %w", err)
	}
	if err := r.conn.Set(ctx, redisKey(id), string(raw), ttl); err != nil {
		return fmt.Errorf("session: redis: set: %w", err)
	}
	return nil
}

// Delete removes the session. Deleting a non-existent session is not an error.
func (r *Redis) Delete(ctx context.Context, id string) error {
	if err := r.conn.Del(ctx, redisKey(id)); err != nil {
		return fmt.Errorf("session: redis: delete: %w", err)
	}
	return nil
}

// Regenerate rotates the session ID, preserving data and remaining TTL. The
// new session is stored BEFORE the old one is deleted: if the store fails
// midway, the data still exists under at least one ID instead of being lost
// (same ordering as the memory driver).
func (r *Redis) Regenerate(ctx context.Context, oldID string) (string, error) {
	newID, err := generateSessionID()
	if err != nil {
		return "", err
	}

	oldKey := redisKey(oldID)
	raw, found, err := r.conn.Get(ctx, oldKey)
	if err != nil {
		return "", fmt.Errorf("session: redis: regenerate: %w", err)
	}
	if found {
		ttl, err := r.conn.TTL(ctx, oldKey)
		if err != nil {
			// A transport failure must surface — silently guessing a TTL could
			// mask an outage mid-rotation.
			return "", fmt.Errorf("session: redis: regenerate: ttl: %w", err)
		}
		if ttl <= 0 {
			// Expired between Get and TTL, or a persistent key with no expiry —
			// fall back to a full lifetime rather than failing the rotation.
			ttl = defaultRedisTTL
		}
		if err := r.conn.Set(ctx, redisKey(newID), raw, ttl); err != nil {
			return "", fmt.Errorf("session: redis: regenerate: %w", err)
		}
	}
	if err := r.conn.Del(ctx, oldKey); err != nil {
		return "", fmt.Errorf("session: redis: regenerate: %w", err)
	}
	return newID, nil
}

package drivers

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/onipixel/oniworks/framework/queue"
)

const deadQueue = "oni:queue:dead"

// Redis is a Redis-backed queue driver: lists for ready jobs, a sorted set for
// delayed jobs, and a per-queue reservation set for in-flight jobs.
//
// Pop reserves rather than removes: the popped payload is atomically moved
// into a processing set scored by its visibility deadline. Ack/Release/Dead
// clear the reservation; if a worker crashes first, the reaper (run on every
// Pop) pushes the payload back onto the ready list once the deadline passes.
// This gives at-least-once delivery instead of losing jobs on crash.
type Redis struct {
	client *redis.Client

	// Visibility overrides DefaultVisibility when set.
	Visibility time.Duration
}

// NewRedis creates a Redis queue driver.
//
//	d := drivers.NewRedis("redis://localhost:6379")
func NewRedis(redisURL string) (*Redis, error) {
	opt, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("queue/redis: parse url: %w", err)
	}
	return &Redis{client: redis.NewClient(opt)}, nil
}

// NewRedisFromClient creates a Redis queue driver from an existing client.
func NewRedisFromClient(c *redis.Client) *Redis {
	return &Redis{client: c}
}

func redisKey(q string) string      { return "oni:queue:" + q }
func delayKey(q string) string      { return "oni:queue:" + q + ":delayed" }
func processingKey(q string) string { return "oni:queue:" + q + ":processing" }
func reservedKey(q string) string   { return "oni:queue:" + q + ":reserved" }

func (r *Redis) visibility() time.Duration {
	if r.Visibility > 0 {
		return r.Visibility
	}
	return DefaultVisibility
}

// promoteScript atomically moves due delayed jobs to the ready list. Because the
// whole script runs atomically in Redis, two workers cannot both promote the
// same job: only the EVAL whose ZREM actually removes the member performs the
// LPUSH, so a delayed job is enqueued exactly once.
var promoteScript = redis.NewScript(`
local items = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[1])
local moved = 0
for _, item in ipairs(items) do
  if redis.call('ZREM', KEYS[1], item) == 1 then
    redis.call('LPUSH', KEYS[2], item)
    moved = moved + 1
  end
end
return moved
`)

// popScript atomically pops the next ready payload and records its reservation
// (deadline in the processing zset, raw JSON in the reserved hash) so a crash
// between pop and ack cannot lose the job.
// KEYS: ready list, processing zset, reserved hash. ARGV: visibility deadline.
var popScript = redis.NewScript(`
local item = redis.call('RPOP', KEYS[1])
if not item then return false end
local id = cjson.decode(item)['id']
redis.call('ZADD', KEYS[2], ARGV[1], id)
redis.call('HSET', KEYS[3], id, item)
return item
`)

// reapScript atomically requeues reservations whose visibility deadline has
// passed (worker crashed or hung).
// KEYS: processing zset, reserved hash, ready list. ARGV: now.
var reapScript = redis.NewScript(`
local ids = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[1])
local moved = 0
for _, id in ipairs(ids) do
  if redis.call('ZREM', KEYS[1], id) == 1 then
    local item = redis.call('HGET', KEYS[2], id)
    if item then
      redis.call('LPUSH', KEYS[3], item)
      redis.call('HDEL', KEYS[2], id)
      moved = moved + 1
    end
  end
end
return moved
`)

// clearScript drops a reservation (used by Ack/Release/Dead).
// KEYS: processing zset, reserved hash. ARGV: payload ID.
var clearScript = redis.NewScript(`
redis.call('ZREM', KEYS[1], ARGV[1])
redis.call('HDEL', KEYS[2], ARGV[1])
return 1
`)

func (r *Redis) Push(ctx context.Context, q string, p *queue.Payload) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}

	if p.AvailableAt.After(time.Now()) {
		// Delayed job → sorted set, score = unix timestamp
		score := float64(p.AvailableAt.Unix())
		return r.client.ZAdd(ctx, delayKey(q), redis.Z{Score: score, Member: string(data)}).Err()
	}

	return r.client.LPush(ctx, redisKey(q), string(data)).Err()
}

func (r *Redis) Pop(ctx context.Context, q string) (*queue.Payload, error) {
	now := time.Now()

	// Requeue reservations abandoned by crashed workers, then promote any
	// delayed jobs that are now ready.
	r.reapExpired(ctx, q, now)
	r.promoteDelayed(ctx, q, now)

	deadline := strconv.FormatInt(now.Add(r.visibility()).Unix(), 10)
	val, err := popScript.Run(ctx, r.client,
		[]string{redisKey(q), processingKey(q), reservedKey(q)}, deadline).Text()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var p queue.Payload
	if err := json.Unmarshal([]byte(val), &p); err != nil {
		return nil, err
	}
	return &p, nil
}

func (r *Redis) promoteDelayed(ctx context.Context, q string, now time.Time) {
	_ = promoteScript.Run(ctx, r.client,
		[]string{delayKey(q), redisKey(q)}, strconv.FormatInt(now.Unix(), 10)).Err()
}

func (r *Redis) reapExpired(ctx context.Context, q string, now time.Time) {
	_ = reapScript.Run(ctx, r.client,
		[]string{processingKey(q), reservedKey(q), redisKey(q)},
		strconv.FormatInt(now.Unix(), 10)).Err()
}

// clearReservation drops p's in-flight tracking entry.
func (r *Redis) clearReservation(ctx context.Context, p *queue.Payload) {
	_ = clearScript.Run(ctx, r.client,
		[]string{processingKey(p.Queue), reservedKey(p.Queue)}, p.ID).Err()
}

func (r *Redis) Ack(ctx context.Context, p *queue.Payload) error {
	return clearScript.Run(ctx, r.client,
		[]string{processingKey(p.Queue), reservedKey(p.Queue)}, p.ID).Err()
}

func (r *Redis) Dead(ctx context.Context, p *queue.Payload) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	r.clearReservation(ctx, p)
	return r.client.LPush(ctx, deadQueue, string(data)).Err()
}

func (r *Redis) Release(ctx context.Context, p *queue.Payload, delay time.Duration) error {
	p.AvailableAt = time.Now().Add(delay)
	r.clearReservation(ctx, p)
	return r.Push(ctx, p.Queue, p)
}

// DeadLetters returns up to n dead-lettered payloads.
func (r *Redis) DeadLetters(ctx context.Context, n int64) ([]*queue.Payload, error) {
	items, err := r.client.LRange(ctx, deadQueue, 0, n-1).Result()
	if err != nil {
		return nil, err
	}
	out := make([]*queue.Payload, 0, len(items))
	for _, item := range items {
		var p queue.Payload
		if err := json.Unmarshal([]byte(item), &p); err == nil {
			out = append(out, &p)
		}
	}
	return out, nil
}

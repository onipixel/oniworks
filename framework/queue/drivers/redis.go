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
// This gives at-least-once delivery instead of losing jobs on crash. Attempts
// are counted in Redis at Pop (a per-queue ":attempts" hash cleared by
// Ack/Dead), so a job that crashes its worker still hits MaxAttempts.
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
func attemptsKey(q string) string   { return "oni:queue:" + q + ":attempts" }

func (r *Redis) visibility() time.Duration {
	if r.Visibility > 0 {
		return r.Visibility
	}
	return DefaultVisibility
}

// promoteScript atomically moves due delayed jobs to the ready list, at most 100
// per call so a burst cannot block the shared Redis (each Pop moves more). Because the
// whole script runs atomically in Redis, two workers cannot both promote the
// same job: only the EVAL whose ZREM actually removes the member performs the
// LPUSH, so a delayed job is enqueued exactly once.
var promoteScript = redis.NewScript(`
local items = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[1], 'LIMIT', 0, 100)
local moved = 0
for _, item in ipairs(items) do
  if redis.call('ZREM', KEYS[1], item) == 1 then
    redis.call('LPUSH', KEYS[2], item)
    moved = moved + 1
  end
end
return moved
`)

// popScript atomically pops the next ready payload, records its reservation
// (deadline in the processing zset, raw JSON in the reserved hash) so a crash
// between pop and ack cannot lose the job, and counts the attempt in Redis so
// a job that kills its worker still uses up its attempts.
// KEYS: ready list, processing zset, reserved hash, attempts hash. ARGV: visibility deadline.
var popScript = redis.NewScript(`
local item = redis.call('RPOP', KEYS[1])
if not item then return false end
local id = cjson.decode(item)['id']
redis.call('ZADD', KEYS[2], ARGV[1], id)
redis.call('HSET', KEYS[3], id, item)
return {item, redis.call('HINCRBY', KEYS[4], id, 1)}
`)

// reapScript atomically requeues reservations whose visibility deadline has
// passed (worker crashed or hung), at most 100 per call.
// KEYS: processing zset, reserved hash, ready list. ARGV: now.
var reapScript = redis.NewScript(`
local ids = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[1], 'LIMIT', 0, 100)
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

func (r *Redis) Push(ctx context.Context, q string, p *queue.Payload) error {
	return push(ctx, r.client, q, p)
}

// push queues p's enqueue command on c.
func push(ctx context.Context, c redis.Cmdable, q string, p *queue.Payload) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}

	if p.AvailableAt.After(time.Now()) {
		// Delayed job → sorted set, score = unix timestamp
		score := float64(p.AvailableAt.Unix())
		return c.ZAdd(ctx, delayKey(q), redis.Z{Score: score, Member: string(data)}).Err()
	}

	return c.LPush(ctx, redisKey(q), string(data)).Err()
}

func (r *Redis) Pop(ctx context.Context, q string) (*queue.Payload, error) {
	now := time.Now()

	// Requeue reservations abandoned by crashed workers, then promote any
	// delayed jobs that are now ready.
	r.reapExpired(ctx, q, now)
	r.promoteDelayed(ctx, q, now)

	deadline := strconv.FormatInt(now.Add(r.visibility()).Unix(), 10)
	res, err := popScript.Run(ctx, r.client,
		[]string{redisKey(q), processingKey(q), reservedKey(q), attemptsKey(q)}, deadline).Slice()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var p queue.Payload
	if err := json.Unmarshal([]byte(res[0].(string)), &p); err != nil {
		return nil, err
	}
	// The Redis counter is authoritative; max() keeps counts of jobs released
	// before the counter existed (upgrade from an older version).
	p.Attempts = max(p.Attempts+1, int(res[1].(int64)))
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

// clearReservation queues the commands dropping p's in-flight tracking entry.
// Callers run it in the same MULTI/EXEC as the requeue/dead-letter push, so a
// crash or failover can never clear the reservation without the push landing.
func clearReservation(ctx context.Context, tx redis.Pipeliner, p *queue.Payload) {
	tx.ZRem(ctx, processingKey(p.Queue), p.ID)
	tx.HDel(ctx, reservedKey(p.Queue), p.ID)
}

func (r *Redis) Ack(ctx context.Context, p *queue.Payload) error {
	_, err := r.client.TxPipelined(ctx, func(tx redis.Pipeliner) error {
		clearReservation(ctx, tx, p)
		tx.HDel(ctx, attemptsKey(p.Queue), p.ID)
		return nil
	})
	return err
}

func (r *Redis) Dead(ctx context.Context, p *queue.Payload) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = r.client.TxPipelined(ctx, func(tx redis.Pipeliner) error {
		tx.LPush(ctx, deadQueue, string(data))
		tx.LTrim(ctx, deadQueue, 0, maxDead-1)
		clearReservation(ctx, tx, p)
		tx.HDel(ctx, attemptsKey(p.Queue), p.ID)
		return nil
	})
	return err
}

// Release requeues p and stores p.Attempts as its attempt counter, so the next
// Pop continues from it.
func (r *Redis) Release(ctx context.Context, p *queue.Payload, delay time.Duration) error {
	p.AvailableAt = time.Now().Add(delay)
	_, err := r.client.TxPipelined(ctx, func(tx redis.Pipeliner) error {
		if err := push(ctx, tx, p.Queue, p); err != nil {
			return err
		}
		clearReservation(ctx, tx, p)
		tx.HSet(ctx, attemptsKey(p.Queue), p.ID, p.Attempts)
		return nil
	})
	return err
}

// DeadLetters returns up to n dead-lettered payloads, newest first (the list
// keeps the newest maxDead).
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

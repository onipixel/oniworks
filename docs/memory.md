# Oni Memory — Distributed In-Memory Database

Oni Memory is a full distributed in-memory KV store with TTL, pub/sub, atomic operations, and cross-node synchronization. It is built directly into OniWorks — no Redis required by default.

## What It's For

| Use case | Example key |
|----------|-------------|
| Sessions | `session:<id>` |
| Cache | `user:<id>:profile` |
| Realtime state | `user:<id>:status` |
| Presence | `presence:chat.room1:<connID>` |
| Rate limiting | `rl:<ip>` |
| Feature flags | `flag:dark-mode` |
| Pub/Sub event bus | `notify:<userID>` |

> **Note:** Oni Memory is an enhancer, not a replacement for PostgreSQL. Use it for speed-critical, ephemeral, or realtime state. Persist truth to the database.

## Setup

```go
mem := memory.New(memory.Options{
    NodeID:      "node-1",              // unique per node, stable across restarts (warns if empty with gossip/Redis)
    BindAddr:    ":7946",               // TCP gossip address
    Peers:       []string{"node-2@10.0.0.2:7946"}, // other nodes: "id@host:port" (or plain "host:port")
    Persist:     true,                  // snapshot to disk
    SnapshotPath: "./storage/mem.snap",
    GracefulSave: true,                 // save on SIGTERM
})
```

## KV Operations

```go
// Set with TTL (0 = no expiry)
mem.Set("session:abc123", sessionData, 30*time.Minute)

// Get
val, ok := mem.Get("session:abc123")

// Atomic increment: cluster-wide, increments on every node add up
n := mem.Incr("counter:page_views")

// Remaining lifetime (ok=false if absent/expired; 0 = no expiry)
ttl, ok := mem.TTL("session:abc123")

// Delete
mem.Delete("session:abc123")
```

## Pub/Sub

```go
// Subscribe
cancel := mem.Subscribe("orders.*", func(topic string, payload any) {
    fmt.Println("new order:", topic, payload)
})
defer cancel()  // unsubscribe

// Publish (fan-out to all subscribers, including cross-node)
mem.Publish("orders.created", order)
```

Wildcards: `*` matches one segment, `**` matches any depth.

## Cross-Node Sync

By default, Oni Memory uses a built-in TCP gossip protocol for cross-node sync. Set/Delete/Expire/Publish operations are broadcast to all peers.

**Conflict resolution:** Last-write-wins with vector clocks for values.
Counters (`Incr`/`IncrBy`/`Decr`) are a PN-counter instead, so increments made
concurrently on different nodes add up rather than overwrite each other.

**Catch-up:** when a peer link comes up (a restart, a network blip, a dropped
slow peer), the dialing node streams its full state to the other side, so a
node that missed writes converges without waiting for them to be rewritten.
See [scaling.md](scaling.md) for the limits.

### Optional: Use Redis for sync

If you prefer Redis pub/sub for cross-node sync (e.g., you already run Redis):

```go
mem := memory.New(memory.Options{
    RedisURL: "redis://localhost:6379",  // enables Redis sync adapter
    // BindAddr and Peers are ignored when RedisURL is set
})
```

Counters work the same over Redis. Catch-up does not: Redis pub/sub has no
per-peer link, so a node only sees writes made while it is connected.

## Locks and Compare-and-Swap

Coordinated keys are correct across the whole cluster: with `id@addr` peers
they go through a consensus log (see [scaling.md](scaling.md)); on a single
node they run locally with the same results. They live apart from
`Set`/`Get` keys.

```go
// A lock with a lease. It frees itself 30s after the last grant/Renew if the
// holder dies; ErrLocked if someone else holds it.
lease, err := mem.Lock(ctx, "billing:nightly", 30*time.Second)
if errors.Is(err, memory.ErrLocked) {
    return nil
}
defer lease.Unlock(ctx)

// The fencing token only ever increases. Pass it to what the lock protects so
// a holder that paused past its TTL can't write after a newer holder:
db.Exec("UPDATE jobs SET ... WHERE fence < $1", lease.Token())
_ = lease.Renew(ctx, 30*time.Second) // ErrLeaseLost if it already expired

// Versioned compare-and-swap: 0 means "must not exist yet".
ok, version, err := mem.CompareAndSwapCtx(ctx, "cfg:theme", 0, "dark", 0)
ok, version, err = mem.CompareAndSwapCtx(ctx, "cfg:theme", version, "light", 0)

// Linearizable read: reflects every write committed anywhere before the call.
value, version, found, err := mem.CGet(ctx, "cfg:theme")

// One run per scheduled tick across the cluster:
sched.WithLock(mem.SchedulerLock())
```

In a cluster these need a majority of nodes and return `memory.ErrNoQuorum`
otherwise. A store syncing without node IDs (or through Redis) returns
`memory.ErrNotClustered`: a node-local lock there would protect nothing.
Values must be gob-encodable (strings, numbers, bools, `time.Time`, slices and
maps of those, or types you `gob.Register`) and at most 4 MiB encoded
(`memory.ErrTooLarge`): every command crosses the network in one message.

## Snapshot & Restore

On graceful shutdown, Oni Memory writes a snapshot to `SnapshotPath`. On next startup it restores automatically, including counter state and the node's vector clock (so a restarted cluster node's new writes still win over its old ones). A clustered node skips a snapshot older than 24 hours and catches up from its peers instead:

```go
mem := memory.New(memory.Options{
    Persist:     true,
    SnapshotPath: "./storage/mem.snap",
    GracefulSave: true,
})
```

## Eviction

Expired keys are lazily removed on access and periodically cleaned up:

```go
mem := memory.New(memory.Options{
    MaxKeys:       100_000,          // cap total keys
    EvictInterval: 5 * time.Minute, // how often to run eviction
})
```

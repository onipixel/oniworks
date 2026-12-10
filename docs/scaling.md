# Scaling OniWorks Horizontally

OniWorks is memory-first: a single node needs no external services. When you
grow past one node, you choose a sync transport per concern. This guide covers
the two supported topologies and what changes in each subsystem.

## The short version

| Concern | Single node (default) | Multi-node option A: gossip | Multi-node option B: Redis |
|---|---|---|---|
| Oni Memory (KV + pub/sub) | in-process | built-in gossip cluster | `memory.Options{RedisURL}` |
| Realtime broadcasts | in-process | rides on the store's transport | rides on the store's transport |
| Sessions | `drivers.NewOniMemory(mem)` | `drivers.NewOniMemory(mem)` — shared, no sticky LB | `drivers.NewRedis(url)` — shared, no sticky LB |
| Queue | `drivers.NewMemory()` (per-node) | `drivers.NewOniMemory(mem)` — shared, at-least-once (needs `id@addr` peers) | `drivers.NewRedis(url)` — shared, at-least-once |
| Rate limiting | per-node windows | per-node windows | per-node windows (shared limiter is a roadmap item) |
| Locks / CAS | `mem.Lock`, `mem.CompareAndSwapCtx` (local) | same API, through the consensus log (needs `id@addr` peers) | not available (no consensus log) |
| Scheduler | runs every job | `sched.WithLock(mem.SchedulerLock())` | one node, or `WithLock` (SET NX PX) |

Gossip suits small clusters (2–5 nodes) with no extra infrastructure. Redis
suits anything larger, mixed platforms, or when you already run Redis.

## Option A — Gossip cluster (no external services)

Each node lists its peers as `"<nodeID>@<host:port>"` and shares a secret.
Peering is directional: for a full mesh, every node lists every other node.
The easiest setup is one identical list on every node, self included (a node
skips its own entry), with only `NodeID` differing:

```go
var cluster = []string{
    "node-1@10.0.0.1:7946",
    "node-2@10.0.0.2:7946",
    "node-3@10.0.0.3:7946",
}

mem := memory.New(memory.Options{
    NodeID:       os.Getenv("NODE_ID"), // "node-1" on the first machine, ...
    BindAddr:     "0.0.0.0:7946",
    Peers:        cluster,
    GossipSecret: os.Getenv("GOSSIP_SECRET"), // unauthenticated (with a loud warning) if empty
})
hub := realtime.New(realtime.Options{Memory: mem})
```

On connect, after authentication, nodes exchange IDs and refuse the link (with
an error in the log) when two nodes share a `NodeID`, when the node answering
an address isn't the one configured for it, or when their member lists
differ. A misconfigured node is kept out instead of corrupting data. Plain
`"host:port"` entries still work, but they skip the address check and can't
be used for coordination.

The peer list is also who may connect. A node hangs up, before the handshake,
on any connection that does not come from an address its `Peers` entries
resolve to, and with IDs it refuses a node whose own ID is not on the list.
If nodes reach each other through NAT or a proxy, list the address the other
nodes see.

Treat the cluster port as private all the same. The secret is checked when a
link is set up, but the traffic on it afterwards is neither encrypted nor
signed, and whoever controls a link controls the store: sessions, the queue
and realtime broadcasts ride on it. Keep it on a private network or a VPN,
and use a long random secret.

With IDs on every entry, the nodes also run a consensus log (Raft) for
coordinated operations: cluster-wide locks and compare-and-swap, the next
release's API. It lives in `Options.DataDir` (default
`storage/oni-memory/<NodeID>`), which must survive restarts: a node that loses
it must not rejoin as if nothing happened. Coordination needs a majority, so
use 3 nodes (5 to survive two failures); the gossip KV, counters and pub/sub
keep working on any side of a partition regardless.

What you get:

- **KV replication** — last-writer-wins via vector clocks; deletes carry
  tombstones so a reordered update cannot resurrect a deleted key.
- **Cluster-wide counters** — `Incr`/`IncrBy`/`Decr` are a PN-counter: each
  node counts in its own slot and peers merge by per-node max, so concurrent
  increments on every node add up exactly (1000 `Incr` on each of 2 nodes
  reads 2000 everywhere). `Set` or `Delete` resets a counter; if a reset races
  with increments on another node, the reset wins. A counter's TTL is kept by
  `Incr` and can be extended cluster-wide with `Expire`, not removed.
- **Cluster locks and CAS** — with `id@addr` peers, `mem.Lock` (leases with
  fencing tokens), `mem.CompareAndSwapCtx` (versioned) and `mem.CGet`
  (linearizable reads) go through a Raft log: one winner per lock even across
  partitions, and a lock survives its leader's death. A dead holder's lease
  frees itself after its TTL; expiry is decided by the leader's monotonic
  clock and written into the log, so clock skew can't end a lease early.
- **Catch-up on reconnect** — whenever a link comes up, the dialing node
  streams its full state (values, counters, delete tombstones) before any new
  delta, so a peer that was down or partitioned converges without waiting for
  the next write. Every node dials every peer, so both sides catch up.
- **Cross-node broadcasts** — `hub.Broadcast` on node 2 reaches websocket
  clients on node 1 (covered by `framework/realtime/multinode_test.go`).
- **Cross-node presence** — `hub.Members("chat.room1")` counts members from
  every node; presence entries are refreshed from each connection's ping
  cycle.
- **Backpressure** — each peer has one writer goroutine with a bounded queue
  and write deadlines; a stuck peer is dropped and re-dialed, never leaked.

Limits to respect:

- Coordinated operations (`Lock`, `CompareAndSwapCtx`, `CGet`, `CDelete`)
  need a majority: on the minority side of a partition, or with too many nodes
  down, they return `ErrNoQuorum` rather than guess. Everything else keeps
  working. The plain `CompareAndSwap` stays node-local by design (it can't
  report a missing majority); use `CompareAndSwapCtx` across nodes.
- The **Oni Memory queue driver** (`queuedrivers.NewOniMemory(mem)`) gives
  all nodes one shared queue through the consensus log: each job goes to
  exactly one worker cluster-wide, attempts are counted inside `Pop` (a job
  that keeps crashing its worker is dead-lettered after `MaxAttempts`), and a
  reservation not settled within its visibility timeout comes back. Each
  reservation carries a token, so a worker that overran its timeout gets
  `memory.ErrReservationLost` from `Ack` instead of clearing the next
  worker's reservation. Idle polling stays local; only a `Pop` that sees a
  ready job pays for a consensus round. Limits: one job (or coordinated
  value) can be at most 4 MiB (`memory.ErrTooLarge`; store big blobs
  elsewhere and queue a reference), and the whole backlog lives in memory on
  every node and in the coordination snapshot, which a lagging node receives
  in 4 MiB chunks up to 1 GiB.
- After the leader dies, a call that was forwarded to it waits out its context
  deadline before the caller can retry on the new leader; keep lease TTLs
  comfortably above your call timeouts.
- Clocks: lease and visibility timeouts are durations timed by the leader, so
  nodes whose clocks disagree stay safe. A queued job's availability time is
  compared with the popping node's clock, though: a job pushed by a node
  whose clock is ahead waits that much longer on the others. Keep nodes on
  NTP.
- Gossip is eventually consistent: reads on a node can lag a write elsewhere
  by the network delay.
- Delete tombstones live 24 hours (or until the deleted key's own TTL, if
  sooner). A node cut off for longer than that could push back keys deleted
  meanwhile, so a node restarting from a snapshot older than 24 hours skips the
  snapshot and catches up from its peers instead. A node partitioned (but
  running) for more than 24 hours should be restarted without its snapshot.
- Catch-up sends the full state on every reconnect; it is sized for the
  thousands-to-tens-of-thousands of keys a session/presence/counter workload
  holds, not for millions.
- Sessions are shared with `drivers.NewOniMemory(mem)`: every session
  replicates to every node, so any node serves any request (no sticky load
  balancer). Replication is asynchronous; a request reaching another node
  within the replication delay (sub-millisecond on a LAN, far shorter than a
  login redirect round trip) sees the previous session state. Session values
  must be types the store can gob-encode (strings, numbers, bools,
  `time.Time`, `[]string`, `map[string]string`, nested `map[string]any`/`[]any`
  of those) unless you `gob.Register` them.

## Option B — Redis transport

Point the store at Redis instead of configuring peers:

```go
mem := memory.New(memory.Options{
    NodeID:   "node-1",
    RedisURL: os.Getenv("REDIS_URL"),
})
sessions := session.NewManager(mustRedis(sessiondrv.NewRedis(os.Getenv("REDIS_URL"))))
qdriver, _ := queuedrivers.NewRedis(os.Getenv("REDIS_URL"))
```

- KV deltas and broadcasts fan out through Redis pub/sub; origin node IDs
  prevent self-echo, and clocks ride along so LWW still holds.
- The **Redis session driver** shares sessions through Redis instead of the
  memory store. A Redis outage surfaces as an error, not a mass logout.
- The **Redis queue driver** gives all nodes one shared queue with
  at-least-once delivery: `Pop` reserves into a processing set, `Ack` clears
  it, and a reaper requeues work abandoned by a crashed worker after its
  visibility timeout. Attempts are counted in Redis at `Pop`, so a job that
  keeps crashing its worker is dead-lettered after `MaxAttempts`. A job's
  `Handle` must return once its `ctx` is done: one that outlives the
  visibility timeout is redelivered to another worker. A job interrupted by
  `Stop` is requeued without using an attempt, an unknown job class (old
  worker, new job mid-deploy) is retried rather than dead-lettered, and the
  dead-letter list keeps the newest 10,000 entries.
- The **scheduler** runs every job in every process that calls `Start`. Run it
  on one node, or give it a shared lock so each tick runs once cluster-wide:

```go
sched.WithLock(func(ctx context.Context, key string, ttl time.Duration) (bool, error) {
    return rdb.SetNX(ctx, "oni:sched:"+key, 1, ttl).Result() // SET NX PX
})
```

## Client behavior across nodes

The `@oniworks/socket` client dedupes events by ID and, after reconnecting,
re-subscribes and sends `oni:resume` with its last event ID. Replay buffers are
**per node**: each node buffers the events it delivered, local or remote, so a
node that was up when an event was broadcast can replay it. Event IDs start
with the origin node's wall-clock milliseconds, so keep node clocks in sync
(NTP): a remote event stamped earlier than the client's last ID is not replayed.
After a reconnect that lands on a different node, treat the resume as
best-effort and refetch authoritative state over HTTP.

## Verifying a deployment

- `framework/realtime/multinode_test.go` is the reference wiring: two stores,
  two hubs, cross-node broadcast delivered exactly once, presence visible from
  both nodes. Run it with `go test ./framework/realtime/ -run MultiNode -v`.
- `go run ./testing/stress --skip-db` exercises the router, memory store, and
  websocket hub of one node under load; run it against your build before and
  after topology changes. CI runs a 2-second smoke of the same suite.

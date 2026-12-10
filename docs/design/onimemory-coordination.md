# Design: cluster-wide CAS, locks and leases in Oni Memory

Status: **implemented** (phases 1–5 on main). Changes from this draft made
during implementation: CAS compares versions only (`CompareAndSwapCtx(ctx,
key, expectVersion, value, ttl)`; comparing arbitrary decoded values was
fragile); `CDelete` was added; a store syncing without node IDs returns
`ErrNotClustered`; a renew keeps the fencing token but re-arms the TTL with a
new "armed" index, and expire commands carry the arming they end, so an
expiry proposed just before a renew can't free the renewed lease; CAS never
overwrites a held lock. Added later: an Oni Memory queue driver on the same
log; append batches bounded by bytes (1 MiB) as well as count; commands
capped at 4 MiB (`ErrTooLarge`); snapshot messages over 4 MiB sent in chunks
(reassembled up to 1 GiB); the step-5 chaos test on real processes
(`TestChaosCluster`, run in CI), without Docker and without clock skew, see
§11.

Step 3 of the "Oni Memory replaces Redis" plan ·
Depends on: gossip transport, cluster counters, catch-up (all on `main`).

## 1. Goal

Give a clustered Oni Memory the operations that cannot be eventually
consistent, without any external service:

- `CAS` — compare-and-swap that is correct across nodes.
- `Lock` — a named lock with a lease (TTL) and a **fencing token**.
- The foundation for step 4: the scheduler's `WithLock` and an Oni Memory
  queue driver (an atomic cluster-wide `Pop`).

Target deployment: 3–5 nodes, static membership from config, LAN latency.

Non-goals: dynamic membership (adding/removing nodes at runtime), WAN
clusters, replacing the gossip KV. Plain `Set`/`Get`, counters and pub/sub
stay on gossip: always available, eventually consistent.

## 2. Why gossip can't do this

Gossip is last-writer-wins. Two nodes on opposite sides of a partition can
both read "unlocked", both write "locked by me", and both succeed; the merge
afterwards picks one, but both callers already ran the critical section.
No amount of clock or merge logic fixes that: a correct lock needs a single
authority, and surviving the loss of that authority needs a **majority**
(CAP: during a partition, the minority side must refuse rather than guess).

## 3. Options

| | A. Owner per key (earlier sketch) | B. Raft via `go.etcd.io/raft/v3` | C. Our own consensus |
|---|---|---|---|
| Normal path | key's owner applies op | leader applies op after majority ack | same as B |
| Owner/leader dies | replica takes over — needs majority-granted leases, terms, and log catch-up to not lose acked writes | built in (elections, log matching) | we write it |
| Correctness risk | high: failover *is* consensus, written by us | low: same core as etcd, CockroachDB, TiKV | highest unless proven by simulation; mitigated by §11 |
| Code we write | ~1.5k lines, subtle | ~800 lines: transport, WAL, state machine | ~2.5k lines + simulator and invariant checkers |
| New dependencies | none | `gogo/protobuf`, `golang/protobuf` (small, pure Go) | none |
| Load spread | per key | one leader handles all coordination ops | one leader |

**Decision: C — our own Raft, dependency-free.** The framework's point is
no extra moving parts, and owning the consensus code means owning its
behavior. Option A is rejected because done correctly its failover *is*
consensus. Option B's design is the model we follow: the consensus core is
a pure state machine (no goroutines, network, or disk inside), driven by
`Step(msg)`, `Tick()` and a `Ready` batch of things to persist, send and
apply.

Scope, kept deliberately small:

- One Raft group, static membership (no joint consensus or config changes).
- Leader election with **PreVote** (a rejoining node can't bump terms and
  disrupt a healthy leader) and **CheckQuorum** (a leader that loses its
  majority steps down instead of serving stale reads).
- Log replication with batching and pipelining, conflict truncation, and
  "commit only entries from the current term" (Figure 2's commit rule).
- Snapshots + `InstallSnapshot` for followers that fall behind compaction.
- ReadIndex for linearizable reads.

Correctness comes from testing, not hope (§11): a seeded deterministic
simulator, plus safety invariants checked after every simulated step. The
simulator and checkers are part of the deliverable, not extras.

One leader serving every coordination op is not a bottleneck at the target
size: locks, CAS and queue pops are thousands per second, not millions, and
gossip still serves the hot path (`Get`/`Set`/`Incr`/pub/sub). If one leader
ever becomes the limit, the same code shards into N Raft groups by key hash.

## 4. Membership and identity

Raft needs every node to agree on the member set and on stable IDs.
Today `Peers` holds only addresses, and the handshake doesn't exchange
node IDs.

- `Peers` entries become `"<nodeID>@<host:port>"`. Plain `"<host:port>"`
  still works for gossip-only clusters (coordination disabled).
- Coordination is on when every peer has an ID. Members = `NodeID` + peers.
- After the HMAC handshake, both sides send a **hello** frame: node ID and a
  hash of the sorted member list. A mismatch (wrong ID for that address,
  different member list) is logged and the link refused, so a misconfigured
  node can never join elections.
- Raft's `uint64` IDs are derived as FNV-64 of the node ID (collision check at
  startup).

## 5. Transport

- Raft messages ride the existing authenticated links as a new gossip
  message type `"raft"` carrying the marshalled `raftpb.Message`.
- Each node sends only on its outbound link to a peer (as today). Raft
  tolerates loss and reordering, so the "drop a stuck peer" overflow policy
  stays: Raft retransmits.
- Raft traffic gets its own small queue per peer, so a burst of KV deltas
  can't delay heartbeats and trigger spurious elections.
- Raft snapshots (state machine images for a follower that fell far behind)
  are sent in chunks of at most 4 MiB, under the existing 8 MiB frame cap.

## 6. State machine

Coordinated keys live in their own namespace inside the Raft state machine,
**not** in the gossip KV. Mixing last-writer-wins and linearizable writes on
one key would make both guarantees meaningless.

```go
type coordEntry struct {
    Value    any
    Version  uint64        // Raft index of the last write = fencing token
    TTL      time.Duration // 0 = none
    Holder   string        // lock holder (opaque client ID), "" for plain CAS keys
}
```

Commands (each a Raft log entry, applied in log order on every node):

| Command | Effect |
|---|---|
| `cas(key, expectVersion or expectValue, value, ttl)` | write if the condition holds; returns new version |
| `lock(key, holder, ttl)` | grant if free or expired; version = fencing token |
| `renew(key, holder, token, ttl)` | extend if still held with that token |
| `unlock(key, holder, token)` | release if still held with that token |
| `expire(key, version)` | proposed by the leader when its local deadline passes |
| `delete(key)` | remove |

**Time.** Wall clocks never decide expiry, because they skew. Each node
tracks a key's deadline as *local monotonic apply time + TTL*. Only the
leader acts on it, by proposing an `expire` command. So expiry is itself a
log entry, and every node agrees on exactly when a lock became free. A new
leader starts deadlines from its own apply times. Those are later than the
old leader's, so a lease can only run long, never end early, which is the
safe direction.

**Fencing.** A lock's token is the Raft index of its grant, which only ever
increases. A holder that pauses past its TTL (GC, VM freeze) may still
*think* it holds the lock. Passing the token to whatever it protects (e.g.
`UPDATE ... WHERE fence < $token`) makes the stale holder's writes fail.

## 7. API

New methods, all with `ctx` and an error, because a coordinated op can fail
for lack of quorum. The existing `CompareAndSwap(key, old, new, ttl) bool`
cannot report that (on a partition it would have to return `false`, which
reads as "someone else holds it"), so it stays node-local and its doc says
so. The cluster version is `CompareAndSwapCtx`: the `ctx` makes the
difference visible at the call site.

```go
ok, ver, err := mem.CompareAndSwapCtx(ctx, "cfg:theme", oldVer, "dark", 0)

lease, err := mem.Lock(ctx, "job:billing", 30*time.Second)
if errors.Is(err, memory.ErrLocked) { /* someone else holds it */ }
defer lease.Unlock(ctx)
token := lease.Token()          // fencing token
err = lease.Renew(ctx, 30*time.Second)

v, ver, ok, err := mem.CGet(ctx, "cfg:theme") // linearizable read (ReadIndex)

memory.ErrNoQuorum   // this node can't reach a majority
memory.ErrNotClustered // coordination not configured (single node: ops run locally)
```

On a single node (no peers), the same API runs on a local state machine.
App code doesn't change when a second node is added.

Scheduler: `sched.WithLock(mem.SchedulerLock())`, a ready-made adapter.
Queue (step 4): `queue/drivers.NewOniMemory(mem)` built on the same state
machine (push/pop/ack/release as commands).

## 8. Durability (WAL)

Raft is only safe if a node remembers its vote and log across restarts.
A node that restarts empty can vote twice in one term and elect two leaders.
So coordination **requires a data directory**:

- `memory.Options.DataDir` (default `storage/oni-memory/`).
- Append-only WAL file: `HardState` + log entries, `fsync` per ready batch,
  so one fsync covers many proposals.
- Periodic state-machine snapshot, then compaction of the WAL behind it.
- The gossip KV snapshot (`Persist`) is unchanged and independent.

No `DataDir` writable means coordination refuses to start, with a clear error.

## 9. Failure behavior

| Situation | Coordinated ops | Gossip KV / counters / pub/sub |
|---|---|---|
| Leader crashes (3 nodes) | unavailable for one election (~1–2 s), then resume; no acked write lost | unaffected |
| Partition 2 / 1 | majority side elects a leader and continues; minority side returns `ErrNoQuorum` | both sides keep working, converge after heal |
| 2-node cluster, one down | `ErrNoQuorum` (majority of 2 is 2) | unaffected |
| All nodes restart | state recovered from WAL; leases restart conservatively (run long) | catch-up + snapshots as today |
| Clock skew between nodes | no effect on correctness (monotonic, leader-driven expiry) | unchanged |
| Long GC pause on a lock holder | lease may expire; fencing token stops its stale writes | n/a |

**Two-node clusters** can't fail over coordination. That's inherent, not a
gap in this design. The docs will say "use 3 nodes for coordination". A third
node can be a tiny voter-only process (no HTTP traffic).

## 10. Performance expectations (to verify by benchmark)

- Write path: client → leader (forward if needed) → append + fsync → majority
  ack → apply. About 1 LAN round trip plus one fsync: roughly 1–3 ms each, and
  with batching 5–20k ops/s on NVMe.
- Reads with `CGet`: ReadIndex, 1 round trip, no fsync.
- Zero cost when unused: no coordination calls means only Raft heartbeats
  (a few small frames per second).

## 11. Testing

All dependency-free (no porcupine; the checkers are ours).

- **Deterministic simulator** (the core of the plan): 3–5 Raft cores in one
  process on a simulated network and clock, driven by a seed. Faults: drop,
  duplicate, reorder and delay messages; partitions (symmetric and
  one-way); crash and restart from persisted state; slow disks. CI runs
  thousands of seeds per push; a failing seed reproduces exactly.
- **Invariants checked after every simulated step:**
  - election safety: at most one leader per term;
  - log matching: equal (index, term) implies identical prefixes;
  - leader completeness / state machine safety: a committed entry is never
    lost or changed, and every node applies the same commands in order;
  - lock safety: never two holders of one lock at the same simulated time;
  - fencing tokens strictly increase per lock;
  - liveness (separately): with a majority connected and messages flowing,
    a leader is elected and proposals commit within a bound.
- **Unit:** state machine commands (expiry, fencing, CAS versions) as table
  tests; WAL torn-write and CRC recovery.
- **Real cluster:** 3 stores on loopback, kill the leader mid-lock, partition
  via a test hook in the transport.
- **Chaos (step 5):** 3 processes in Docker with `tc`/iptables partitions and
  clock skew; gates the merge. *As built* (`framework/memory/chaos_test.go`,
  `ONIWORKS_CHAOS=1`): 3 node processes on loopback, killed without a clean
  shutdown and partitioned through a TCP proxy on every link (reset, silent
  drop, one-way, slow). Every node runs on its own skewed clock (up to 3 s
  either way, new at each restart). Each process logs what it did; the
  harness then checks fencing tokens (unique, in real-time order), no two
  lock holders at once, no stale counter reads, no lost or phantom CAS
  increments, every node agreeing at the end, and every pushed job run at
  least once. No Docker, so it runs anywhere `go test` does (containers
  share the host's clock, so they would not have given skew either). Not
  covered: clocks running fast or slow, and packet loss below TCP.

## 12. Plan

1. Hello frame + `id@addr` peers + member-list check (small, useful alone).
2. Raft core (pure state machine) + deterministic simulator + invariant
   checkers, built together. No network yet; done when thousands of seeds
   pass, including crash/restart.
3. WAL (CRC'd records, fsync per batch, torn-tail recovery) + snapshots.
4. Node loop: wire the core to the gossip transport, WAL and a timer.
   Loopback cluster tests.
5. State machine + `Lock` / `CompareAndSwapCtx` / `CGet`; fencing and expiry.
6. Scheduler adapter, docs, benchmark (validate §10's estimates).
7. Step 4 (queue driver) builds on 5.

Estimate: 4–6 weeks of focused work for 1–6, most of it in 2.

## 13. Decisions

1. **Consensus:** our own Raft (option C), dependency-free, with the
   simulator and invariant checks as required parts. Decided.
2. **Peers format:** `"node-2@10.0.0.2:7946"`; plain addresses keep working
   for gossip-only clusters. Decided.
3. **WAL:** coordination requires a writable `DataDir` with fsync per batch.
   Raft is unsafe without it. Decided.
4. **2-node clusters:** document "3 nodes for coordination"; the third can be
   the `oni` binary as a voter-only process. No separate witness mode for
   now. Decided.
5. **API:** new `Lock` / `CompareAndSwapCtx` / `CGet` with `ctx` and errors;
   `CompareAndSwap` stays node-local and is documented as such.
   Decided.

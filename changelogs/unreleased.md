# Changelog — Unreleased

Changes on `main` since the `v1.0.0` tag (2026-07-03), not yet versioned. The same text
is the "Unreleased" section of [CHANGELOG.md](../CHANGELOG.md); move it to a versioned
file on release.

---

## ⚠️ Breaking changes

- **Gossip cluster** — new handshake (HMAC challenge-response) and a node-identity
  exchange on connect. Upgrade every node together; old and new nodes cannot connect to
  each other.
- **Sessions** — `_auth_user_id` is stored as a string (IDs above 2^53 did not survive
  JSON stores). Use `guard.UserFromSession`; code that type-asserts `int64` breaks.
- **Column mapping** — untagged acronym fields map to `author_id`, `id`, `http_code`
  (previously `author_i_d`, `i_d`, …). Add `db` tags if your schema used the old names.
- **Queries** — a failing `AfterFind` hook now fails the query; `WhereIn`/`WhereNull`
  reject column names that aren't plain identifiers.
- **Uploads** — `UploadConfig.MaxSize` also caps the whole request; `Store` never
  overwrites, so use the path it returns.
- **Realtime** — slow clients are disconnected (they reconnect and resume) instead of
  silently losing events; channel names are limited to letters, digits, `.`, `_`, `-`;
  at most 256 subscriptions per connection; connection IDs and presence keys changed
  format.
- **Removed** — client `joining()`/`leaving()` (never fired), `ClockValue.Equal`,
  `EventTypeDisconnect`, `deploy.Manager.GenerateCaddyJSON`, the `oni make …` /
  `oni secrets …` group aliases (use `oni make:*` / `oni secrets:*`).
- **CLI** — `oni key:generate` refuses to replace an existing `APP_KEY` without
  `--force`; `oni make:*` refuses to overwrite files.
- **Cluster port** — a node accepts cluster connections only from the addresses its
  `Peers` entries resolve to, and with node IDs only from a node whose ID is listed.
  Nodes that reach each other through NAT or a proxy must list the address the other
  nodes see. A node with no peers listed still accepts anyone.

## Added

- **Cluster coordination in Oni Memory** — operations that are correct across nodes and
  partitions, with no external service: `Lock` (a lease with a fencing token, `Renew`,
  `Unlock`), `CompareAndSwapCtx` (by version), `CGet` (linearizable read), `CDelete`,
  and `SchedulerLock` for `scheduler.WithLock`. They run on a consensus log built into
  Oni Memory (its own Raft: write-ahead log, snapshots, read index) and need a majority;
  without one they return `ErrNoQuorum`. Enabled by writing peers as `id@host:port`. A
  single node runs the same operations locally.
- **Queue driver on Oni Memory** — `queue/drivers.NewOniMemory(mem)`: one queue shared by
  the whole cluster, at-least-once, with a token per reservation (a late acknowledgement
  gets `ErrReservationLost`). Redis is no longer needed for a shared queue.
- **Session driver on Oni Memory** — `session/drivers.NewOniMemory(mem)`: sessions shared
  across nodes without a sticky load balancer.
- **Cluster-wide counters** — `Incr`, `IncrBy` and `Decr` merge across nodes instead of
  staying node-local, and a node receives the full state when a peer link (re)connects.
- **Tests** — a deterministic simulator for the consensus core, replayable by seed
  (`ONIWORKS_RAFT_SEED`); a chaos test that runs three real node processes through
  kills, partitions, slow links and skewed clocks (`ONIWORKS_CHAOS=1`, run in CI);
  PostgreSQL integration tests for the audit fixes.
- **Docs** — a codebase handbook under `docs/codebase/`; the coordination design in
  `docs/design/onimemory-coordination.md`; `docs/scaling.md` covers the new cluster
  options and their limits.

## Changed

- Gossip dial retries back off from 100 ms up to 5 s (was a flat 5 s).
- One coordinated command (a value or a queued job) is limited to 4 MiB and is refused
  with `memory.ErrTooLarge` beyond that.
- Coordination snapshots over 4 MiB are sent to a lagging node in chunks (up to 1 GiB);
  replication batches are bounded by size as well as count.
- **Oni Socket** writes every frame queued for a connection in one system call instead of
  one call per frame. Nothing waits for a batch to fill, so an idle connection is not
  delayed. Broadcast fan-out to 50 connections on the test machine went from about 379K
  to 3.5–4.0M deliveries per second.

## Fixed

- **Audit pass 3** — about 65 findings across the framework, including: the login
  cookie, gossip authentication, proxy IP spoofing, Redis queue poison jobs, multi-node
  scheduler, presence and broadcast behavior, validation, the admin panel and the
  migration lock.
- A large coordination snapshot was queued again while the previous copy was still being
  sent, delaying the node it was meant for.
- A queue worker on the Oni Memory driver could hang for good when the cluster leader
  died mid-pop; a pop is now bounded at 5 seconds.
- `oni serve --port` had no effect: the command set `APP_PORT`, which nothing read.
  `Application.Serve` now uses `APP_PORT` when set, over `server.port`; a plain
  `oni serve` leaves the configured port alone, and an invalid `APP_PORT` is an error.
- `testing/stress`: the HTTP-over-TCP test closed each response without reading it, so the
  client opened a new connection per request and the "keep-alive" row measured TCP
  connection setup (about 10K req/s). It now reads the body and measures 212K req/s on
  the same machine. The database tests also logged every query at error level, which
  slowed them; that call is removed. The README table is re-measured, with p99 latency.
- `testing/stress`: the "WebSocket Hub (Oni Socket)" section never used the hub. It ran a
  hand-written gorilla loop, and its broadcast test slept 1 ms between sends (about 650
  broadcasts per second). It now drives `realtime.Hub`: unpaced `hub.Broadcast` fan-out
  with delivery and dropped-connection counts, inbound messages to a channel handler,
  and a round trip through a handler.

## Known issues

See [docs/codebase/CONCERNS.md](../docs/codebase/CONCERNS.md).

# OniWorks Roadmap

**OniWorks is a Laravel alternative for Go** — a batteries-included, full-stack web framework
built for **realtime and scale**: a Go backend with a first-class **TypeScript + Tailwind**
frontend layer, one import away.

```
event → socket → memory → broadcast → UI
                   ↓
            persist → PostgreSQL (when needed)
```

OniWorks is a passion project. The framework comes first; side projects built on it wait
until it is finished.

**`v1.0.0` was tagged on 2026-07-03.** Milestones M0–M5 below were the plan to get there, and
M6 is the cluster work done since. They are kept as a record: each has a goal, a task list
and a **Definition of Done (DoD)**, and the notes inside them describe the code as it was
when they were written. For the current state read the next two sections. The line-level
findings behind M0–M2 are in [HARDENING.md](HARDENING.md).

> **Guiding principle:** *Nothing ships as "done" without a test that proves it.* Every fix
> lands with its regression test.

---

## Where we are today (honest status)

As of December 2026, on `main` (v1.0.0 plus audit pass 3 and the cluster work, not yet tagged).

| Area | State |
|---|---|
| Builds & tests | ✅ CI green: build, vet, race detector, live PostgreSQL, a three-process chaos test, router perf gate |
| Test coverage | ✅ 32 packages with tests · ⚠️ CI floor is 45%, target 70% |
| HTTP / routing / middleware | ✅ Zero-allocation router, 405/`HEAD`/`OPTIONS`, hardened CORS and rate limit · ⚠️ `Application.Serve` sets no server timeouts |
| Query builder / ORM | ✅ Verified against live PostgreSQL · ⚠️ MySQL is checked only as generated SQL |
| Auth / RBAC / sessions | ✅ Hardened; sessions shared across nodes through Oni Memory or Redis |
| Realtime (Oni Socket) | ✅ Hub, presence, resume, TypeScript client; two-node integration test |
| Oni Memory + cluster | ✅ Authenticated gossip, cluster-wide counters, and coordination (locks, CAS, linearizable reads) on a built-in consensus log, chaos-tested · ⚠️ clock drift untested |
| Queue / scheduler | ✅ At-least-once; one queue per cluster on Oni Memory, no Redis needed · ⚠️ Redis drivers are not run in CI |
| Mail | ⚠️ Implemented and unit-tested with a capturing transport, but **never sent through a real SMTP server**: development is on Windows with no mail server to connect to |
| CLI (`oni`) | ✅ Scaffold, generators and ops commands work, covered by a scaffold-and-build test · ⚠️ the generated `.env` has keys nothing reads |
| Frontend (Vite/TS/Tailwind) | ✅ Manifest, dev proxy, type generation, typed API client |
| Admin / metrics / health | ✅ Fail closed without an authorizer · ⚠️ three metrics are never updated |
| Docs | ✅ User guides and a source-backed [codebase handbook](docs/codebase/ARCHITECTURE.md) · ⚠️ no hosted site yet |

Every ⚠️ above is described, with the file that shows it, in
[docs/codebase/CONCERNS.md](docs/codebase/CONCERNS.md).

## What's next

In rough order:

1. **Fix the defects the handbook found** — server timeouts in `Application.Serve`, the
   unused keys in the generated project, the metrics that are never updated. They are
   small and listed in the concerns page. *(`oni serve --port` is fixed.)*
2. **Verify mail for real** — send through an actual SMTP server from a machine that can
   reach one, and add a test that exercises the SMTP transport instead of a stand-in.
3. **One canonical example app** — a realtime, authed, full-stack reference that uses every
   subsystem and doubles as an integration test.
4. **Docs site** at oniworks.dev. The content is drafted and kept outside this repository.
5. **Coverage** toward 70%, and Redis drivers exercised in CI.
6. **Benchmarks on Linux** — the published stress numbers are from Windows; re-run them on
   Linux, and add numbers for the cluster (replication and coordinated operations).
7. **Tag the next version** once 1 and 2 are done.

**On hold: OniMail.** A self-hosted, Gmail-style private email platform built on OniWorks.
A prototype exists outside this repository; work is paused until the framework is finished.

---

## Milestone 0 — Security & Stability *(the 1.0 gate)*

**Goal:** OniWorks is safe to expose to the public internet with default settings, and does not
crash or corrupt state under concurrent load. *Until M0 is done, OniWorks is "alpha, internal use only."*

### Security defaults
- [x] **Admin panel requires auth** — added `admin.WithAuth(Authorizer)`; the panel fails closed (every route 403) until an authorizer is configured. `framework/admin` · tested in `admin_auth_test.go`
- [x] **Close identifier SQL injection** — `Select`/`OrderBy`/`GroupBy`/`Pluck` now validate + `QuoteIdent` every identifier (allow-list grammar for direction/NULLS), with `SelectRaw`/`OrderByRaw`/`GroupByRaw` escape hatches and a fail-closed builder error; admin search allow-lists the column. `framework/database`, `framework/admin` · tested in `builder_injection_test.go`
- [x] **JWT hardening** — JWT ops fail closed below a 32-byte secret; parser now enforces `WithValidMethods(["HS256"])` + `WithExpirationRequired()`. `framework/auth` · tested in `jwt_test.go`
- [x] **Session fixation** — `Session.Regenerate` rotates the ID on login (`auth.Attempt`); CSRF compare is now `subtle.ConstantTimeCompare`, token generation fails closed on RNG error; login runs a constant-time dummy bcrypt for unknown users (no enumeration). `framework/auth`, `framework/session`, `framework/middleware` · tested in `attempt_test.go`, `csrf_test.go`
- [x] **Cluster gossip auth** — pre-shared-secret handshake on every peer connection (constant-time), length-framed messages with an 8 MiB cap, loud warning when unauthenticated. `framework/memory` · tested in `gossip_test.go`
- [x] **Secrets in process** — MySQL backup/restore now pass the password via `MYSQL_PWD` env, not argv. `framework/backup` *(APP_KEY KDF deferred to Phase 4 polish)*
- [x] **Lock down ops endpoints** — `/metrics` requires an authorizer (fail-closed) and collapses high-cardinality path labels; public `/health` redacts check messages (new guarded `DetailedHandler` for full detail); `errors.HandlerForEnv` enables debug only for dev envs. `framework/metrics`, `framework/health`, `framework/errors` · tested in `metrics_test.go`, `health_redact_test.go`, `handler_env_test.go`
- [x] **Trusted-proxy IP resolution** — `http.SetTrustedProxies`; `IP()` ignores `X-Forwarded-For`/`X-Real-IP` unless the direct peer is a configured trusted proxy (default: ignore). `framework/http` · tested in `trustedproxy_test.go`

### Stability / concurrency
- [x] **Context store behind a shared pointer** — mutex held by pointer so a `WithContext` clone shares one lock + store; clears the `go vet` lock-copy warning. `framework/http/context.go` · tested in `context_concurrency_test.go`
- [x] **Timeout middleware** — rewritten with `http.TimeoutHandler` semantics (per-request buffer + `timedOut` flag); the handler and timeout path can never write the socket concurrently, and a late write can't corrupt the 503. `framework/middleware/timeout.go` · tested in `timeout_test.go`
- [x] **Pub/Sub** — idempotent cancel + no send-on-closed via per-subscriber lock + closed flag. `framework/memory/pubsub.go` · tested in `pubsub_race_test.go`
- [x] **Gossip wire integrity** — one connection writer (`peerConn`) serializes framed writes under a lock; no more per-broadcast encoder corrupting the stream. `framework/memory/gossip.go` · tested in `gossip_test.go`
- [x] **Job/scheduler resilience** — `recover()` wraps every queue job (→ retry/dead-letter) and every scheduled job; scheduler also skips self-overlapping runs. `framework/queue`, `framework/scheduler` · tested in `panic_test.go`, `safety_test.go`

**DoD:** A security checklist passes (no unauthenticated admin/metrics, no identifier injection in a fuzz/snapshot test, JWT rejects forged/expired tokens). `go test -race ./...` is green on the realtime/memory/queue packages. `go vet ./...` is clean.

> **✅ M0 COMPLETE (this session):** All 13 items landed with regression tests — 15 new test files. `admin`, `auth`, `database`, `scheduler`, `metrics`, `backup` went from **zero tests** to security-covered. Full framework builds clean, `go vet` is clean, all tests pass, and the `onibase` app still builds against the hardened framework. One follow-up parked for Phase 4 polish: APP_KEY should derive via a real KDF (currently single SHA-256). `-race` not run here (no cgo on this box); the concurrency fixes ship with behavioral tests instead.

---

## Milestone 1 — Data-Layer Correctness

**Goal:** The query builder and ORM do exactly what they claim — null-safe *and* data-safe,
soft-deletes that can't be forgotten, pagination you can trust.

- [x] **Paginate** — COUNT clone now copies soft-delete + GROUP BY/HAVING; grouped counts wrap in a subquery; `Page.Items` is populated from the destination slice. `framework/database/builder.go` · tested in `paginate_test.go`
- [x] **Scanner data-safety** — `convertAssign` handles `[]byte`/string → int/float/bool/time and now **errors** on unconvertible types instead of silently zeroing. `framework/database/scanner.go` · tested in `scanner_convert_test.go`
- [x] **Soft delete write path** — `SoftDelete().Delete()` now stamps `deleted_at` via UPDATE; added `ForceDelete()` for a real DELETE. `framework/database/builder.go` · tested in `softdelete_test.go` *(deriving soft-delete from model metadata instead of per-call opt-in still pending — needs a model-bound builder)*
- [x] **Eager loading** — relations now resolve by their own `fieldIndex`, fixing the `(table,kind)` collision (two relations to one table); removed the dead `assignHasMany` panic line. `framework/database/relations.go` · tested in `relations_test.go` *(parked: eager-load soft-delete filtering and many-to-many non-`id` PK — both need related-struct metadata plumbing + DB-backed tests)*
- [x] **Validation** — `required` is kind-aware (accepts legitimate `0`/`false`, still rejects empty string/nil slice/nil pointer); `min`/`max` error on unsupported types instead of silently passing. `framework/validation` · tested in `rules_test.go`
- [x] **CORS** — wildcard match never emits `Allow-Credentials`; explicit-origin matches reflect + set `Vary: Origin`; non-credentialed wildcard uses a cacheable literal `*`. `framework/middleware/cors.go` · tested in `cors_test.go`
- [x] **Migrations** — `Migrate` now runs the whole pending batch inside one transaction (via `Schema.Statements()` + a shared `execer`), so a mid-batch failure rolls the entire batch back. Postgres is fully atomic; MySQL is best-effort (DDL auto-commits). `framework/migrations` · tested in `migrator_integration_test.go`

**DoD:** A `database` test suite asserts generated SQL (placeholder numbering), round-trips NULL into both pointer and value fields with no panic *and* no data loss, and proves `Paginate.Total` matches row count under soft-delete. **✅ met** (plus live-Postgres integration coverage).

> **✅ M1 COMPLETE (this session):** all 7 items landed with regression tests. Beyond unit tests, a **live PostgreSQL integration suite** now verifies the fixes end-to-end — scanner type round-trips, injection rejection (the `DROP TABLE` payload errors and the table survives), soft-delete + Paginate totals, eager-load collision, and migration batch rollback all pass against Postgres 18. Integration tests are gated behind `ONIWORKS_TEST_DSN` (skip in normal CI); see CONTRIBUTING.md. **24 new test files across M0+M1.** Two relation sub-items (eager-load soft-delete *filtering*, m2m non-`id` PK) remain parked for when relation metadata carries soft-delete/PK info.

---

## Milestone 2 — Complete the Developer Loop *(scaffold → it just works)*

**Goal:** `oni new my-app && cd my-app && oni serve` produces a project where **every advertised
command works**. This is the difference between a library and a framework.

- [x] **Embed stubs** — new `stubs` package with `//go:embed *.stub` + `stubs.Read()`; `makeStub` reads from the embedded FS, so `oni make:*` works in any directory. `cmd/oni`, `stubs/stubs.go` · tested in `stubs/stubs_test.go` + the scaffold build test
- [x] **Wire the scaffolded ops commands** — scaffold now builds the app once (`buildApp`) and dispatches via `runOniCmd`: `route:list` lists real routes, `health` pings the DB, `migrate*` work; unwired commands return an **honest** error instead of faking success. `cmd/oni` mainGoStub
- [x] **Fix the seeder stub** — `seeder.Seeder` now takes `*database.DB` directly (dropped the fragile structural `seeder.DB`); the stub compiles and uses `InsertMap`. `framework/seeder`, `stubs/seeder.stub` · compile-asserted in `seeder_test.go`
- [x] **Scaffold polish** — corrected example validation tags (`min=3`, not `min:3`) in `examples/api`; generated tree builds clean. *(`.air.toml` is scaffolded too, since v1.0.0.)*
- [x] **Doc drift cleanup** — `middleware.Auth(guard, sessions)`, README `make:test`/`make:policy` added, getting-started APP_KEY aligned to `oni key:generate`, fixed the misleading `tx.Raw` transaction example (arithmetic updates need raw SQL). `docs/`, `README.md`

**DoD:** A CI job scaffolds a fresh app, runs `oni migrate && oni make:controller X && go build ./...`, and exercises each ops command — all exit 0. **✅ met** — `cmd/oni/scaffold_test.go` scaffolds an app into a temp dir, builds it against the framework via a replace directive, generates a controller through the embedded stub, and rebuilds — all green.

> **✅ M2 COMPLETE (this session):** the developer loop works end-to-end. `oni new` → builds; `oni make:*` → works inside scaffolded apps (stubs embedded); `route:list`/`health`/`migrate*` wired; misleading no-op commands replaced with honest errors; seeder stub compiles; docs corrected. Verified by a real scaffold-and-build integration test. Parked at the time: `.air.toml` scaffolding (since done), and fully wiring `db:seed`/`queue:work`/`schedule:run` (need app-level seeder/job/task registries).

---

## Milestone 3 — Realtime & Scale Story *(the headline promise)*

**Goal:** Deliver the "thinks in realtime, scales horizontally" pitch end-to-end — including the
**TypeScript client** the README already advertises.

- [x] **Ship the `OniSocket` TS client** — dependency-free typed SDK in `client/` (`@oniworks/socket`): channels, typed listeners, auto-reconnect (exp. backoff), resume via `last_event_id`, heartbeat, presence helpers. Server gained explicit `oni:subscribe`/`oni:unsubscribe` so `channel().on()` receives broadcasts even on handled channels. `client/oni-socket.ts`, `framework/realtime` · type-checks under strict + 5 Node tests (mock WebSocket) in `client/oni-socket.test.mjs`
- [x] **Typed API client generation** — `frontend.GenerateClient(routes, out, opts...)` emits a dependency-free typed fetch client from named routes: nested `api.user.show({id})`, encoded path params, per-route request/response types via `WithRouteTypes` (reuses the shared Go→TS mapper), `ApiError` + configurable runtime. Output validated under `tsc --strict`. `framework/frontend/client.go` · tested in `client_test.go`
- [x] **Presence across nodes** — `Members` now decodes cross-node entries (`PresenceInfo` or JSON `map`); `PresenceInfo` gob-registered; `Store.Keys` gained real glob matching so `LeaveAll`'s `*:connID` pattern works. `framework/realtime`, `framework/memory` · tested in `presence_test.go`, `glob_test.go`
- [x] **Distributed Oni Memory correctness** — `ClockValue` fields exported (survives gob over gossip) and `After` does proper vector-dominance comparison with deterministic concurrent tie-break. `framework/memory/clock.go` · tested in `clock_test.go`. *(Cross-node `Incr` and CAS were pending here; both shipped in M6.)*
- [x] **Redis queue atomicity** — `promoteDelayed` is now a single atomic Lua `EVAL` (`LPUSH` only if `ZREM` removed the member), killing double-promotion. `framework/queue/drivers/redis.go` · build-verified (needs a live Redis to integration-test).
- [x] **Resume/replay robustness** — when `last_event_id` has aged out of the ring, the buffer now replays the whole in-window buffer instead of nothing (at-least-once; client dedupes by id). `framework/realtime/resume.go` · tested in `resume_test.go`
- [x] **Horizontal-scale guide** — `docs/scaling.md`: both topologies (gossip vs Redis, sticky vs Redis sessions) with honest limits (node-local `Incr`/`CAS`, per-node replay buffers), backed by a real two-node gossip integration test and the `testing/stress` CI smoke.

**DoD:** A multi-node integration test broadcasts across nodes with correct presence counts and no lost/duplicated messages; the TS client connects, subscribes, survives a reconnect, and replays missed events. **✅ met** — `framework/realtime/multinode_test.go` runs two stores over real TCP gossip + two hubs + two websocket clients: a broadcast originating on node 2 reaches node 1's client exactly once, presence is visible cross-node (and building it caught a single-node double-delivery bug, now fixed with origin envelopes).

> **✅ M3 core COMPLETE (this session):** the headline `OniSocket` TS client now exists (was advertised but missing) — typed, reconnecting, resuming, with mock-WebSocket tests. Backend distributed-correctness bugs fixed and unit-tested: vector clock (gob + comparison), presence cross-node decode + glob `LeaveAll`, resume-on-aged-out, Redis atomic promote. Listed as remaining at the time, all since done: typed API-client generation, the live multi-node integration test and scale guide (above), and cross-node `Incr`/CAS (M6).

---

## Milestone 4 — Test Coverage & CI Confidence

**Goal:** Green CI means OniWorks works. No more "trust me."

- [x] **Cover the untested high-risk modules** — `roles` (segment-aware wildcard fix), `secrets` (nonce-uniqueness + tamper), `storage` (path-traversal fix), `mail` (cleartext-default fix) now covered, on top of `database`/`auth`/`migrations`/`admin`/`metrics`/`health`/`errors`. **24/28 modules tested** (was 12/28); the 4 remaining are bootstrap glue / shell-out wrappers (`app`, `backup`, `deploy`, `testing`).
- [x] **Race + integration in CI** — added `.github/workflows/ci.yml`: build + vet + `go test -race` + Postgres-service integration job (`ONIWORKS_TEST_DSN`) + a Node job that type-checks/builds/tests the TS client.
- [x] **Stress regression gate** — CI now runs a `testing/stress` smoke (`--skip-db`, 2s) plus a hard perf gate: `TestPerfGate` (env-gated) re-runs the router hot-path benchmarks and fails on any allocation regression or an order-of-magnitude latency regression. `.github/workflows/ci.yml`, `framework/routing/perfgate_test.go`
- [ ] **Coverage target** — ≥70% on `framework/...`. A **45% ratchet is now enforced in CI** (measured 49% on 2026-07-02); raise the floor as coverage grows toward 70%.

> **✅ M4 core COMPLETE (this session):** test coverage went 12/28 → 24/28 modules, and M4 testing surfaced + fixed three more real bugs (RBAC `user*` over-grant, local-storage Windows path traversal, mail cleartext SMTP default). CI workflow added (race detector + live Postgres + TS client). Listed as remaining at the time, both since done: the stress and perf gate, and an enforced coverage floor (45%).

**DoD:** CI runs unit + race + integration + stress on every PR; coverage gate enforced; README perf table regenerated from the stress run.

---

## Milestone 5 — Polish & 1.0 Release

**Goal:** A clean, documented, installable `v1.0.0` people can build real apps on.

- [x] Compress middleware (honors level, gates on content type, skips 204/already-encoded); router `405`/`Allow` + implicit `HEAD`/`OPTIONS`; multipart temp-file cleanup; S3 `Exists` surfaces real errors; mail `NewFromConfig` TLS default (M4); RBAC segment-aware wildcards (M4); APP_KEY scrypt KDF. · tested in `methods_test.go`, `compress_test.go`, secrets tests
- [ ] **One canonical example app** — a realtime, authed, full-stack reference (Go + TS + Tailwind) that uses every subsystem and doubles as an integration test.
- [ ] **Docs site** at oniworks.dev (content is drafted and kept outside this repository).
- [x] **CHANGELOG** — full "Unreleased — Hardening pass" entry documenting every fix and the breaking changes (admin auth, JWT min, IP trusted-proxy, secrets KDF, seeder signature, exported ClockValue).
- [x] **Versioning & release** — `v1.0.0` tagged 2026-07-03; `go install …/cmd/oni@v1.0.0` smoke-tested. *(A deprecation policy is still unwritten.)*

**DoD:** `go install github.com/onipixel/oniworks/cmd/oni@v1.0.0` works; the reference app builds and passes; docs site is live; `v1.0.0` tagged.

> **✅ M5 polish fixes COMPLETE (this session):** compress middleware rewrite, router 405/HEAD/OPTIONS, multipart cleanup, S3 Exists, APP_KEY scrypt KDF — all landed with tests; CHANGELOG written with breaking-change list. The release was tagged afterwards. Still open from this milestone: the canonical example app and the hosted docs site.

---

## Milestone 6 — Oni Memory replaces Redis *(complete, December 2026)*

**Goal:** A cluster of OniWorks nodes needs no external service for anything that must be
shared or coordinated. Before this, counters and `CompareAndSwap` were node-local, and a
shared queue, shared sessions or a cluster lock meant running Redis.

- [x] **Cluster-wide counters and catch-up** — `Incr`/`IncrBy`/`Decr` merge across nodes; a peer link that (re)connects receives the full state. `framework/memory` · tested in `counter_test.go`
- [x] **Sessions on Oni Memory** — `session/drivers.NewOniMemory(mem)`: shared across nodes, no sticky load balancer. · tested in `session/drivers/onimemory_test.go`
- [x] **Coordination layer** — a consensus log built into Oni Memory (own Raft core, write-ahead log, snapshots, read index) behind `Lock` (lease + fencing token), `CompareAndSwapCtx`, `CGet`, `CDelete` and `SchedulerLock`. Design: [docs/design/onimemory-coordination.md](docs/design/onimemory-coordination.md). `framework/memory`, `framework/memory/internal/raft` · tested by a seeded simulator (`sim_test.go`), scripted scenarios, and real-cluster tests (`coord_test.go`, `coordapi_test.go`)
- [x] **Queue on Oni Memory** — `queue/drivers.NewOniMemory(mem)`: one queue per cluster, at-least-once, a token per reservation. · tested in `queue/drivers/onimemory_test.go`
- [x] **Large state** — snapshots over 4 MiB travel in chunks (up to 1 GiB); commands are capped at 4 MiB (`ErrTooLarge`). · tested in `snapchunk_test.go`
- [x] **Chaos test on real processes** — three node processes killed, partitioned, slowed and given skewed clocks while running locks, CAS and the queue; the recorded histories are checked afterwards. `framework/memory/chaos_test.go` · runs in CI

**DoD:** the chaos test passes in CI under the race detector. **✅ met.**

Limits that remain are listed in [docs/scaling.md](docs/scaling.md): coordinated operations
need a majority, lease safety assumes clocks that do not drift apart, and rate limiting is
still per node.

---

## Feature Backlog *(post-1.0 — value-add, not blockers)*

These were on the previous roadmap and remain wanted, but they come **after** the framework is
hardened and complete:

- **OAuth / social login** — `framework/auth/oauth.go`, Google/GitHub/Discord providers, extensible `Provider` interface.
- **Image processing** — `framework/storage/image.go`: resize variants, WebP, EXIF strip, lazy generation (local + S3).
- **Two-factor auth** — TOTP in `framework/auth`.
- **Per-user rate limiting** — current limiter is IP-based only.
- ~~**Redis session driver**~~ — ✅ shipped: `framework/session/drivers/redis.go` (JSON-encoded, TTL-refreshing, outage-safe not-found semantics, tested).
- **Broadcast queue** — offload WebSocket fan-out to the job queue.
- **OpenAPI generation** — Swagger from routes + structs.
- **GraphQL layer** — optional `framework/graphql`.
- **Multi-tenancy helpers** — scoped query builder.
- **Shared rate limiting** — the limiter counts per node.
- **OniMail** — on hold; see "What's next".

---

## At a glance

| Milestone | Theme | Gate? |
|---|---|---|
| **M0** | Security & stability | 🚦 Blocks public use |
| **M1** | Data-layer correctness | 🚦 Blocks 1.0 |
| **M2** | Complete the dev loop (CLI/scaffold) | 🚦 Blocks 1.0 |
| **M3** | Realtime & scale (+ TS client) | The headline feature |
| **M4** | Tests & CI | 🚦 Blocks 1.0 |
| **M5** | Polish & 1.0 release | 🎯 Shipped as `v1.0.0` |
| **M6** | Oni Memory replaces Redis | ✅ Done |
| Backlog | OAuth, images, 2FA, … | Post-1.0 |

**Recommended order:** M0 → (M1 ∥ M2) → M3 → M4 → M5. M2 and the Phase-3 CLI work are disjoint
from the framework internals and can run in parallel with M1. Every milestone lands its tests
under M4 incrementally, not at the end.

---

## Fixed in v1.1 *(historical — already complete)*

<details>
<summary>Resolved issues from prior releases</summary>

| Issue | Status |
|---|---|
| `notifications` endpoint returned `null` instead of `[]` | Fixed v1.0 |
| Feed `INNER JOIN` excluded own posts | Fixed v1.0 |
| Scanner crashed on `NULL` for non-pointer fields | Fixed v1.1 |
| `Guard.cachedUser` shared across requests (auth bypass) | Fixed v1.1 (verified) |
| Container singleton race (double construction) | Fixed v1.1 |
| `Hub.ServeHTTP` not mountable on router | Fixed v1.1 — use `hub.Handler()` |
| `Delete()`/`Update()` without WHERE wiped all rows | Fixed v1.1 — returns error |
| `globalDB` data race | Fixed v1.1 — `atomic.Pointer` |
| Transaction did not rollback on panic | Fixed v1.1 |
| `CompareAndSwap` string-equality bug | Fixed v1.1 |
| Pagination, soft deletes, `c.Validate()`, seeders, NULL-safe scanner | Shipped v1.1/v1.2 |

</details>

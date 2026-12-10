# Changelog

All notable changes to OniWorks are documented here.

---

## Unreleased — on `main` since v1.0.0

### ⚠️ Breaking changes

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

### Added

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

### Changed

- Gossip dial retries back off from 100 ms up to 5 s (was a flat 5 s).
- One coordinated command (a value or a queued job) is limited to 4 MiB and is refused
  with `memory.ErrTooLarge` beyond that.
- Coordination snapshots over 4 MiB are sent to a lagging node in chunks (up to 1 GiB);
  replication batches are bounded by size as well as count.
- **Oni Socket** writes every frame queued for a connection in one system call instead of
  one call per frame. Nothing waits for a batch to fill, so an idle connection is not
  delayed. Broadcast fan-out to 50 connections on the test machine went from about 379K
  to 3.5–4.0M deliveries per second.

### Fixed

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

### Known issues

See [docs/codebase/CONCERNS.md](docs/codebase/CONCERNS.md).

---

## v1.0.0 — 2026-07-03 — Production audit pass 2 + feature completion

A second full-framework audit (performance, correctness, scale) followed by the
feature work that closes the remaining 1.0 roadmap items. **29 test packages
green**; CI gained a perf-regression gate, a stress smoke, and a coverage
ratchet.

### ⚠️ Breaking changes
- **`routing`** — registering an exact duplicate route (same method + pattern) now **panics at registration** instead of silently shadowing. Handlers must not retain `*Context` past the request (contexts are pooled); use `WithContext`/`Detach` for anything that outlives it.
- **`auth`** — `Logout(ctx, sess) error` now invalidates and regenerates the session (was `Logout(sess)`).
- **`queue`** — the `Driver` interface gained `Ack(ctx, p)`; `Pop` now *reserves* (at-least-once delivery with a visibility-timeout reaper). Custom drivers must implement `Ack`.
- **`storage`** — `Local.SignedURL` returns `ErrSignedURLUnsupported` instead of an unsigned permanent URL.
- **`mail`** — `Send` now fails on template/attachment errors instead of delivering a broken message.
- **`backup`** — `Upload` takes `storage.Disk` (the old anonymous interface was unsatisfiable).
- **`admin`** — state-changing routes require a CSRF token (emitted automatically by the panel's own forms).

### Performance
- **Router rewritten as a per-method radix tree** with pooled contexts, atomic precomposed middleware chains, and zero-alloc matching: static/param dispatch **47–60 ns, 0 allocs** (was 1.1–1.9 µs, 38–57 allocs). Enforced by a CI perf gate.
- Validation: precompiled rule params + lazy stringification — 1140 ns/11 allocs including new nested-struct validation.
- Realtime: broadcast cost is now independent of node connection count (channel→conns index); event replay buffers evict when idle.
- Gossip: one writer per peer with a bounded queue + write deadlines (no more per-message goroutines; ordering preserved).

### Queue: at-least-once
- Memory and Redis drivers reserve on Pop and requeue abandoned work after a visibility timeout (Redis via atomic Lua scripts).
- `Dispatch` stamps `CanonicalName` — dispatched jobs now actually match their registration (previously every dispatched job dead-lettered on class mismatch).
- Graceful shutdown requeues in-flight jobs instead of losing them.

### New features
- **Query builder**: `Sum/Avg/Min/Max`, cheap `EXISTS`, `Increment/Decrement`, `InsertMaps`/`InsertMany` (bulk), `UpsertMap`, `OnlyTrashed`/`Restore`, `WhereGroup`/`OrWhereGroup`, `WhereInSub`, `Chunk`/`ChunkByID`, `CursorPaginate`, `ToSQL`, `FirstOrCreateMap`/`UpdateOrCreateMap`.
- **Typed API client generation**: `frontend.GenerateClient` emits a dependency-free TS fetch client from named routes (validated under `tsc --strict`).
- **Redis session driver** (`session/drivers/redis.go`) — removes the sticky-LB requirement; outage-safe (transport errors are not "logged out").
- **Validation custom messages**: `v.SetMessage(rule, template)` + per-field `validate_msg` tags with `{field}`/`{param}` placeholders.
- **Multi-node correctness**: cross-node broadcast fixed (topic scheme previously never matched), origin envelopes prevent double delivery, KV delete tombstones prevent resurrection, presence refreshes with the ping cycle. Verified by a real two-node gossip integration test.
- **Form binding** (`form` tags), cookie helpers, typed query/param accessors, `.air.toml` scaffolding, `route:list --json`, `oni new --force`.
- `docs/scaling.md` — the horizontal-scale guide.

### Fixed (highlights)
- Panicking handlers under `Timeout` no longer kill the process; the error handler never writes to committed responses; `Validate` renders one body.
- Postgres auto-ID `Insert` no longer escapes the active transaction; soft-delete scope applies to writes; MySQL migrations emit foreign keys.
- Admin panel: list cells render, Delete no longer performs a Save, per-page template isolation.
- `.env` values containing `#` inside quotes are no longer truncated.
- Container: re-bind evicts cached singletons; circular dependencies error instead of overflowing the stack.
- `APP_DEBUG=true` alone can no longer expose stack traces in production.

---

## Included in v1.0.0 — Hardening pass (2026-06-29)

A full-framework security, correctness, and polish sweep. See `ROADMAP.md` and
`HARDENING.md` for the milestone plan. **24/28 modules now tested** (was 12/28),
with live-PostgreSQL integration tests, a scaffold-and-build test, and CI
(`.github/workflows/ci.yml`) running the race detector + a Postgres service.

### ⚠️ Breaking changes
- **`admin`** — the panel now **fails closed**: every route returns 403 until an authorizer is configured via `admin.New(db, admin.WithAuth(fn))`.
- **`auth`** — JWT operations require a signing secret of **≥32 bytes** (`ErrJWTNotConfigured` otherwise); the parser enforces `HS256` + a required `exp`.
- **`http`** — `Request.IP()` no longer trusts `X-Forwarded-For`/`X-Real-IP` unless the peer is a configured trusted proxy (`http.SetTrustedProxies`).
- **`secrets`** — APP_KEY derivation changed: `base64:` keys are now decoded (not re-hashed) and passphrases use scrypt instead of a single SHA-256. **Existing encrypted data must be re-encrypted.**
- **`seeder`** — `Seeder.Run` / `Runner.Run` now take `*database.DB` directly (the structural `seeder.DB` interface was removed).
- **`memory`** — `ClockValue` fields are now exported.
- **`database`** — `Select`/`OrderBy`/`GroupBy`/`Pluck` now accept only validated column references (for injection safety). Raw expressions such as `Select("DISTINCT posts.*")`, `Select("COUNT(*) AS n")`, or `OrderBy("RANDOM()")` must move to the new `SelectRaw`/`OrderByRaw`/`GroupByRaw` methods.

### Security
- **SQL injection** — `Select`/`OrderBy`/`GroupBy`/`Pluck` validate + quote every identifier (allow-list grammar); added `SelectRaw`/`OrderByRaw`/`GroupByRaw`; admin search allow-lists its column.
- **Admin/metrics/health** — admin & `/metrics` require an authorizer (fail closed); `/metrics` collapses high-cardinality path labels; public `/health` redacts check messages (new guarded `DetailedHandler`); `errors.HandlerForEnv` enables debug only in dev.
- **Gossip** — pre-shared-secret handshake + 8 MiB length-framed messages (was unauthenticated, unbounded).
- **RBAC** — wildcard matching is segment-aware (`user*` no longer over-grants across boundaries).
- **Storage** — local driver rejects path traversal via a `filepath.Rel` containment check (Windows volume/UNC included).
- **Session/CSRF** — session ID rotates on login (fixation); constant-time CSRF compare; login runs a constant-time dummy bcrypt for unknown users (no enumeration).
- **Backup/mail** — MySQL backup password moved off argv to `MYSQL_PWD`; `mail.NewFromConfig` defaults to TLS (was cleartext).

### Concurrency & stability
- **`http`** — `Context` mutex held by pointer (fixes the `go vet` lock-copy data race); `Timeout` middleware rewritten with `http.TimeoutHandler` semantics (no concurrent socket writes).
- **`memory`** — pub/sub no longer panics on concurrent unsubscribe (send-on-closed); gossip uses one serialized writer per connection.
- **`queue`/`scheduler`** — panicking jobs recover (retry/dead-letter) instead of killing the worker/process; scheduler skips self-overlapping runs.

### Correctness
- **`database`** — `Paginate` count honors soft-delete + GROUP BY and populates `Page.Items`; scanner handles `[]byte`/string → numeric/bool/time and errors instead of silently zeroing; soft-delete write path (`SoftDelete().Delete()` + `ForceDelete()`); eager-load relations resolve by field index (two relations to one table no longer collide).
- **`migrations`** — `Migrate` runs the whole batch in one transaction (atomic rollback on Postgres).
- **`validation`** — `required` accepts legitimate `0`/`false`; `min`/`max` error on unsupported types.
- **`middleware`** — CORS never emits credentials for a wildcard origin and adds `Vary: Origin`; compress honors the level, gates on content type, and skips 204/already-encoded bodies.
- **`routing`** — `405` + `Allow` for known paths under other methods; implicit `HEAD`→`GET` and auto-`OPTIONS`; multipart temp files cleaned up.
- **`realtime`** — resume replays the full buffer when `last_event_id` aged out (no silent gaps); presence counts cross-node members; `oni:subscribe`/`oni:unsubscribe` so `channel().on()` receives broadcasts.

### New
- **`@oniworks/socket`** (`client/`) — the official TypeScript client: typed channels, auto-reconnect, resume, heartbeat, presence. (The README advertised it; it now exists.)
- **`oni make:*`** generators work in scaffolded projects (stubs embedded via `//go:embed`); the scaffolded app wires `route:list`/`health` and returns honest errors for unwired commands.

---

## Before the v1.0.0 tag

The entries below predate the `v1.0.0` git tag (2026-07-03). They were written under
earlier, informal version numbers and are kept as history. Where they mention OniMail or
a `sample/` directory, those live outside this repository.

### Development milestone "v1.1.0" — 2026-05-06

#### Security Fixes

- **`auth/guard.go`** — Critical auth bypass: `cachedUser` was a singleton-level field shared across all requests. Removed. Session-based lookup is now strictly per-request.
- **`memory/store.go`** — `CompareAndSwap` used `fmt.Sprintf` for equality, causing `int64(1)` and `float64(1.0)` to incorrectly compare equal. Replaced with `reflect.DeepEqual`.
- **`realtime/hub.go`** — WebSocket broadcast handler now uses `sandbox="allow-same-origin allow-popups"` (no `allow-scripts`) on email iframes — XSS-safe auto-sizing without script execution.

#### Bug Fixes

- **`app/container.go`** — Singleton factory race: two goroutines could both call the factory and the second would overwrite the first instance. Fixed with double-checked locking.
- **`app/container.go`** — `MakeInto` would panic on type mismatch. Now checks assignability and returns a descriptive error.
- **`app/application.go`** — `ServeAddr(addr)` ignored its argument and always started on the default port. Fixed.
- **`database/builder.go`** — `Delete()` and `Update()` with no `Where` clause silently wiped entire tables. Now return an error. Use `WhereRaw("1=1")` to confirm full-table operations.
- **`database/builder.go`** — `rows.Close()` was called twice in `First()` and `All()` (once deferred, once explicit). Removed redundant defer.
- **`database/db.go`** — `globalDB` had a data race on concurrent access. Replaced `*DB` pointer with `atomic.Pointer[DB]`.
- **`database/db.go`** — Transactions did not rollback on panic inside `fn`. Added `recover()` wrapper.
- **`database/db.go`** — Default query log level was `slog.LevelInfo` (zero value), flooding production logs. Changed default to `slog.LevelDebug`.
- **`database/hooks.go`** — `callSliceHook` AfterFind was broken — had no-op placeholder closures and never iterated elements. Replaced with proper reflection loop.
- **`middleware/ratelimit.go`** — Cleanup goroutine leaked forever (no stop mechanism). Added `context.Context` cancel.
- **`memory/store.go`** — `Get()` had TOCTOU: released read lock then re-acquired write lock to delete expired keys. Fixed with re-check under write lock.
- **`routing/router.go`** — `defaultErrorHandler` had a manual error-unwrap loop. Replaced with `errors.As`.
- **`realtime/hub.go`** — `pushToChannel` allocated `make([]*Conn, 0)` without capacity hint. Fixed.

#### New Features

- **`database/builder.go`** — `Paginate(page, perPage int, dest any)` — runs COUNT + SELECT, returns `*Page[any]` with `Total`, `LastPage`, `From`, `To`.
- **`database/builder.go`** — `SoftDelete()` / `WithTrashed()` — auto-injects `deleted_at IS NULL` into SELECT queries.
- **`database/builder.go`** — `WhereRaw(clause, args...)` — explicit raw WHERE clause for full control.
- **`database/scanner.go`** — NULL-safe scanning: non-pointer fields (`string`, `int64`, `bool`) no longer panic on SQL `NULL`. Zero value is used instead.
- **`http/context.go`** — `c.Validate(&req)` — binds the request body and runs `validate` struct tag rules in one call. Returns `422` with structured field error map on failure.
- **`validation/validator.go`** — `validation.Default()`, `validation.SetDefault(v)`, `validation.Validate(s)` package-level shortcuts.
- **`realtime/handler.go`** — `hub.Handler()` — returns `onihttp.HandlerFunc` so the WebSocket hub can be mounted on the OniWorks router (`r.Get("/ws", hub.Handler())`).

#### OniGram Feature Additions

- **Hashtag system** — `#tags` extracted from post captions on create via regex, stored in `hashtags` + `post_hashtags` tables. New `HashtagController`: `GET /api/hashtags/trending` (ranked by post count) and `GET /api/hashtags/:tag` (paginated feed). Seeder now links existing captions to hashtag rows.
- **Comment replies** — Added `parent_comment_id` nullable FK on `comments`. `CommentController.Index` returns top-level comments with `replies` nested. `CommentController.Store` accepts `parent_comment_id`. Reply UI in post lightbox: reply button per comment, inline reply indicator, inline reply rendering.
- **Post carousel** — New `post_images` table for multi-image posts. `PostController.Store` parses `images[0..9]` fields (falls back to single `image`). `enrichPosts` batch-loads carousel images. Feed card shows swipeable carousel with prev/next arrows and dot indicators. Lightbox carousel with the same controls.
- **Comment count** — `enrichPosts` now batch-loads comment counts alongside like counts. Displayed in feed card action row and post lightbox.
- **Live trending hashtags** — Feed sidebar and explore sidebar now call `GET /api/hashtags/trending` instead of using hardcoded static data.
- **`c.Validate()` throughout** — `AuthController.Register` and `Login` now use `validate` struct tags (`required`, `email`, `min`, `alphanum`) instead of manual checks. `CommentController.Store` uses `validate:"required,min=1,max=2200"`.
- **`mentionify` captions** — Post card captions in the feed now render `#hashtags` and `@mentions` as clickable links (was `escapeHTML` only).

#### Tooling

- **`testing/stress/main.go`** — New stress test suite covering HTTP router (in-process + TCP), Oni Memory (Set/Get/Incr/CAS/Pub-Sub/TTL eviction), PostgreSQL query builder (SELECT/INSERT/UPDATE/Transaction/Paginate/pool saturation), and WebSocket hub (concurrent connections, broadcast delivery, round-trip latency).

#### Documentation

- All docs in `sample/oniworks-site/content/docs/` rewritten to match the actual API. Previous versions had wrong import paths (`github.com/oniworks/` → `github.com/onipixel/`), non-existent methods, and wrong signatures.
- `database.md`, `query-builder.md`, `auth.md`, `realtime.md`, `memory.md`, `queue.md`, `routing.md`, `middleware.md`, `validation.md`, `getting-started.md` fully updated.
- `ROADMAP.md` updated: v1.1 and v1.2 items marked complete, all fixed bugs listed.
- `README.md` rewritten with correct API, performance benchmarks, and OniMail showcase.

---

### Also from this period (previously listed as unreleased)

#### Added

- `Builder.Exec()` — public method on the database query builder for raw write statements
  (`INSERT ... ON CONFLICT DO NOTHING`, etc.) that return no rows. Previously there was no
  way to run raw DML without going through `All()` or `Scan()`.

- `framework/database/builder.go` — `Raw(...).Exec()` path now normalises placeholders
  (`$1`, `$2`, ...) consistently with the rest of the query builder.

- OniGram test application (`testing/onigram`) demonstrating a full Instagram-style SPA
  built on OniWorks: authentication, posts, stories, real-time DMs, explore, bookmarks,
  notifications, and a seeder with real image content from free CDNs.


#### Fixed

- **Notifications endpoint** — returned JSON `null` instead of `[]` for users with no
  notifications, causing a frontend `TypeError` ("Failed to load notifications"). Fixed by
  initialising the slice with `make([]models.Notification, 0)`.

- **Comments endpoint** — same `null` vs `[]` issue; same fix applied.

- **Feed query** — used `INNER JOIN` on the follows table, which excluded the authenticated
  user's own posts from their own feed. Changed to `LEFT JOIN` with
  `OR posts.user_id = ?` and `SELECT DISTINCT posts.*`.

- **Notification model missing `updated_at`** — migration `20260501000014` added an
  `updated_at` column to the `notifications` table but the `Notification` struct did not
  include a matching field. The scanner failed with a column-mapping error on every
  notifications request. Added `UpdatedAt *time.Time` to the model.

- **NULL `post_id` crash** — `Notification.PostID` was `int64`; follow-type notifications
  store `NULL` in that column. The scanner panicked with
  `converting NULL to int64 is unsupported`. Changed to `*int64`.

- **NULL `avatar_path` crash in raw queries** — `Suggestions` controller selected
  `avatar_path` from `users` directly; old test users had `NULL` avatar paths. The scanner
  panicked. Fixed by wrapping with `COALESCE(avatar_path, '')` in the raw SQL.

- **Production asset serving** — Vite production build outputs to `public/build/assets/`
  but no route served `/assets/*`. Added a static file route so the Go backend can fully
  self-host the compiled CSS and JS without the Vite dev server.

- **Dynamic Tailwind class names stripped** — Avatar sizes were generated as
  `w-${size} h-${size}` at runtime. Tailwind's static scanner does not detect dynamic
  class interpolations, so those classes were purged from the production CSS bundle,
  leaving images unsized. Replaced with inline `style` attributes for pixel dimensions.

---

### Initial development release — 2026-04-28

- Core HTTP layer (routing, middleware, context)
- Query builder with eager loading, transactions, migrations
- Auth: JWT + session + bcrypt + CSRF
- Oni Socket: WebSocket hub with channel routing, presence, reconnect/resume
- Oni Memory: distributed KV + pub/sub + TTL + gossip
- Queue system (memory + Redis drivers)
- Cron scheduler
- SMTP mailer with templates
- File storage (local + S3)
- AES-256-GCM secrets management
- Prometheus metrics + health checks
- Auto-generated admin panel
- Vite + TypeScript + Tailwind v4 frontend integration
- TypeScript type generation from Go structs
- CLI generator (`oni make:*`, `oni migrate`, `oni serve`, `oni deploy`)
- OniMail: production self-hosted email platform as a reference application

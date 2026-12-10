<div align="center">

<picture><source media="(prefers-color-scheme: dark)" srcset="docs/assets/banner-dark.svg"><img src="docs/assets/banner-light.svg" width="100%" alt="OniWorks: the Go framework that thinks in realtime. An event flows from socket to memory to broadcast to the UI, and is persisted to PostgreSQL when needed."></picture>

**OniWorks is a batteries-included Go web framework, inspired by Laravel, built for live, connected applications.**<br>
Routing, a query builder, auth, WebSockets, a distributed in-memory store, queues, a scheduler and a Vite + TypeScript frontend layer, in one module.

[![CI](https://github.com/onipixel/oniworks/actions/workflows/ci.yml/badge.svg)](https://github.com/onipixel/oniworks/actions/workflows/ci.yml) ![Go 1.25+](https://img.shields.io/badge/Go-1.25+-00ADD8?style=flat&logo=go) ![MIT License](https://img.shields.io/badge/license-MIT-green?style=flat) ![v1.0.0](https://img.shields.io/badge/version-v1.0.0-blue?style=flat) ![PostgreSQL](https://img.shields.io/badge/PostgreSQL-primary-336791?style=flat&logo=postgresql)

[Features](#features) · [Quick start](#quick-start) · [Examples](#examples) · [A closer look](#a-closer-look) · [Performance](#performance) · [Documentation](#documentation) · [Status](#status)

</div>

---

## Features

Most Go web libraries give you routing and leave the rest to you. OniWorks gives you the whole stack, and a single node needs no external services.

<table>
<tr>
<td valign="top" width="33%">

**HTTP & routing**

Radix-tree router with zero-allocation dispatch, groups, named routes, middleware, and request validation with `c.Validate()`.

</td>
<td valign="top" width="33%">

**Data**

Query builder for PostgreSQL and MySQL: eager loading, upserts, aggregates, chunking, cursor pagination, soft deletes. Migrations and seeders.

</td>
<td valign="top" width="33%">

**Auth**

JWT and sessions, CSRF protection, role-based access control, session rotation on login and logout.

</td>
</tr>
<tr>
<td valign="top">

**Realtime — Oni Socket**

WebSocket channels with presence, backpressure and reconnect/resume. Broadcasts cross nodes. Ships with a TypeScript client.

</td>
<td valign="top">

**Oni Memory**

Distributed key-value store with pub/sub and TTLs, synced by built-in gossip or Redis. Cluster locks, compare-and-swap and linearizable reads with no Redis.

</td>
<td valign="top">

**Background work**

At-least-once queue shared across nodes, a cron scheduler that runs each tick once per cluster, and sessions shared without a sticky load balancer.

</td>
</tr>
<tr>
<td valign="top">

**Frontend**

Vite + TypeScript + Tailwind v4. Generates TypeScript types from Go structs and a typed API client from your routes.

</td>
<td valign="top">

**Operations**

`oni` CLI and code generators, an admin panel, Prometheus metrics, health checks, automatic TLS through Caddy, backups.

</td>
<td valign="top">

**Files & mail**

Local and S3-compatible storage. SMTP mail is implemented and unit-tested, but ⚠️ not yet verified against a real mail server.

</td>
</tr>
</table>

---

## Quick start

Requires Go 1.25 or later. `oni migrate` needs the PostgreSQL (or MySQL)
database named in the project's `.env`; nothing else has to be running.

```bash
# Install the CLI
go install github.com/onipixel/oniworks/cmd/oni@latest

# Create a new project
oni new my-app
cd my-app

# Configure .env, then:
oni migrate
oni serve
```

The app listens on port 8080 (`server.port` in `config/app.yaml`):

```bash
curl http://localhost:8080/
# {"message":"Welcome to my-app!","powered":"OniWorks"}
```

---

## Examples

### Hello world

```go
package main

import (
    "log"

    "github.com/onipixel/oniworks/framework/app"
    onihttp "github.com/onipixel/oniworks/framework/http"
    "github.com/onipixel/oniworks/framework/routing"
    "github.com/onipixel/oniworks/framework/middleware"
)

func main() {
    oni := app.New().Load(".env")

    oni.Use(middleware.Recovery(), middleware.Logger())

    oni.Route(func(r *routing.Router) {
        r.Get("/", func(c *onihttp.Context) error {
            return c.JSON(200, onihttp.Map{"message": "Hello from OniWorks!"})
        })
    })

    if err := oni.Serve(); err != nil {
        log.Fatal(err)
    }
}
```

### Realtime in 20 lines

```go
hub := realtime.New(realtime.Options{Memory: mem})

// Server: route channel events
hub.Channel("chat.{room}", func(conn *realtime.Conn, e *realtime.Event) error {
    if e.Type == realtime.EventTypeSubscribe {
        return nil // runs on subscribe too: return an error here to deny access
    }
    return hub.Broadcast("chat."+e.Params["room"], e.Payload)
})

// Mount on the router
r.Get("/ws", hub.Handler())
```

```typescript
// Client (TypeScript) — npm install @oniworks/socket  (see client/)
import { OniSocket } from "@oniworks/socket"
const socket = new OniSocket("/ws")
socket.channel("chat.general").on("broadcast", (e) => appendMessage(e.payload))
socket.channel("chat.general").send("chat.message", { text: "hey!" })
```

Runnable apps live in [`examples/`](examples): a JSON API, a full-stack app, and a realtime chat.

---

## A closer look

Each block opens to show the API.

<details>
<summary><b>Query builder</b> — lazy, fluent, NULL-safe</summary>

Lazy, fluent, NULL-safe. Nothing executes until a terminal method is called:

```go
// Single row — returns ErrNotFound if no match
var user User
err := db.Table("users").Where("id = ?", id).First(&user)

// Multiple rows with eager loading (no N+1)
var posts []Post
err := db.Table("posts").
    With("Author", "Tags").
    Where("published = ?", true).
    OrderBy("created_at DESC").
    All(&posts)

// Pagination
var posts []Post
page, err := db.Table("posts").
    Where("user_id = ?", userID).
    Paginate(1, 20, &posts)
// page.Total, page.LastPage, page.From, page.To

// Cursor (keyset) pagination — scales past OFFSET
next, err := db.Table("posts").Where("published = ?", true).
    CursorPaginate("id", lastID, 20, &posts)

// Soft deletes — with the full lifecycle
db.Table("posts").SoftDelete().Where("user_id = ?", id).All(&posts)
db.Table("posts").SoftDelete().OnlyTrashed().Where("user_id = ?", id).Restore()

// Aggregates, atomic counters, upserts
total, _ := db.Table("orders").Where("status = ?", "paid").Sum("amount")
db.Table("posts").Where("id = ?", id).Increment("views", 1)
db.Table("settings").UpsertMap(
    database.Map{"key": "theme", "value": "dark"},
    []string{"key"}, []string{"value"},
)

// Grouped conditions + subqueries
db.Table("users").
    WhereGroup(func(q *database.Builder) {
        q.Where("role = ?", "admin").OrWhere("role = ?", "editor")
    }).
    WhereInSub("team_id", db.Table("teams").Select("id").Where("active = ?", true)).
    All(&users)

// Batch processing without loading everything
db.Table("events").ChunkByID(1000, func(batch []map[string]any) error {
    return process(batch)
})

// Transactions with savepoints (auto-rollback + re-panic on panic)
err := db.Transaction(func(tx *database.DB) error {
    tx.Table("accounts").Where("id = ?", from).Update(database.Map{"balance": newBal})
    return tx.Table("accounts").Where("id = ?", to).Update(database.Map{"balance": newBal2})
})

// Debugging: see the SQL without running it
sql, args, _ := db.Table("users").Where("active = ?", true).ToSQL()
```

</details>

<details>
<summary><b>Request validation</b> — bind and validate in one call</summary>

Bind and validate in one call:

```go
func createUser(c *onihttp.Context) error {
    var in struct {
        Name  string `json:"name"  validate:"required,min=2"`
        Email string `json:"email" validate:"required,email"`
    }
    if err := c.Validate(&in); err != nil {
        return err // 422 {"message":"validation failed","errors":{...}}
    }
    // in.Name and in.Email are valid
}
```

Nested structs validate recursively, unknown rule names fail loudly instead of
silently passing, and messages are customizable per validator
(`v.SetMessage("min", "{field} needs at least {param} characters")`) or per
field (`validate_msg:"required=Please enter your name"`).

</details>

<details>
<summary><b>End-to-end types</b> — Go structs and routes to TypeScript</summary>

Generate TS interfaces from your Go structs **and** a typed, dependency-free
fetch client from your named routes:

```go
frontend.GenerateTypes("app/models", "resources/ts/types.generated.ts")
frontend.GenerateClient(router.Routes(), "resources/ts/api.generated.ts",
    frontend.WithTypesImport("./types.generated"),
    frontend.WithRouteTypes("user.show", "", "User"),
    frontend.WithRouteTypes("user.create", "CreateUserRequest", "User"),
)
```

```typescript
import { api } from "./api.generated"

const user = await api.user.show({ id: 42 })          // Promise<User>
const made = await api.user.create({ name: "Alice" }) // typed body + response
// non-2xx throws ApiError with .status and the parsed body
```

</details>

<details>
<summary><b>Oni Socket</b> — the realtime platform</summary>

Oni Socket is not just a WebSocket wrapper — it is a full realtime platform:

- **Channel routing** with `{param}` captures
- **Presence** — know who is online per channel, across nodes, refreshed automatically
- **Backpressure** — bounded send buffer per connection; a slow client is disconnected and resumes instead of silently missing events; each broadcast is encoded once, its cost is independent of how many connections the node holds, and frames queued for a connection go out in a single write
- **Per-connection auth** (JWT or session, during HTTP upgrade)
- **Reconnect/resume** with a server-side event buffer: the client re-subscribes and sends `oni:resume` with its last event ID (buffers evict when idle)
- **Cross-node broadcast** via Oni Memory pub/sub (no Redis required by default) — covered by a real two-node integration test: a broadcast originating on node 2 reaches node 1's clients exactly once. See the [scaling guide](docs/scaling.md).

```go
hub := realtime.New(realtime.Options{
    Memory: mem,
    AuthFunc: func(r *http.Request) (int64, error) {
        // return userID from session/JWT
    },
})

hub.Channel("orders.{userID}", func(conn *realtime.Conn, e *realtime.Event) error {
    if e.Type == realtime.EventTypeSubscribe {
        return nil // handlers also run on subscribe: return an error to deny it
    }
    hub.Push(conn.ID(), &realtime.Event{Type: "order.update", Payload: e.Payload})
    return nil
})

hub.Presence("room.{id}")  // tracks who's online per room

r.Get("/ws", hub.Handler())
```

</details>

<details>
<summary><b>Oni Memory</b> — the distributed in-memory store</summary>

```go
mem := memory.New(memory.Options{
    Persist:      true,                       // snapshot on shutdown
    BindAddr:     ":7946",                    // enable TCP gossip for multi-node
    NodeID:       "node-1",                   // stable per node (multi-node)
    GossipSecret: os.Getenv("GOSSIP_SECRET"), // same on every node
})

mem.Set("session:abc", data, 2*time.Hour)
mem.Incr("page:views")                          // atomic counter
lease, err := mem.Lock(ctx, "job:billing", 30*time.Second) // cluster-wide, fencing token: lease.Token()

cancel := mem.Subscribe("orders.*", func(topic string, payload any) {
    // fan-out pub/sub — ~20M effective messages/sec
})
```

OniWorks is memory-first: every subsystem has an in-process backend, so a
single node needs no external services. For multi-node, choose your transport — the built-in gossip cluster
(HMAC challenge-response auth — the secret never goes on the wire — and
vector-clock LWW with delete tombstones)
or Redis (`memory.Options{RedisURL}`). Sessions and the queue have Redis
drivers too. See [docs/scaling.md](docs/scaling.md).

</details>

<details>
<summary><b>CLI</b> — every <code>oni</code> command</summary>

```bash
oni new <name>                  Create a new project (with .air.toml for hot reload)
oni new <name> --frontend       Create with Vite + TypeScript + Tailwind
oni new <name> --force          Overwrite an existing directory

oni serve                       Start dev server (uses Air if installed)
oni build                       Compile production binary
oni deploy --domain myapp.com   Deploy with Let's Encrypt TLS

# Generators
oni make:controller <Name>      HTTP controller
oni make:model <Name>           Database model
oni make:migration <name>       Migration file
oni make:middleware <Name>      Middleware
oni make:job <Name>             Background job
oni make:mail <Name>            Mailer
oni make:seeder <Name>          Database seeder
oni make:channel <Name>         WebSocket channel handler
oni make:policy <Name>          Authorization policy
oni make:test <Name>            Test scaffold
oni make:resource <Name>        Controller + model + migration

# Database
oni migrate                     Run pending migrations
oni migrate:rollback            Rollback last batch
oni migrate:fresh               Drop all + re-run
oni migrate:status              Show status table
oni db:seed                     Run seeders

# Operations
oni queue:work                  Start queue worker
oni schedule:run                Run scheduled tasks
oni route:list                  List all routes (--json for tooling)
oni key:generate                Generate APP_KEY (--force to replace an existing one)
oni health                      Run health checks
```

</details>

---

## Performance

The router is a per-method radix tree with pooled contexts and precomposed
middleware chains — dispatch is **zero-allocation** and independent of how many
routes you register (`go test -bench . ./framework/routing/`, Ryzen 9 7940HS):

| Hot path (63 registered routes) | ns/op | allocs/op |
|---|---|---|
| Static route | **47** | **0** |
| Param route (`/users/:id`) | **56** | **0** |
| Param route + 3 middleware | **60** | **0** |
| Wildcard (`/static/*filepath`) | **54** | **0** |

CI enforces this: a perf gate fails the build on any allocation regression, and
a stress smoke runs on every push.

<details>
<summary><b>Under concurrent load</b> — the full stress run</summary>

Under concurrent load (`testing/stress`: 50 workers, 8 s per test, Go 1.25, Windows, Ryzen 9 7940HS, client and server in one process). One run on 2026-12-10 against a local PostgreSQL 18; the Oni Socket rows are from a later run the same day, after the hub's write path was changed:

| Component | Test | Throughput | p99 latency |
|---|---|---|---|
| HTTP router | GET, in-process | **1.9M req/s** | < 0.1 ms |
| HTTP router | GET with 2 params, in-process | **1.7M req/s** | < 0.1 ms |
| HTTP router | POST + JSON bind, in-process | **1.2M req/s** | 0.4 ms |
| HTTP router | GET over TCP, keep-alive | **212K req/s** | 1.7 ms |
| Oni Memory | Get (10K keys) | **9.1M ops/s** | < 0.1 ms |
| Oni Memory | Incr (50-way contention) | **5.2M ops/s** | < 0.1 ms |
| Oni Memory | Pub/Sub, 20 subscribers | **1.4M publishes/s** (27.9M deliveries/s) | 1.0 ms |
| PostgreSQL | SELECT by primary key | **191K qps** | 1.0 ms |
| PostgreSQL | INSERT | **55K qps** | 2.0 ms |
| PostgreSQL | Transaction (read + write) | **16.6K tx/s** | 15 ms |
| Oni Socket | Broadcast fan-out to 50 connections | **3.5M deliveries/s** (69K broadcasts/s) | |
| Oni Socket | Inbound to a channel handler, 50 connections | **900K msg/s** | |
| Oni Socket | Round trip through a channel handler, 50 connections | **469K msg/s** | 1.0 ms |
| Oni Socket | Broadcast delivery | **100%** (13,811,250 / 13,811,250), no connection dropped | |

How to read it:

- The in-process rows include building each test request, so they understate the router; the microbenchmarks above are the router's own cost.
- The Oni Socket rows drive the real hub: `hub.Broadcast` to 50 subscribers as fast as they drain, clients sending to a channel handler, and a send-and-reply through a handler.
- Numbers move between runs on this laptop. Across four runs the same day the in-process and Oni Memory rows were up to a third lower than shown (Incr between 3.3M and 5.2M ops/s), and broadcast fan-out measured 3.5M to 4.0M deliveries/s.
- These are Windows numbers. Loopback TCP is cheaper on Linux, so the TCP and WebSocket rows should rise there; a Linux run is planned.
- Nothing here measures a cluster yet: gossip replication and coordinated operations (locks, compare-and-swap, the shared queue) have no published numbers.

Run it yourself: `go run ./testing/stress --workers 50 --duration 8s`

</details>

---

## Documentation

| Guide | |
|---|---|
| [Getting Started](docs/getting-started.md) | Install, scaffold, first app |
| [Routing](docs/routing.md) | Routes, params, middleware, groups |
| [Database & ORM](docs/database.md) | Query builder, eager loading, migrations |
| [Authentication](docs/auth.md) | JWT, session auth, CSRF, RBAC |
| [Realtime — Oni Socket](docs/realtime.md) | WebSockets, channels, presence |
| [Oni Memory](docs/memory.md) | KV store, pub/sub, distributed mode |
| [Scaling](docs/scaling.md) | Multi-node deployment — gossip vs Redis |
| [Frontend](docs/frontend.md) | Vite + TypeScript + Tailwind integration |
| [CLI Reference](docs/cli.md) | All `oni` commands |
| [Testing](docs/testing.md) | HTTP test helpers, fakes for mail / queue / storage |

**Codebase handbook** — for working on OniWorks itself; every statement is tied to the source file that shows it:
[Architecture](docs/codebase/ARCHITECTURE.md) ·
[Repository map](docs/codebase/STRUCTURE.md) ·
[Technology stack](docs/codebase/STACK.md) ·
[Conventions](docs/codebase/CONVENTIONS.md) ·
[Integrations](docs/codebase/INTEGRATIONS.md) ·
[Testing](docs/codebase/TESTING.md) ·
[Known concerns](docs/codebase/CONCERNS.md)

<details>
<summary><b>Project layout</b></summary>

```
oniworks/
├── cmd/oni/          CLI (oni new, oni serve, oni make:*, oni migrate, ...)
├── framework/
│   ├── app/          Application bootstrap & IoC container
│   ├── http/         Router, context, middleware, validation binding
│   ├── routing/      Route groups, named routes, trie-based dispatch
│   ├── database/     Query builder, NULL-safe scanner, eager loading
│   ├── migrations/   Schema migration engine (Up/Down, batch rollback)
│   ├── seeder/       Database seeders
│   ├── auth/         JWT, sessions, bcrypt, CSRF, per-request auth
│   ├── roles/        RBAC — roles & permissions with wildcard support
│   ├── realtime/     Oni Socket — WebSocket hub, channels, presence
│   ├── memory/       Oni Memory — distributed KV + pub/sub + TTL
│   ├── queue/        Job queue (memory, Oni Memory + Redis drivers, exponential backoff)
│   ├── scheduler/    Cron-style task scheduler (robfig/cron)
│   ├── mail/         SMTP mailer with template support
│   ├── storage/      File storage (local + S3-compatible)
│   ├── validation/   Struct-tag validation with custom rules
│   ├── config/       .env + YAML config
│   ├── secrets/      AES-256-GCM encrypted secrets
│   ├── logging/      Structured logger (slog)
│   ├── errors/       Rich debug pages (dev) / clean JSON (prod)
│   ├── health/       Health check endpoints
│   ├── metrics/      Prometheus metrics
│   ├── admin/        Auto-generated CRUD admin panel
│   ├── deploy/       Caddy integration + auto TLS
│   ├── backup/       Database backup & restore
│   └── frontend/     Vite manifest loader + TypeScript type generator
├── testing/
│   ├── stress/       Load test suite (HTTP, Memory, PostgreSQL, WebSocket)
│   └── onigram/      Integration test application
├── client/           Oni Socket TypeScript client (@oniworks/socket)
├── stubs/            Code generation templates
├── examples/         Example applications
└── docs/             Guides and the codebase handbook
```

</details>

> 📖 Full documentation site — coming soon at **oniworks.dev**

---

## Status

OniWorks is a passion project: the framework comes first, and side projects built on it
(such as OniMail) wait until it is finished.

**v1.0.0 + audit pass 3 + cluster coordination (on `main`, not yet tagged).** The framework has been through
three full audit-and-hardening passes (security defaults, data-layer correctness,
concurrency under load, multi-node behavior, hot-path performance) — every fix locked in
with a regression test. 32 test packages, a live-Postgres integration suite, a two-node
realtime integration test, and CI running the race detector, a three-process chaos test of
the cluster, a perf-regression gate, a stress smoke, and a coverage ratchet.

**Still open**

- [ ] Mail verified end to end against a real SMTP server
- [ ] Hosted documentation site (oniworks.dev)
- [ ] OniMail package (on hold until the framework is finished)
- [ ] OAuth / social login, 2FA, image processing (post-1.0)

<details>
<summary><b>What is done</b></summary>

- [x] Core HTTP layer + radix-tree router (zero-alloc dispatch)
- [x] Query builder — NULL-safe scanner, eager loading, upsert, aggregates, chunking, cursor pagination
- [x] Pagination + full soft-delete lifecycle (`OnlyTrashed`, `Restore`)
- [x] Request validation (`c.Validate()`, nested structs, custom messages)
- [x] Auth (JWT + sessions + CSRF + RBAC) — hardened, session rotation on login/logout
- [x] Oni Socket (WebSocket realtime) — cross-node broadcast + presence, verified by integration test
- [x] Oni Memory (distributed KV + pub/sub) — authenticated gossip or Redis sync
- [x] Cluster coordination in Oni Memory — locks with fencing tokens, compare-and-swap,
      linearizable reads and a shared queue on a built-in consensus log; chaos-tested with
      real processes
- [x] Queue (at-least-once; memory, Oni Memory, Redis) + scheduler
- [x] Sessions — shared cluster-wide via Oni Memory (Redis driver optional)
- [x] Mail + storage (local + S3) — mail is unit-tested but has not yet been sent through
      a real SMTP server
- [x] CLI generator (`oni make:*`) + working scaffold loop
- [x] Admin panel (fail-closed auth, CSRF)
- [x] Vite + TypeScript + Tailwind v4 + typed API client generation
- [x] TS realtime client (`@oniworks/socket`)
- [x] Stress suite + CI gates
- [x] `v1.0.0` tagged — CI fully green (race detector, live Postgres, perf gate, stress)
- [x] Audit pass 3 — ~65 fixes: login cookie, gossip auth, proxy IP spoofing, Redis queue
      poison jobs, multi-node scheduler/presence/broadcast, validation, admin, migration lock

</details>

<details>
<summary><b>Upgrading from v1.0.0</b> — behavior changes on <code>main</code></summary>

Audit pass 3 changes behavior in a few places:

- **Gossip cluster** — new handshake (HMAC challenge-response). Upgrade every node
  together; old and new nodes cannot connect to each other.
- **Sessions** — `_auth_user_id` is stored as a string (IDs above 2^53 survived JSON
  stores incorrectly). Use `guard.UserFromSession`; code that type-asserts `int64` breaks.
- **Column mapping** — untagged acronym fields map to `author_id`, `id`, `http_code`
  (previously `author_i_d`, `i_d`, …). Add `db` tags if your schema used the old names.
- **Queries** — a failing `AfterFind` hook now fails the query; `WhereIn`/`WhereNull`
  reject column names that aren't plain identifiers.
- **Uploads** — `UploadConfig.MaxSize` also caps the whole request; `Store` never
  overwrites, so use the path it returns.
- **Realtime** — slow clients are disconnected (they reconnect and resume) instead of
  silently losing events; channel names are limited to letters, digits, `.`, `_`, `-`;
  max 256 subscriptions per connection; connection IDs and presence keys changed format.
- **Removed** — client `joining()`/`leaving()` (never fired), `ClockValue.Equal`,
  `EventTypeDisconnect`, `deploy.Manager.GenerateCaddyJSON`, the `oni make …` / `oni secrets …`
  group aliases (use `oni make:*` / `oni secrets:*`).
- **CLI** — `oni key:generate` refuses to replace an existing `APP_KEY` without `--force`;
  `oni make:*` refuses to overwrite files.

</details>

See [ROADMAP.md](ROADMAP.md) for the current state, what is next and the milestone history,
[docs/codebase/CONCERNS.md](docs/codebase/CONCERNS.md) for known defects and limits, and
[CHANGELOG.md](CHANGELOG.md) for the full list of changes — including **breaking changes** if you're upgrading from
an earlier checkout.

### OniMail — on hold

OniMail is a self-hosted, Gmail-style private email platform built on top of OniWorks. It is **on hold**: finishing the framework comes first. It lives outside this repository and will be released as a **separate package** when work resumes.

> ⏸️ **Paused** — a prototype has working core SMTP/IMAP/webmail, but several production features (admin UI, S3 storage, auto-TLS, quota enforcement) were not finished.

**What it is meant to include:**
- Full SMTP + IMAP4rev2 server
- Gmail-quality webmail (TypeScript + Tailwind)
- Real-time inbox via Oni Socket
- DKIM / SPF / DMARC authentication
- Marketing campaigns with open/click tracking

---

## Contributing

```bash
git clone https://github.com/onipixel/oniworks
cd oniworks
go mod download
go test ./...

# Run stress tests
go run ./testing/stress --workers 50 --duration 8s
```

`go test ./...` needs only Go: tests that want PostgreSQL or Redis skip
without them. [docs/codebase/TESTING.md](docs/codebase/TESTING.md) lists the
gated suites and the exact commands CI runs; [CONTRIBUTING.md](CONTRIBUTING.md)
covers the workflow.

---

## License

MIT — see [LICENSE](LICENSE).

<div align="center">
<sub>Built by <a href="https://github.com/onipixel">OniPixel</a> · <a href="https://github.com/onipixel/oniworks">github.com/onipixel/oniworks</a></sub>
</div>

# Repository map

## Where to start

The repository is one Go module, `github.com/onipixel/oniworks`, plus a demo
app with its own module and a TypeScript package.

### Runnable units

| Path | What it is |
|---|---|
| [cmd/oni](../../cmd/oni) | The `oni` CLI (cobra). Commands are registered in `init` in [main.go](../../cmd/oni/main.go) and implemented in [commands.go](../../cmd/oni/commands.go), which also holds the text of the project `oni new` generates |
| [examples/api](../../examples/api/main.go) | JSON API using only the core HTTP path. The best first read |
| [examples/fullstack](../../examples/fullstack/main.go) | HTTP, WebSocket, Vite, Oni Memory, queue and mail together |
| [examples/realtime-chat](../../examples/realtime-chat/main.go) | Oni Socket channels |
| [testing/stress](../../testing/stress/main.go) | Load tester for the router, Oni Memory, PostgreSQL and the WebSocket hub. CI runs it as a smoke test |
| [testing/onigram](../../testing/onigram) | A full demo app. Separate module `onigram` that points at the repository root with a `replace` directive, so `go build ./...` from the root does not build it |

### Libraries

Everything under [framework/](../../framework) is a library; none of it is
`package main`.

| Package | Owns |
|---|---|
| `app` | Application bootstrap, the IoC container, service providers |
| `http` | The server kernel, `Context`, request binding, responses, uploads, trusted proxies |
| `routing` | The router: per-method segment trees, groups, named routes |
| `middleware` | Logger, Recovery, CORS, Compress, CSRF, RateLimit, Timeout, Auth, AuthJWT, sessions |
| `errors` | The environment-aware error handler and debug pages |
| `config` | `.env` loading and YAML/TOML config with dot-notation keys |
| `validation` | Struct-tag validation |
| `database` | Query builder, scanner, relations, transactions; PostgreSQL and MySQL |
| `migrations`, `seeder` | Schema migrations and seed data |
| `auth`, `roles` | Session and JWT authentication; RBAC |
| `session` | Server-side sessions; stores in `session/drivers` (memory, Oni Memory, Redis) |
| `queue` | The job manager; backends in `queue/drivers` (memory, Oni Memory, Redis) |
| `memory` | Oni Memory: keys, counters, pub/sub, gossip, and the coordination layer. `memory/internal/raft` is its consensus core |
| `realtime` | Oni Socket: the WebSocket hub, channels, presence, resume |
| `scheduler` | Cron scheduling with an optional cluster lock |
| `storage` | File disks: local and S3-compatible |
| `mail` | SMTP mailer |
| `secrets` | AES-256-GCM encrypted secrets |
| `backup` | Database dump and restore through `pg_dump`/`mysqldump` |
| `deploy` | Runs Caddy as a TLS reverse proxy |
| `frontend` | Vite asset serving; TypeScript type and API-client generation |
| `health`, `metrics`, `logging` | Health checks, Prometheus metrics, `slog` setup |
| `admin` | The generated CRUD admin panel |
| `testing` | Test helpers for applications: an in-process app client and fakes |

Outside `framework/`:

- [stubs/](../../stubs) embeds the `*.stub` templates behind `oni make:*`.
- [client/](../../client) is the TypeScript Oni Socket client, published as
  `@oniworks/socket`. `client/dist/` is build output and is not tracked.
- [docs/](..) holds the user guides; [changelogs/](../../changelogs) the
  release notes.

### Not in the repository

`oni.exe`, `stress.exe` and the binaries and logs under `testing/onigram` are
local build output covered by `.gitignore`. A checkout may also hold a local
`sample/` directory (the OniMail prototype and documentation-site drafts); it
is not part of the repository.

## Where to make changes

| To | Start at | Tests |
|---|---|---|
| Add a middleware | A function returning `onihttp.MiddlewareFunc` in [framework/middleware](../../framework/middleware); copy the shape of `Recovery` or `Timeout`. To enable it by default, `Application.wireDefaults` in [application.go](../../framework/app/application.go) | [middleware_test.go](../../framework/middleware/middleware_test.go); chain order in `TestMiddlewareChain`, [router_test.go](../../framework/routing/router_test.go) |
| Change routing or HTTP-verb behavior | `Router.addRoute` and `Router.ServeHTTP` in [router.go](../../framework/routing/router.go); matching in `node.match`, [trie.go](../../framework/routing/trie.go) | [methods_test.go](../../framework/routing/methods_test.go), [router_test.go](../../framework/routing/router_test.go), and the allocation gate `TestPerfGate` in [perfgate_test.go](../../framework/routing/perfgate_test.go) |
| Add an `oni make:*` generator | 1. a new `stubs/<kind>.stub` (embedded automatically); 2. a command calling `makeStub` in [commands.go](../../cmd/oni/commands.go); 3. its output path in `stubOutputPathAt`; 4. registration in [main.go](../../cmd/oni/main.go) | `TestAllStubsRenderToValidGo` in [stubs_test.go](../../stubs/stubs_test.go); [make_test.go](../../cmd/oni/make_test.go), [stubpath_test.go](../../cmd/oni/stubpath_test.go) |
| Add a SQL dialect | The `Grammar` interface in [grammar.go](../../framework/database/grammar.go) and the driver switch in `Open`, [db.go](../../framework/database/db.go). Schema DDL is separate: [framework/migrations](../../framework/migrations) branches on the driver name | [builder_ext_test.go](../../framework/database/builder_ext_test.go) runs each case per driver through `newFakeDB` |
| Add a queue backend | Implement `queue.Driver` (its comment is the delivery contract) in [queue/drivers](../../framework/queue/drivers) | The shared `testCrashReap` in [drivers_test.go](../../framework/queue/drivers/drivers_test.go) |
| Add a session store | Implement `session.Store` in [session/drivers](../../framework/session/drivers); `Get` must return `ErrNotFound` for a missing ID | [memory_test.go](../../framework/session/drivers/memory_test.go), [redis_test.go](../../framework/session/drivers/redis_test.go) |
| Add a validation rule | Built in: a `case` in `Validator.applyRule`, [validator.go](../../framework/validation/validator.go). Per application: `Validator.Register` | [rules_test.go](../../framework/validation/rules_test.go), [validator_test.go](../../framework/validation/validator_test.go) |
| Add a coordinated Oni Memory operation | An `op*` constant and its case in `coordSM.apply`, [coordsm.go](../../framework/memory/coordsm.go); a `Store` method calling `runCmd`, [coordapi.go](../../framework/memory/coordapi.go). New state must also go through `snapshot` and `restore` | [coordsm_test.go](../../framework/memory/coordsm_test.go), [coordapi_test.go](../../framework/memory/coordapi_test.go); then the chaos test |

Two things to know before the last row. Operation codes are written into the
persisted coordination log, so existing constants must keep their values. And
`apply` sends every code from `opQPush` upward to the queue handler, so a new
non-queue operation cannot simply be appended to the list.

## Evidence

- Module layout: [go.mod](../../go.mod), [testing/onigram/go.mod](../../testing/onigram/go.mod)
- CLI registration: [cmd/oni/main.go](../../cmd/oni/main.go)
- Stub embedding: [stubs/stubs.go](../../stubs/stubs.go)
- Ignored build output: [.gitignore](../../.gitignore), [client/.gitignore](../../client/.gitignore)
- Operation codes and dispatch: [framework/memory/coordsm.go](../../framework/memory/coordsm.go)

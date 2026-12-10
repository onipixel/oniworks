# Technology stack

## Runtime and build requirements

| Requirement | Version | Established by |
|---|---|---|
| Go | 1.25.0 | `go` directive in [go.mod](../../go.mod); CI installs `1.25` in [ci.yml](../../.github/workflows/ci.yml) |
| PostgreSQL (integration tests) | 18 | The `postgres:18` service in [ci.yml](../../.github/workflows/ci.yml) |
| Node.js (TypeScript client) | 20 | `setup-node` in the `client` job of [ci.yml](../../.github/workflows/ci.yml). No `engines` field or `.nvmrc` pins it |
| TypeScript (client) | ^5.4 | [client/package.json](../../client/package.json); `strict`, target ES2020 in [client/tsconfig.json](../../client/tsconfig.json) |
| Vite ^6, Tailwind ^4 (demo app only) | | [testing/onigram/package.json](../../testing/onigram/package.json) |

There is no Makefile or task runner: the commands are plain `go` and `npm`.
The module has no `go.work`; `testing/onigram` is a second module that
replaces the root with `../../`.

Nothing in the framework requires an external service to start. MySQL is
supported by the query builder and migrations but has no live-server test;
its behavior is checked through generated SQL.

## Production and development dependencies

All direct dependencies in [go.mod](../../go.mod), by how they reach a build.

**In every application built on `framework/app`.** `app` imports `middleware`,
which imports `auth`, which imports `database`, so these are compiled in even
when unused. They contact nothing until you call them.

| Dependency | Used by |
|---|---|
| `gopkg.in/yaml.v3`, `BurntSushi/toml` | Config file loading ([config/loader.go](../../framework/config/loader.go)) |
| `jackc/pgx/v5` | PostgreSQL driver ([database/db.go](../../framework/database/db.go)); connects only in `database.Open` |
| `go-sql-driver/mysql` | MySQL driver, same file |
| `golang-jwt/jwt/v5` | JWT in [auth/guard.go](../../framework/auth/guard.go) |
| `golang.org/x/crypto` | `bcrypt` in `auth`; `scrypt` in `secrets` |

**Only when you import the package.**

| Dependency | Package | Note |
|---|---|---|
| `redis/go-redis/v9` | `memory`, `queue/drivers`, `session/drivers` | Compiled into anything that imports `memory` (so also `realtime`), because [memory/redis.go](../../framework/memory/redis.go) has no build tag. Connects only when `Options.RedisURL` is set or a Redis driver is constructed |
| `gorilla/websocket` | `realtime` | |
| `aws-sdk-go-v2` (+ `config`, `credentials`, `service/s3`) | `storage` | Local and S3 disks share the package, so the local disk pulls the SDK in too. `backup` imports `storage` |
| `prometheus/client_golang` | `metrics` | |
| `wneessen/go-mail` | `mail` | |
| `robfig/cron/v3` | `scheduler` | |

**Tooling only.** `spf13/cobra` is imported by [cmd/oni](../../cmd/oni) and
nothing under `framework/`.

### What is selected at runtime

The framework does not choose backends for you. There is no driver registry
and no configuration key that picks one: you construct the backend and pass
it in.

| Subsystem | Constructor | Choices |
|---|---|---|
| Sessions | `session.NewManager(store, ...)` | `drivers.NewMemoryStore`, `drivers.NewOniMemory`, `drivers.NewRedis` |
| Queue | `queue.NewManager(driver, opts)` | `drivers.NewMemory`, `drivers.NewOniMemory`, `drivers.NewRedis` |
| Oni Memory | `memory.New(Options)` | In-process when `BindAddr` and `RedisURL` are empty; gossip with `BindAddr`; Redis sync with `RedisURL` |
| Storage | `storage.NewManager(default, disks)` | `Local`, `S3` |
| Mail | `mail.New(Config)` / `NewFromConfig` | `smtp` (default) or a log file |

"Memory-first" in the guides therefore describes what the examples and the
generated project wire up, not a default enforced in code. `memory.New` is the
one constructor that falls back to in-process on its own.

## Evidence

- Versions: [go.mod](../../go.mod), [.github/workflows/ci.yml](../../.github/workflows/ci.yml), [client/package.json](../../client/package.json)
- The import chain `app` → `middleware` → `auth` → `database`: [framework/middleware/auth.go](../../framework/middleware/auth.go), [framework/auth/guard.go](../../framework/auth/guard.go)
- Transport selection in Oni Memory: `New` in [framework/memory/store.go](../../framework/memory/store.go)
- Constructors that require a backend: [framework/session/session.go](../../framework/session/session.go), [framework/queue/queue.go](../../framework/queue/queue.go), [framework/storage/storage.go](../../framework/storage/storage.go)
- Mail driver default: `New` and `NewFromConfig` in [framework/mail/mail.go](../../framework/mail/mail.go)

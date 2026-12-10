# Known concerns

Each item names the file that shows it. Nothing here was fixed while writing
the handbook; application code was left as it is. Items marked *by reading*
were found in the source and not exercised by a test.

## Observed limitations

### Defects

| Concern | Evidence | Impact |
|---|---|---|
| **`Application.Serve` starts the server with no read, write or idle timeout.** It builds `ServerConfig` from `server.host`, `server.port` and the TLS keys only, so the three timeouts are zero, which `net/http` treats as unlimited. `ServeAddr` uses `DefaultServerConfig()` (30 s / 30 s / 120 s) | `Serve` and `ServeAddr` in [framework/app/application.go](../../framework/app/application.go); `NewKernel` in [framework/http/kernel.go](../../framework/http/kernel.go) | The path every generated app takes. A client that sends or reads slowly holds a connection open indefinitely |
| **Generated `.env` keys that nothing reads.** `QUEUE_DRIVER`, `MAIL_DRIVER`, `MAIL_HOST`, `MAIL_PORT`, and `queue.driver` in the generated `config/app.yaml`. `.env` values go to the process environment and never become config keys; `mail.NewFromConfig` reads config keys | The `.env` and `app.yaml` templates in [cmd/oni/commands.go](../../cmd/oni/commands.go); [framework/config/env.go](../../framework/config/env.go) | Editing those values changes nothing |
| **The generated mail settings select implicit TLS on port 1025.** An empty `mail.encryption` means TLS (STARTTLS only on port 587); the template sets port 1025 and no encryption. *By reading* | `New` in [framework/mail/mail.go](../../framework/mail/mail.go); the `app.yaml` template | A local mail catcher speaks plain SMTP, so sending likely fails until `mail.encryption` is set |
| **Settings made in code on `PgxConfig` are dropped.** `Open` calls `pgxpool.New` with `PgxConfig.ConnString()`, which re-parses the original connection string. *By reading* | `Open` in [framework/database/db.go](../../framework/database/db.go) | Pool options set on the struct (for example `MaxConns`) do not apply |
| **`Logger` records status 200 for a request whose handler returned an error.** The error handler writes the response after the middleware chain has returned; `Logger` reads the status inside the chain, where it is still the default. *By reading* | `Router.ServeHTTP` in [framework/routing/router.go](../../framework/routing/router.go); [framework/middleware/logger.go](../../framework/middleware/logger.go) | Access logs under-report errors that were returned and not written by the handler |
| **Cluster traffic is not encrypted or signed after the handshake.** The shared secret is checked once, when a link is set up; the stream that follows is plaintext. Only listed peers' addresses may connect, but someone on the network path can still read or alter traffic | `handshake` in [framework/memory/gossip.go](../../framework/memory/gossip.go); `allowedSource` in [members.go](../../framework/memory/members.go) | Sessions, the queue and realtime broadcasts ride on the store, so control of a link is control of the app. The cluster port has to stay on a private network or VPN; TLS between nodes would remove the requirement |
| **Three metrics are registered and never updated**: `JobsProcessed`, `JobsFailed`, `WebSocketConns` | [framework/metrics/metrics.go](../../framework/metrics/metrics.go); no other package references them | They always read zero |

### Gaps in checking

| Concern | Evidence | Impact |
|---|---|---|
| **The CI stress smoke cannot fail on errors it observes.** `main` prints results and never exits non-zero | [testing/stress/main.go](../../testing/stress/main.go) | The step catches only crashes and build failures |
| **`gofmt` is requested but not enforced**, and 16 files under `framework/` and `cmd/` are not gofmt-clean. No linter is configured | [CONTRIBUTING.md](../../CONTRIBUTING.md), [.github/workflows/ci.yml](../../.github/workflows/ci.yml) | Formatting drifts; a formatter run produces unrelated diffs |
| **Redis code paths do not run in CI.** The Redis queue and session tests skip without `REDIS_URL`, which CI never sets. Oni Memory's Redis transport has no test at all | [queue/drivers/drivers_test.go](../../framework/queue/drivers/drivers_test.go), [session/drivers/redis_test.go](../../framework/session/drivers/redis_test.go) | Regressions there would not be caught |
| **Mail has never been sent through a real SMTP server.** The tests replace the transport with one that captures the message, so `SMTPTransport` itself is not exercised. Development is on Windows with no mail server to connect to | [framework/mail/mail_test.go](../../framework/mail/mail_test.go), [framework/mail/mail.go](../../framework/mail/mail.go) | Connection, TLS and authentication behavior are unverified. The README and roadmap say so |
| **MySQL is never exercised against a server.** Its SQL is checked only as generated text | [database/builder_injection_test.go](../../framework/database/builder_injection_test.go) | Driver-level behavior is unverified |
| **Cluster tests are timing-sensitive under the race detector.** They use a 5 ms consensus tick, so a loaded run can change leaders mid-test | `coordCluster.start` in [memory/coord_test.go](../../framework/memory/coord_test.go) | Occasional CI failures unrelated to the change under test |
| **Coverage floor is 45%** against a stated target of 70% | [ci.yml](../../.github/workflows/ci.yml), [ROADMAP.md](../../ROADMAP.md) | |

### Limits accepted on purpose

Marked in the source with a `shortcut:` comment that says when to revisit.

| Where | Limit | When it matters |
|---|---|---|
| `Driver` in [queue/queue.go](../../framework/queue/queue.go) | The memory and Redis queue drivers have no per-reservation token. A job that ignores its context past the visibility timeout is delivered again, and the first worker's late acknowledgement clears the second's reservation | Jobs that ignore `ctx`, or a visibility timeout set below the 5-minute job timeout. The Oni Memory driver has tokens |
| `Incr` in [memory/store.go](../../framework/memory/store.go) | A counter that expires and is re-created can absorb old counts from a lagging node | Rate limits on a fixed key; use a key per time window |
| `catchUpState` in [memory/store.go](../../framework/memory/store.go) | A reconnecting peer is sent the full state, not a difference | Hundreds of thousands of keys |
| [memory/redis.go](../../framework/memory/redis.go) | The Redis transport has no catch-up after a reconnect | A node that missed updates stays behind until the next write to each key |
| `Members` in [realtime/presence.go](../../framework/realtime/presence.go) | Presence reads scan every key | Beyond roughly 10,000 connections |
| `ringBuffer.since` in [realtime/resume.go](../../framework/realtime/resume.go) | Resume orders events from other nodes by their wall clocks | Clock skew can skip a remote event on reconnect |
| [scheduler/scheduler.go](../../framework/scheduler/scheduler.go) | A scheduled run delayed past the next second takes its own lock key | A long pause can produce one duplicate run across the cluster |
| [memory/chaos_test.go](../../framework/memory/chaos_test.go) | The chaos test offsets clocks but never runs them fast or slow, and does not lose packets below TCP | Lease safety under clock drift is untested |

Operating limits of a cluster (majority requirement, the 4 MiB command cap,
tombstone lifetime, clock dependence of job availability) are documented for
operators in [docs/scaling.md](../scaling.md).

## Intent and implementation

Places where a document promises something the code does differently.

| Document says | Code does |
|---|---|
| The "Single node (default)" column in [docs/scaling.md](../scaling.md) | It is the recommended wiring, not a default in code: sessions, the queue and storage always need a backend passed in. Only `memory.New` falls back to in-process ([Technology stack](STACK.md)) |
| `realtime.Options.CheckOrigin`: "Defaults to allowing all origins" | Defaults to a same-origin check ([realtime/hub.go](../../framework/realtime/hub.go)). The code is the safer of the two; the comment is wrong |
| The `session` package comment: "A database store is also available" | The stores are memory, Oni Memory and Redis ([session/drivers](../../framework/session/drivers)) |

### Questions that need a maintainer's decision

1. **Formatting.** Should CI enforce `gofmt`, which means one formatting
   commit first?
2. **Stress smoke.** Should it fail the build when it records errors?
3. **Redis in CI.** Should CI run a Redis service so those drivers are
   tested, given Redis is now optional everywhere?
4. **Configuration model.** Should `.env` values feed config keys, or should
   the generated `.env` drop the keys nothing reads?

Settled while these pages were written: [CHANGELOG.md](../../CHANGELOG.md) is
the authoritative changelog; [ROADMAP.md](../../ROADMAP.md) carries the
current status; [HARDENING.md](../../HARDENING.md) is marked historical; and
OniMail and the documentation-site drafts live outside this repository.

## Evidence

- Server timeouts: [framework/app/application.go](../../framework/app/application.go), [framework/http/kernel.go](../../framework/http/kernel.go)
- CLI and generated project text: [cmd/oni/commands.go](../../cmd/oni/commands.go)
- Env loading: [framework/config/env.go](../../framework/config/env.go)
- Every `shortcut:` comment: search the tree for `shortcut:`
- CI: [.github/workflows/ci.yml](../../.github/workflows/ci.yml)
- Mail tests and their stand-in transport: [framework/mail/mail_test.go](../../framework/mail/mail_test.go)
- Misleading comments: `Options.CheckOrigin` in [framework/realtime/hub.go](../../framework/realtime/hub.go), the package comment in [framework/session/session.go](../../framework/session/session.go)

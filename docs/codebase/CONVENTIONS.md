# Development conventions

## Patterns in use

These are habits visible across the code. None is checked by a tool; see
[Enforced checks](#enforced-checks) for what is.

### Naming

- **Constructors.** A package named after its main type exports plain `New`:
  `memory.New`, `realtime.New`, `admin.New`. Otherwise `NewX`:
  `queue.NewManager`, `auth.NewGuard`, `drivers.NewRedis`.
- **Configuration.** A struct named `Options` ([memory/store.go](../../framework/memory/store.go),
  [queue/queue.go](../../framework/queue/queue.go)) or `Config` /
  `XxxConfig` ([database/db.go](../../framework/database/db.go),
  [middleware/cors.go](../../framework/middleware/cors.go)). Zero values mean
  "use the default", and the default is stated in the field's comment.
  `Default*Config` functions exist only for the database, sessions, the HTTP
  server and uploads.
- **Functional options** (`WithAuth`, `WithDevURL`, `WithRouteTypes`) are used
  only in `admin` and `frontend`.
- **Fields used only by tests** are unexported fields on the public struct,
  marked `// tests only` (`coordTick` in `memory.Options`).

### Errors

- **Sentinels** are `Err*` variables whose message starts with the package
  name (`memory: lock is held`), compared with `errors.Is`. The coordination
  API is the fullest example: `ErrLocked`, `ErrLeaseLost`, `ErrNotClustered`
  and `ErrTooLarge` in [memory/coordapi.go](../../framework/memory/coordapi.go),
  `ErrNoQuorum` in [memory/coord.go](../../framework/memory/coord.go).
- **Wrapping** uses `%w` with a `package: context` prefix.
- **Handlers return errors** instead of writing them; one error handler turns
  them into responses (see [Architecture](ARCHITECTURE.md)).
- **Panics are reserved** for `Must*` helpers (`MustOpen`, `MustMake`,
  `MustGet`), invalid configuration at construction (`RateLimit`, the Raft
  `Config`), programmer errors at registration (a duplicate route), and
  re-raising after cleanup (`Recovery`, a rolled-back transaction).
- A few constructors return no error and log instead: `memory.New` logs a
  failed gossip listen and carries on single-node.

### Package boundaries

- Pluggable backends sit in a `drivers/` subpackage behind an interface
  defined by the parent: `queue.Driver`, `session.Store`. The interface's doc
  comment is the contract; the one on `queue.Driver` spells out at-least-once
  delivery. Drivers assert the interface at compile time
  (`var _ queue.Driver = (*OniMemory)(nil)`).
- `internal/` is used once, for the consensus core
  [memory/internal/raft](../../framework/memory/internal/raft). It is a pure
  state machine with no I/O, which is what lets the simulator test it.

### Context, logging, comments

- `ctx context.Context` is always the first parameter.
- Logging is `log/slog` everywhere; components take a `*slog.Logger` and fall
  back to `slog.Default()`. Framework code does not print to stdout.
- A known limit taken on purpose is marked in the code as
  `// shortcut: <the limit>, <when to upgrade>`. [Known concerns](CONCERNS.md)
  lists them all.
- Cluster tests are named for the scenario they prove
  (`TestCoordLeaderFailover`, `TestClusterLockSurvivesLeaderLossThenExpires`).

## Enforced checks

Everything enforced is a step in one workflow,
[.github/workflows/ci.yml](../../.github/workflows/ci.yml), which runs on
pushes to `main` and on pull requests.

| Check | Command | Rule |
|---|---|---|
| Build | `go build ./framework/... ./cmd/... ./stubs/... ./examples/...` | Everything compiles, examples included |
| Vet | `go vet ./framework/... ./cmd/... ./stubs/...` | Examples are not vetted |
| Tests with the race detector | `go test -race ./framework/... ./stubs/... ./cmd/...` | No data race, no failing test. `-short` is not passed, so cluster tests run |
| PostgreSQL integration | `go test ./framework/database/ ./framework/migrations/ ./framework/admin/ -run 'Integration\|MigrateBatch' -v` | Against a real PostgreSQL 18 |
| Chaos | `ONIWORKS_CHAOS=1 go test -race ./framework/memory/ -run '^TestChaosCluster$' -v` | Coordination invariants under kills and partitions |
| Performance gate | `ONIWORKS_PERF_GATE=1 go test ./framework/routing/ -run TestPerfGate -v` | Zero allocations per dispatch on the router's hot paths |
| Stress smoke | `go run ./testing/stress --skip-db --workers 16 --duration 2s` | Only that it does not crash (see [Known concerns](CONCERNS.md)) |
| Coverage ratchet | `go test -coverprofile` over `./framework/...` | Total at least 45% |
| TypeScript client | `npm run typecheck`, `npm run build`, `npm test` in `client/` | Strict type check and the client tests |

### Asked for but not enforced

[CONTRIBUTING.md](../../CONTRIBUTING.md) asks for `gofmt`, doc comments on
exported identifiers and conventional commit messages. No CI step, linter
configuration or git hook checks any of them. In particular **`gofmt` is not
enforced and the tree is not gofmt-clean**: `gofmt -l` currently lists 16
files under `framework/` and `cmd/`. There is no `golangci-lint` or
`staticcheck` configuration.

## Evidence

- CI steps and the coverage threshold: [.github/workflows/ci.yml](../../.github/workflows/ci.yml)
- Performance limits: `TestPerfGate` in [framework/routing/perfgate_test.go](../../framework/routing/perfgate_test.go)
- Requested habits: [CONTRIBUTING.md](../../CONTRIBUTING.md)
- The driver contract: the comment on `Driver` in [framework/queue/queue.go](../../framework/queue/queue.go)
- Sentinel errors: [framework/memory/coordapi.go](../../framework/memory/coordapi.go), [framework/memory/coord.go](../../framework/memory/coord.go)
- Deliberate panics: `MustOpen` in [framework/database/db.go](../../framework/database/db.go), `tree.insert` in [framework/routing/trie.go](../../framework/routing/trie.go)

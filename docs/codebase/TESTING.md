# Testing

This page is about testing OniWorks itself. For testing an application built
on it (the in-process HTTP client and the mail, queue and storage fakes in
`framework/testing`), see [docs/testing.md](../testing.md).

## Run the tests

From the repository root, with Go 1.25 and nothing else installed:

```bash
go test ./...
```

That runs every package in the root module. Tests that need something you
have not provided skip themselves, so this passes on a bare machine. The
demo app `testing/onigram` is a separate module and is not included.

To match CI ([.github/workflows/ci.yml](../../.github/workflows/ci.yml)):

```bash
go build ./framework/... ./cmd/... ./stubs/... ./examples/...
go vet ./framework/... ./cmd/... ./stubs/...
go test -race ./framework/... ./stubs/... ./cmd/...
```

The race detector needs cgo, so a C compiler. Two failures in this
repository's history appeared only under `-race` in CI, because the detector
slows the cluster tests enough to change their timing.

### Gated tests

| Variable | Enables | Without it |
|---|---|---|
| `ONIWORKS_TEST_DSN` | PostgreSQL integration tests in `database`, `migrations` and `admin`. CI uses `postgres://postgres:password@127.0.0.1:5432/oniworks_test`. The tests create and drop their own tables: use a disposable database | Skipped |
| `ONIWORKS_CHAOS=1` | `TestChaosCluster`: three real node processes, about a minute | Skipped |
| `ONIWORKS_CHAOS_SEED`, `ONIWORKS_CHAOS_ROUNDS` | Replay a fault schedule (the seed is logged); number of faults, default 8 | Random seed |
| `ONIWORKS_PERF_GATE=1` | `TestPerfGate`, the router allocation gate | Skipped |
| `ONIWORKS_RAFT_SEED` | Replay one simulator seed exactly | All seeds |
| `ONIWORKS_RAFT_SEEDS`, `ONIWORKS_RAFT_DISK_SEEDS` | How many seeds the simulator runs: default 2000 in memory and 60 with the on-disk log | Defaults |
| `REDIS_URL` | The Redis queue and session driver tests | Skipped. CI does not set it, so these never run in CI |

`go test -short` additionally skips the multi-node tests and the CLI scaffold
test, and cuts the simulator to 200 seeds.

The remaining CI steps, each runnable locally:

```bash
ONIWORKS_TEST_DSN=... go test ./framework/database/ ./framework/migrations/ ./framework/admin/ -run 'Integration|MigrateBatch' -v
ONIWORKS_CHAOS=1 go test ./framework/memory/ -run '^TestChaosCluster$' -v
ONIWORKS_PERF_GATE=1 go test ./framework/routing/ -run TestPerfGate -v
go run ./testing/stress --skip-db --workers 16 --duration 2s
cd client && npm install && npm run typecheck && npm run build && npm test
```

The client tests import the compiled `dist/` output, so `npm run build` must
come before `npm test`.

## Coverage by behavior

| Area | Normal operation | Failure |
|---|---|---|
| Routing | `TestStaticRoute`, `TestParamRoute` in [router_test.go](../../framework/routing/router_test.go) | `TestNotFound`; `TestMethodNotAllowed`, `TestAutoOptions`, `TestImplicitHead` in [methods_test.go](../../framework/routing/methods_test.go) |
| Query builder | Generated SQL per driver in [builder_ext_test.go](../../framework/database/builder_ext_test.go); real queries in [integration_test.go](../../framework/database/integration_test.go) | Injection payloads rejected before reaching SQL, in [builder_injection_test.go](../../framework/database/builder_injection_test.go) |
| Queue | The same redelivery contract (`testCrashReap`) applied to every driver in [drivers_test.go](../../framework/queue/drivers/drivers_test.go) and [onimemory_test.go](../../framework/queue/drivers/onimemory_test.go) | A job popped but never acknowledged comes back; a poison job is dead-lettered; a late acknowledgement is refused with `ErrReservationLost`; a panicking job is recovered ([panic_test.go](../../framework/queue/panic_test.go)) |
| Consensus core | Scripted scenarios such as `TestFigure8` in [scenario_test.go](../../framework/memory/internal/raft/scenario_test.go) | The simulator in [sim_test.go](../../framework/memory/internal/raft/sim_test.go): drops, duplicates, delays, reorders, partitions and crashes messages from one seed, checking safety after every step |
| Coordination on a real cluster | `TestCoordReplicatesInOrder` in [coord_test.go](../../framework/memory/coord_test.go); `TestClusterCGetIsLinearizable`, `TestClusterCASRace` in [coordapi_test.go](../../framework/memory/coordapi_test.go) | `TestCoordLeaderFailover`, `TestCoordFullRestart`, `TestCoordSnapshotCatchUp`, `TestCoordNoQuorum` |
| Coordination across real processes | [chaos_test.go](../../framework/memory/chaos_test.go): three processes run locks, CAS and the queue against each other | Kills without shutdown, partitions, silent drops, slow links and skewed clocks; afterwards it checks fencing tokens, single lock holder, no stale reads, no lost or phantom increments, agreement, and every job run |
| Gossip | `TestGossipHandshakeMatch` in [gossip_test.go](../../framework/memory/gossip_test.go) | `TestGossipHandshakeRejectsWrongSecret`, `TestGossipHandshakeNeverSendsSecret`, `TestMsgFrameRejectsOversize` |
| Realtime | Two nodes, two hubs, two WebSocket clients in [multinode_test.go](../../framework/realtime/multinode_test.go): a broadcast reaches the other node's client exactly once | Single-node double-delivery regression, same file |
| CLI | `oni new`, build, `make:controller`, rebuild in [scaffold_test.go](../../cmd/oni/scaffold_test.go) | `oni make:*` refuses to overwrite ([make_test.go](../../cmd/oni/make_test.go)) |
| TypeScript client | Subscribe, dispatch, resume after reconnect in [oni-socket.test.mjs](../../client/oni-socket.test.mjs) | Duplicate events dropped by ID |

The chaos checker is itself tested: `TestChaosCheckerCatchesViolations` feeds
it one planted violation per invariant, so a checker that cannot fail would
be caught.

### What needs an external service

- **PostgreSQL**: the integration suites. Everything else in `database` runs
  against a fake driver.
- **Redis**: the Redis queue and session drivers. Oni Memory's Redis transport
  has no test.
- **MySQL**: nothing. No test connects to a MySQL server.
- **SMTP**: nothing. The mail tests swap in a transport that captures the
  message, so no test talks to a mail server (see
  [Known concerns](CONCERNS.md)).
- **Network**: the scaffold test builds a generated project and may download
  modules.

### The stress tool

[testing/stress](../../testing/stress/main.go) loads the router, Oni Memory,
PostgreSQL and the WebSocket hub and prints throughput. Flags: `--workers`
(default 50), `--duration` (default 8s), `--db` (a PostgreSQL DSN),
`--skip-db`, `--skip-ws`. It is a measurement tool: it reports errors it sees
but does not exit non-zero for them.

## Evidence

- CI commands and the job-level DSN: [.github/workflows/ci.yml](../../.github/workflows/ci.yml)
- Gates: [framework/database/integration_test.go](../../framework/database/integration_test.go), [framework/routing/perfgate_test.go](../../framework/routing/perfgate_test.go), [framework/memory/chaos_test.go](../../framework/memory/chaos_test.go), [framework/memory/internal/raft/sim_test.go](../../framework/memory/internal/raft/sim_test.go)
- Redis skip: [framework/queue/drivers/drivers_test.go](../../framework/queue/drivers/drivers_test.go), [framework/session/drivers/redis_test.go](../../framework/session/drivers/redis_test.go)
- Client test setup: [client/package.json](../../client/package.json)
- Contributor instructions: [CONTRIBUTING.md](../../CONTRIBUTING.md)

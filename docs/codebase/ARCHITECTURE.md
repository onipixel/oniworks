# Architecture

OniWorks is a library. There is no OniWorks server process: an application is
your own `main` package linking the packages under `framework/`. This page
describes what runs inside that process, what crosses process boundaries, and
one request traced through the code.

## Components and boundaries

### Inside one application process

| Component | Owns | Defined in |
|---|---|---|
| `app.Application` | Bootstrap: the container, config, router and logger; provider `Register`/`Boot`; starting the server | [framework/app/application.go](../../framework/app/application.go) |
| `app.Container` | Bindings, singletons and aliases; `Make` returns an error when nothing is bound | [framework/app/container.go](../../framework/app/container.go) |
| `http.Kernel` | The `net/http` server: listen, SIGINT/SIGTERM, graceful shutdown (30 s when unset) | [framework/http/kernel.go](../../framework/http/kernel.go) |
| `routing.Router` | The route table (one segment tree per HTTP method), global and per-route middleware, 404/405, automatic `OPTIONS` and `HEAD` | [framework/routing/router.go](../../framework/routing/router.go), [trie.go](../../framework/routing/trie.go) |
| `http.Context` | One request: params, bound input, the response writer. Pooled; the router acquires and releases it | [framework/http/context.go](../../framework/http/context.go) |
| `errors.Handler` | Turning an error a handler *returned* into a response | [framework/errors/handler.go](../../framework/errors/handler.go) |
| `middleware.Recovery` | Turning a *panic* into a 500 | [framework/middleware/recovery.go](../../framework/middleware/recovery.go) |

Everything else is opt-in and owns its own state once you construct it:
`database.DB` (the connection pool), `memory.Store` (Oni Memory: keys, pub/sub,
peer links, the coordination log), `realtime.Hub` (WebSocket connections and
the channel index), `queue.Manager` (workers), `scheduler`, `session`. None of
them is created by `app.New()`.

Two ownership rules are easy to get wrong:

- **A `Context` belongs to the router.** `Router.ServeHTTP` calls
  `AcquireContext` and defers `ReleaseContext`. Keeping a context past the
  handler (a goroutine, a timeout) requires `Context.Detach()` or
  `WithContext`, which take it out of the pool. `middleware.Timeout` does this
  when it abandons a slow handler.
- **Returned errors and panics take different paths.** A returned error
  reaches `Router.OnError` after the whole middleware chain has unwound. A
  panic is caught inside the chain by `Recovery`.

### Across processes

Nodes of one application talk to each other only through Oni Memory
([framework/memory](../../framework/memory)). Each node dials every peer over
TCP (full mesh), authenticated by an HMAC challenge on a shared secret.

| State | Who decides | Consistency |
|---|---|---|
| Keys written with `Set`/`Delete`, counters (`Incr`), pub/sub | Every node, locally; changes are gossiped | Eventual: last write wins by vector clock, deletes leave tombstones, counters merge |
| Locks, `CompareAndSwapCtx`, `CGet`, the shared queue | The Raft leader orders commands; every node applies the same log in order ([coordsm.go](../../framework/memory/coordsm.go)) | Linearizable; needs a majority, otherwise `ErrNoQuorum` |
| Lease and job-visibility timeouts | The leader, as durations from when it applied the command | Safe when node clocks disagree |
| Realtime broadcast | The node that receives the event publishes it on Oni Memory pub/sub; each node delivers to its own sockets | Each event once per connection |

A single node runs the same state machine locally with no log, so application
code does not change when nodes are added. The design and its test strategy
are in [docs/design/onimemory-coordination.md](../design/onimemory-coordination.md);
operating limits are in [docs/scaling.md](../scaling.md).

## One end-to-end workflow

`GET /health` in [examples/api/main.go](../../examples/api/main.go).

**Start-up**

1. `app.New()` builds the container, `config.New()`, `routing.New()` and the
   logger.
2. `oni.Load(".env", "config/app.yaml")` reads configuration. A failure is
   stored, not raised: it comes back from `Serve`.
3. `oni.Use(...)` hands global middleware to `Router.Use`.
4. `oni.Route(func(r *routing.Router) {...})` runs the callback immediately.
   This is where application code hands its handlers to the framework:
   `r.Get`, `r.Group` and `g.Post` end in `Router.addRoute`, which inserts
   the route into that method's tree.
5. `oni.Serve()` returns the stored load error if any, boots providers, calls
   `wireDefaults` (installs the environment's error handler and one more
   `Recovery`), then builds an `http.Kernel` whose handler is the router and
   blocks in `Kernel.Serve`.

**Per request**

1. `net/http` calls `Router.ServeHTTP`.
2. The method's tree is matched: static segment first, then a parameter
   (`:id` or `{id}`), then a wildcard (`*rest`), backtracking out of dead
   ends. `HEAD` falls back to the `GET` route with the body dropped.
3. `AcquireContext` takes a `Context` from the pool; path parameters are
   pushed into it.
4. `chainFor(route)` returns the composed chain: global middleware outermost,
   then group and route middleware, then the handler. Chains are cached per
   route and rebuilt when middleware changes.
5. The handler runs. In the example it calls `c.JSON(200, ...)`, which writes
   the header once and encodes the body.
6. If the chain returned an error, `Router.OnError` writes the response.
7. `ReleaseContext` returns the context to the pool.

**Where it can fail**

| Failure | Handled by | Result | Test |
|---|---|---|---|
| No route for the path | `Router.ServeHTTP` | 404 JSON | `TestNotFound` in [router_test.go](../../framework/routing/router_test.go) |
| Path exists under another method | `methodNotAllowed` | 405 with `Allow` | `TestMethodNotAllowed` in [methods_test.go](../../framework/routing/methods_test.go) |
| Handler returns `*ValidationError` | `errors.Handler` | 422 with field errors | `TestHandlerValidationAndCommitted` in [handler_env_test.go](../../framework/errors/handler_env_test.go) |
| Handler returns any other error, production | `errors.Handler` | Generic 500, internals hidden | `TestProdHandlerHidesInternals`, same file |
| Handler panics | `middleware.Recovery` | 500 JSON, logged | `TestWireDefaultsRecoversPanicsAndHidesInternals` in [app_test.go](../../framework/app/app_test.go) |
| Handler is too slow, with `middleware.Timeout` | `Timeout` detaches the context | 503 | `TestTimeoutSlowHandlerReturns503` in [timeout_test.go](../../framework/middleware/timeout_test.go) |
| Config file fails to load | `Application.Serve` | Returns the error before listening | `TestLoadErrorFailsFast` in [app_test.go](../../framework/app/app_test.go) |

Debug error pages appear only when the environment is named `local`, `dev`,
`development` or `debug`. There is no per-request timeout unless the
application adds `middleware.Timeout`.

### A background job, for contrast

Submitting a job and finishing it are separate steps, and a job is not done
until it is acknowledged ([framework/queue/queue.go](../../framework/queue/queue.go)):

1. `Manager.Dispatch` serializes the job under its registered class name and
   calls `Driver.Push`. Dispatch returning means *stored*, not *run*.
2. A worker started by `Manager.Work` calls `Driver.Pop`, which reserves the
   payload instead of removing it.
3. `Payload.Unmarshal` looks the class up in the registry filled by
   `queue.Register`. An unknown class is retried, since during a rolling
   deploy only newer workers may know it.
4. The job's `Handle` runs with a 5-minute context.
5. Success calls `Driver.Ack`. Failure calls `Release` with exponential
   backoff, or `Dead` after `MaxAttempts`. A worker that dies before either
   leaves the reservation to expire, and the driver hands the job out again:
   delivery is at-least-once, so handlers must be idempotent.

## Evidence

- Bootstrap, `Serve`, `wireDefaults`: [framework/app/application.go](../../framework/app/application.go)
- Dispatch, chain building, 404/405/`OPTIONS`/`HEAD`: [framework/routing/router.go](../../framework/routing/router.go)
- Matching order and pattern syntax: [framework/routing/trie.go](../../framework/routing/trie.go)
- Context pooling, `Detach`, `JSON`, `Validate`: [framework/http/context.go](../../framework/http/context.go)
- Error handler and debug environments: [framework/errors/handler.go](../../framework/errors/handler.go)
- Queue delivery contract (the comment on `Driver`) and `Manager.process`: [framework/queue/queue.go](../../framework/queue/queue.go)
- Coordinated operations and the state machine: [framework/memory/coordapi.go](../../framework/memory/coordapi.go), [coordsm.go](../../framework/memory/coordsm.go), [coord.go](../../framework/memory/coord.go)
- Multi-node behavior under kills and partitions: `TestChaosCluster` in [framework/memory/chaos_test.go](../../framework/memory/chaos_test.go)

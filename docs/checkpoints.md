# Checkpoints and storage ownership

In the pure-Go Harnest Loop runtime, storage is split cleanly between durable
conversation state (`harnest.SessionStore`) and execution durability
(`harnest.DurabilityStore`):

- **`SessionStore`** persists committed multi-turn conversation history,
  public/server state, TTL, user indexes, active checkpoint metadata, and
  durable tool journals (`GetSession`, `PutSession`, `DeleteSession`,
  `ListSessions`, `GetJournal`, `PutJournal`).
- **`DurabilityStore`** persists run statuses for `/responses/{id}`, active
  continuation waits (`approval`, `client_tool`, or mid-turn `SuspendInfo`),
  distributed leases (`AcquireLease`, `ReleaseLease`), and A2A tasks.
- **`LeasedDurabilityStore`** extends `DurabilityStore` with `RenewLease`,
  `GetLeaseOwner`, `SaveSignal`, and `ConsumeSignal`.
- **`DurabilityCodec`** customizes serialization of durable checkpoints and
  journal values (`Encode`, `Decode`).

## Opt-in Go store modules

To keep the default ~24 MB `harnest` CLI binary lean, heavy database drivers
live in separate opt-in Go modules under `sdk/go/stores/`:

### PostgreSQL (`github.com/usefused/harnest/sdk/go/stores/postgres`)

Backed by `pgx/v5`:

```go
package main

import (
    "context"
    "os"

    "github.com/usefused/harnest/sdk/go/harnest"
    "github.com/usefused/harnest/sdk/go/stores/postgres"
)

func configureStores(ctx context.Context) error {
    store, err := postgres.New(ctx, postgres.Config{
        DSN:          os.Getenv("DATABASE_URL"),
        TablePrefix:  "harnest_",
        CreateSchema: true,
    })
    if err != nil {
        return err
    }
    harnest.RegisterSessionStore(store, "tenant_id")
    return nil
}
```

### Redis (`github.com/usefused/harnest/sdk/go/stores/redis`)

Backed by `go-redis/v9`:

```go
package main

import (
    "os"

    "github.com/usefused/harnest/sdk/go/harnest"
    "github.com/usefused/harnest/sdk/go/stores/redis"
)

func configureRedis() error {
    store, err := redis.New(os.Getenv("REDIS_URL"), "harnest")
    if err != nil {
        return err
    }
    harnest.RegisterSessionStore(store, "tenant_id")
    return nil
}
```

You can also wrap an existing `*goredis.Client` with
`redis.NewWithClient(client, prefix)`.

## Registering custom stores in Go

In Go-authored agents (`agent.go` or `lifecycle/*.go` using
`github.com/usefused/harnest/sdk/go/harnest`):

- `harnest.RegisterSessionStore(store, protectedStateKeys...)` — installs a
  custom `SessionStore` and marks client-immutable state keys.
- `harnest.RegisterProtectedStateKeys(keys...)` — appends protected state keys
  without replacing the store.
- `harnest.RegisterDurabilityStore(store)` — installs a custom
  `DurabilityStore` (or `LeasedDurabilityStore`).
- `harnest.RegisterDurabilityCodec(codec)` — installs a custom
  `DurabilityCodec`.
- `harnest.RegisterMemoryStore(store)` — installs scoped long-term memory.
- `harnest.RegisterAssetStore(store)` — installs session-scoped media storage.
- `harnest.RegisterCustomStore(name, store)` — registers a named `CustomStore`
  accessible via unit context (`ctx.storage(name).call(...)`).

## Durable agents, graphs, and steps

Wrap an `*harnest.Agent` or `*harnest.Graph` with `NewDurableAgent` /
`NewDurableGraph` (`DurableConfig{Enabled, LeaseTTL, CheckpointEvery}`) for
checkpointed execution. Inside Go tool or graph logic, use
`harnest.DurableStep[T](ctx, store, sessionID, key, fn)` to journal expensive
steps once per session/key and replay cached values on recovery. Failed steps
are never journaled so retries execute cleanly.

For polyglot folder units (`tools/`, `tasks/`, `cron/`), declare `durable`
options in Go (`unit.Tool(...).Durable()`), TypeScript (`@harnest/unit`), or
stdlib Python (`unit`), and use `ctx.journal` to cache idempotent step outputs.

## Zero-code configuration

In zero-code agents (`config.yaml` / `server.yaml`), declare storage and
protected state prefixes declaratively using `${NAME}` environment references
for DSNs and secrets. For embedded apps, `governance.data.protectedStatePrefixes`
in `pack.yaml` adds prefixes that the agent cannot remove.

## In-app ADK & LangGraph apps

When using in-app governance (`harnest.adk.govern` /
`harnest.langgraph.govern`), your application keeps its own ADK
`SessionService` or LangGraph checkpointer. In LangGraph, `require_approval`
decisions invoke `langgraph.types.interrupt(...)` natively inside checkpointed
runs. See [frameworks.md](frameworks.md).

## Safety invariants

- Protected state keys and pack-mandated `protectedStatePrefixes` cannot be
  overwritten by untrusted client requests.
- Give side-effecting tools an idempotency key derived from the run and
  tool-call identities; replay never guarantees exactly-once external effects.
- Checkpoint payloads, credentials, prompts, and tool results are excluded from
  privacy-safe telemetry spans.

# Checkpoints and storage ownership

Each `durable.Agent`, `durable.Graph` or `durable.Agent.advanced` owns its
framework checkpoints. Managed bundles index nested declarations by deployment
path. Each has an isolated lease queue, private session and native saver.
A plain caller owns no checkpoint and is never re-entered during recovery.
A durable caller can rejoin its child by replaying the same call position. The optional
synchronous `@lifecycle.storage.durability` factory selects a provider.
Without it, durable declarations use memory.
Compilation rejects duplicate and framework-mismatched providers.
Managed checkpoints use a tier 2 durability store. With a tier 1 store,
compilation warns and uses process-local checkpoints. Workers require tier 2.

`SessionStore` remains the authority for completed multi-turn conversation and
business state. The internal `CheckpointStore` adapter manages private
run status, framework snapshots, pending parallel writes, and resumable wait
metadata. A session permits one running or waiting invocation. Status changes
use compare-and-swap so two replicas cannot resume the same run successfully.
After `begin_run`, every checkpoint operation requires a `RunScope` containing
the application, authenticated user, session, and run IDs. Built-in stores
apply the complete scope before returning or mutating data; a bare `run_id` is
not a checkpoint lookup capability.

The record adapter uses a session-scoped `run_state` document for atomic status,
checkpoint pointers and wait changes. It archives terminal runs under
`run_archive` before reusing a slot. Immutable `checkpoint` records contain
base64-encoded framework bytes. The 4 MiB encoded record limit leaves just
under 3 MiB for binary data before any extra codec expansion.

A separate `run` lease contains the replayable request and restricted principal
grants. Recovery fences the previous owner, checks for an already committed
result and uses the framework adapter to resume an eligible running invocation.
It never replays a waiting invocation. Persistent session storage is still
needed for the conversation to survive a process restart.

## Managed agents

Use one built-in store for both lifecycle contracts:

```python
# lib/storage.py
import os
from harnest.store import PostgresStore

store = PostgresStore(os.environ["DATABASE_URL"])
```

```python
# lifecycle/storage.py
from harnest.lib.storage import store
from harnest import lifecycle

@lifecycle.storage.sessions
def session_store():
    return store

@lifecycle.storage.durability
def checkpointer():
    return store
```

Both values remain runtime-private by default. Publish direct access only when
agent code genuinely needs the store API:

```python
from harnest import context


@lifecycle.storage.sessions
@context.provider("storage")
def session_store():
    return store
```

Managed nodes, tools, and subagents can then call
`context.resource("storage")` inside an active invocation. The same pattern may
publish the checkpointer under a distinct name. This is privileged raw access:
agent code must scope session operations with `context.user_id` and
`context.session_id`. Checkpoint operations additionally require the compiled
application and invocation IDs through a `RunScope`; agent code must not mutate
checkpoint state behind the framework.
Harnest still owns startup, shutdown, and framework adapter selection.

Harnest starts and closes the shared object once. Managed LangGraph receives a
native `BaseCheckpointSaver` adapter with one thread per invocation and batched
pending-write loading. Managed ADK enables native resumability and records
non-partial invocation events. Final successful state is committed through the
session boundary; checkpoint payloads remain private.

Built-in choices:

- `MemoryStore` keeps data for the lifetime of one process.
- `SQLiteDurabilityStore` persists execution records locally. Sessions use their own provider.
- `PostgresStore`: recommended production backend. The compiled environment
  includes Harnest's release-bounded `asyncpg` driver. It provides transactional
  CAS, advisory session leases, and versioned schema bootstrap.
- `SQLiteStore`: sessions, checkpoints, and durable work in one file, for one server.
- `RedisStore`: distributed sessions, leases, and expiring checkpoints. The
  compiled environment includes Harnest's release-bounded `redis` driver.
  Production durability depends on Redis AOF,
  replication, and failover configuration. One store prefix occupies one Redis
  Cluster hash slot so multi-key Lua CAS remains atomic; a single agent store
  is therefore not sharded across slots.

The standalone artifact is host-neutral. Schema identity is embedded in
`harnest-manifest.json`; it assumes no Harnest deployment orchestrator. A
custom store owns its own schema and migration policy.

## Advanced ownership

Keep the provider in `lib/` and return it from the lifecycle. Advanced
LangGraph can leave the saver unset or compile with the same adapter.

```python
from harnest import durable
from harnest.lib.storage import store

graph = builder.compile(checkpointer=store.framework_checkpointer())
root_agent = durable.Agent.advanced(graph)
```

To hand checkpoint ownership to LangGraph, wrap its native saver and use that
exact wrapper for both native graph compilation and the checkpoint lifecycle:

```python
from harnest import durable
from harnest.frameworks.langgraph import LangGraphStore

checkpoints = LangGraphStore(native_saver)
graph = builder.compile(checkpointer=checkpoints)
root_agent = durable.Agent.advanced(graph)
```

Return `checkpoints` from `@lifecycle.storage.durability`, and keep a separate
`SessionStore` factory for committed conversation state. For
ADK-native ownership, create `ADKStore(session_service)` (from
`harnest.frameworks.adk`) once in
`lib/storage.py` and return that same object from both storage factories.
Harnest enables ADK resumability and uses the declared service rather than
creating a second session authority.

Framework checkpoints are opaque and cannot be translated between ADK and
LangGraph. A framework switch preserves committed session state, but active
runs must finish or be cancelled. This first contract intentionally excludes
time travel, checkpoint forks, historical state editing, and exactly-once
external side effects. Give side-effecting tools an idempotency key derived
from the run and tool-call identities.

Harnest records privacy-safe OTEL mutation events, never checkpoint payloads,
prompts, arguments, credentials, or results. Current neutral HTTP approvals and
client-tool waits retain the exact in-process task; their wait metadata can be
stored, but restart-safe continuation requires a framework-specific interrupt
boundary and is not claimed for arbitrary Python call stacks.

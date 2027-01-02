# Shipping your own code in a Harnest build

Harnest is a pure-Go CLI, compiler, native turn-loop runtime, and visual Studio.
Depending on whether your addition belongs in the core runtime, as an optional
dependency, as a reusable agent capability, or inside a host language app, pick
one of these four extension points:

| Way | Where it lives | Use it when |
| --- | --- | --- |
| [Internal Go package](#1-an-internal-go-package) | `internal/<name>/` | Everyone running the `harnest` binary needs it (IR, runtime, Studio, sidecar, rules) |
| [Opt-in Go store module](#2-an-opt-in-go-store-module) | `sdk/go/stores/<name>/` | It pulls in heavy database drivers that must stay out of the default ~24 MB CLI binary |
| [Go Harnest Extension](#3-a-go-harnest-extension) | `extensions/<name>/` | It plugs reusable tools, MCP servers, subagents, or lifecycle hooks into Go-authored agents |
| [Embedded offline SDK](#4-embedded-offline-sdks) | `sdk/{go,node,python}/` | Host apps author polyglot units, run an embedded `Runtime`, or add a pack to an ADK or LangGraph app |

To give several teams one company agent and a CLI of your own without forking
Harnest, see [packs.md](packs.md).

## 1. An internal Go package

Core packages live under `internal/`:

- `internal/agentir/` — `agent-ir.json` schema, declarative bundle discovery,
  and validation.
- `internal/goruntime/` — native Go turn loop (`loop`), graph engine (`graph`),
  HTTP/SSE/WS/AG-UI/A2A server (`httpserver`), MCP client (`mcp`), unit runners
  (`procunit`, `pyunit`, `wasm`), sandboxes (`sandbox`), stores (`store`,
  `assets`, `durability`), telemetry, and rules.
- `internal/rules/` — decides which tools and models `spec.rules` allows.
- `internal/sidecar/` — bidirectional `SidecarProtocol v1` NDJSON server for
  packs in ADK and LangGraph apps, and for embedded loops.
- `internal/agentlauncher/` — single-binary `agent serve` / `agent run` launcher
  emitted by `harnest compile --format executable`.
- `internal/packagent/` and `internal/packbinary/` — agents made from a pack, and
  the company CLI that contains it.
- `internal/studio/` — Go-native Harnest Studio backend and UI assets.

To add a package:

1. Create `internal/<name>/` with a concise package doc comment and focused
   `*_test.go` tests.
2. Keep optional heavy drivers (Postgres, Redis, cloud SDKs) out of `internal/`
   unless guarded behind opt-in modules or build tags — the default `harnest`
   binary stays lean.
3. Run `python3 scripts/codebase_map.py` (add an entry to `AREAS` if it is a new
   top-level area) so [files.md](files.md) stays accurate.
4. Verify with `go test ./internal/<name>/...`.

## 2. An opt-in Go store module

Heavy database drivers live in independent Go modules under `sdk/go/stores/`
so agents opt in without bloating the default CLI binary:

- `sdk/go/stores/postgres/` (`github.com/usefused/harnest/sdk/go/stores/postgres`) —
  `pgx/v5`-backed `harnest.SessionStore` with `postgres.New(ctx, postgres.Config{DSN, TablePrefix, CreateSchema})`.
- `sdk/go/stores/redis/` (`github.com/usefused/harnest/sdk/go/stores/redis`) —
  `go-redis/v9`-backed `harnest.SessionStore` with `redis.New(dsn, prefix)` or
  `redis.NewWithClient(client, prefix)`.

To add another store module:

1. Create `sdk/go/stores/<name>/go.mod` referencing
   `github.com/usefused/harnest/sdk/go`.
2. Implement `harnest.SessionStore` (and optionally `DurabilityStore`,
   `AssetStore`, or `MemoryStore`) with a compile-time interface assertion:
   `var _ harnest.SessionStore = (*Store)(nil)`.
3. Keep tests self-contained in `sdk/go/stores/<name>/*_test.go` and verify with
   `cd sdk/go/stores/<name> && go test ./...`.

## 3. A Go Harnest Extension

Reusable agent extensions live under `extensions/<name>/` (with
`extension.go` and `extension.yaml`) and construct a `*harnest.Extension` using
`sdk/go/harnest`:

```go
package myext

import "github.com/usefused/harnest/sdk/go/harnest"

func New() *harnest.Extension {
	return harnest.NewExtension("my_ext", "0.1.0").
		Capabilities("content.tools").
		ContributeTools(/* *harnest.ToolDef */)
}
```

Register extensions with `harnest.RegisterExtension(myext.New())`. See
[../extensions.md](../extensions.md) for the full extension and lifecycle
contract.

## 4. Embedded offline SDKs

The `harnest` binary embeds pure-source SDK packages directly using Go `embed`:

Each language has one SDK that projects import: `sdk/go/harnest`, `@harnest/sdk`
and `harnest.sdk`.

- `sdk/go/` (`embed.go`) — Go SDK (`sdk/go/harnest`), built on the Unit Protocol
  internal package `sdk/go/internal/unit`, which projects never import.
- `sdk/node/` (`embed.go`) — `@harnest/sdk` JS/TS library,
  including embedded `Runtime` and `SidecarClient`.
- `sdk/python/harnest/` (`embed.go`) — the Python package. `harnest.sdk` holds
  the whole public API and the stdlib-only worker (`python -m harnest.sdk`).
  The embedded `Runtime`, `SidecarClient` and `GovernanceCore` live in sibling
  modules that `harnest.sdk` loads on first use, next to `harnest.adk` and
  `harnest.langgraph`.

Any file added to those embedded trees automatically ships inside the compiled
`harnest` binary and reaches users offline via `harnest units sync` or
`harnest sdk install|export python|node`. Keep `sdk/python/harnest` free of
mandatory third-party dependencies, and keep `harnest.sdk` importable without
`harnest.runtime`, so workers stay small. Only `adk.py` and `langgraph.py` import
`google-adk` and `langgraph`, and other modules import those two files inside functions.

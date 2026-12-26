# Harnest SDKs and wire protocols

Harnest ships pure-source, offline-installable SDKs for Go, Node/TypeScript, and
Python alongside two stdio NDJSON wire protocols:

- **Unit Protocol** ([protocol/PROTOCOL.md](protocol/PROTOCOL.md)) — used by
  standalone folder units (`tools/`, `tasks/`, `cron/`, `lifecycle/`) compiled and
  run through `harnest units sync` and `internal/goruntime/{procunit,pyunit,wasm}`.
- **SidecarProtocol v1** ([sidecar-protocol/PROTOCOL.md](sidecar-protocol/PROTOCOL.md)) —
  used by embedded native `Runtime` loops and in-app Google ADK / LangGraph
  governance via the hidden `harnest sidecar` server.

Go's `RegisterProvider`, Python's `register_provider` and TypeScript's `registerProvider` all
take a kind, a name and a callback. The [provider protocol](protocol/PROTOCOL.md#application-providers)
defines the operation names and result shapes. `ConfigureApp`, `configure_app` and `configureApp`
supply application defaults and resource declarations. The [parity fixtures](../cmd/harnest/testdata/parity/)
exercise those APIs in compiled and embedded applications.

| Directory | What it holds |
| --- | --- |
| `protocol/` | Unit Protocol specification and shared conformance fixtures |
| `sidecar-protocol/` | `SidecarProtocol v1` specification (`sidecar.hello`, `policy.*`, `pack.tool_call`, `loop.{init,run,resume,cancel,host_call,close}`, reverse `unit.invoke`/`unit.resume`) |
| `go/harnest/` | Go authoring SDK (`github.com/usefused/harnest/sdk/go/harnest`) — agents, graphs, models, tools, lifecycle hooks, extensions, and provider registries |
| `go/pack/` | Go pack authoring SDK (`github.com/usefused/harnest/sdk/go/pack`) — `pack.go` init hooks, schema migrations, custom CLI commands, skills, and package declarations |
| `go/unit/` | Go folder-unit SDK (`github.com/usefused/harnest/sdk/go/unit`) and conformance program |
| `go/stores/` | Opt-in Go store modules (`sdk/go/stores/postgres`, `sdk/go/stores/redis`) kept out of the default CLI binary |
| `../embedded/` | In-process Go runtime (`harnest.dev/harnest/embedded`) with zero subprocesses or TCP ports |
| `node/` | JavaScript/TypeScript SDK (`@harnest/unit` and `@harnest/sdk`) — unit builders, `s.*` schema builder, embedded `Runtime`, and `SidecarClient` |
| `python/unit/` | Stdlib-only Python unit SDK (`unit`) — decorators (`tool`, `task`, `cron`, `hook`, `lifecycle`), AST `describe` inspector, and protocol loop |
| `python/harnest/` | Pure-source Python SDK (`harnest`) — unified `Runtime` / `govern()`, `pack.py` (`GovernancePack`), `SidecarClient`, `GovernanceCore`, and lazy-loaded `harnest.adk` / `harnest.langgraph` |

## Installing SDKs offline

The Go `harnest` binary embeds all Python and Node SDK sources and stamps its
own executable path into `_sidecar_binary.py` / `_sidecar_binary.js` so callers
never spawn `harnest sidecar` manually:

```bash
# Install into the active Python virtualenv (or pass --python / --target)
harnest sdk install python

# Install @harnest/sdk and @harnest/unit into ./node_modules (or pass --project)
harnest sdk install node

# Export pure-source trees for vendoring or offline review
harnest sdk export python --output ./vendor/harnest-sdk
harnest sdk export node --output ./vendor/harnest-unit
```

`harnest sdk install python` writes `unit/`, `harnest/`, `_sidecar_binary.py`,
and a minimal PEP 376 `.dist-info` directory so `importlib.metadata`, `pip`, and
`uv` recognize the installed package with zero network access.

`harnest sdk install node` writes both `node_modules/@harnest/unit` and
`node_modules/@harnest/sdk` with a stamped `_sidecar_binary.js`.

## Three authoring surfaces

### 1. Folder / standalone agents (`sdk/go` + folder units)

Zero-code agents (`harnest init my-agent`) need only `config.yaml` and
`instructions.md`. Go-authored agents (`harnest init my-agent --lang go`) link
`github.com/usefused/harnest/sdk/go/harnest`. Polyglot units inside `tools/`,
`tasks/`, `cron/`, and `lifecycle/` use:

- **Go:** `github.com/usefused/harnest/sdk/go/unit` (`unit.Tool`, `unit.ClientTool`, `unit.Task`, `unit.Cron`, `unit.Hook`)
- **TypeScript / JavaScript:** `@harnest/unit` (`tool`, `clientTool`, `task`, `cron`, `lifecycle`, `s`)
- **Python:** stdlib-only `unit` (`from unit import tool, task, cron, hook, lifecycle, UnitContext, Suspension, RetryableError, retryable`) running on host `python3` (stdlib only)
- **WASM:** WASI modules executed in-process via `wazero`

`harnest units sync` refreshes `.harnest/sdk/<language>` inside an agent folder
so unit types and protocols always match the installed `harnest` binary.

### 2. Embedded `Runtime` (Go, Node/TS & Python)

Run a native Harnest Loop agent or graph in-process in Go or inside your Node/TS
or Python application while keeping tool, task, cron, and hook closures live in
memory:

- **Go (`harnest.dev/harnest/embedded`):** `embedded.Start(ctx, agent, embedded.Options{Registry: reg, Name: "...", Packs: []string{...}})`, `rt.Run(...)`, `rt.Resume(...)`, `rt.Handler()`, `rt.RoundTripper()`, `rt.Close()`.
- **Node/TS (`@harnest/unit`):** `Runtime.start(rootAgent, { pack })` (`pack` is
  optional), `rt.run(...)`, `rt.stream(...)`, `rt.resume(...)`, `rt.close()`.
- **Python (`harnest`):** `Runtime(root, pack=...)` (`pack` is optional),
  `await rt.run(...)`, `await rt.stream(...)`, `await rt.resume(...)`,
  `await rt.close()`.

### 3. In-app governance (`harnest.govern`, `harnest.adk` & `harnest.langgraph`)

Teams running Python Google ADK or LangGraph apps keep their own runner and
attach non-relaxable Fused Pack governance in-app using unified
`harnest.govern(app_or_graph, pack=...)` / `harnest.Runtime(app_or_graph, pack=...)`
(which delegate to `harnest.adk.govern` and `harnest.langgraph.govern` and load
optional `pack.py` `GovernancePack` plugins):

- **Google ADK (`harnest.adk`):** `govern(app, pack="./company-pack")` (accepts
  `App`, `Runner`, or `BaseAgent`/`LlmAgent`; pins `HarnestPlugin` at
  `plugins[0]`).
- **LangGraph (`harnest.langgraph`):** `govern(builder, pack="./company-pack").compile(checkpointer=checkpointer)`
  or `govern(compiled_graph, pack="./company-pack")`.

Both submodules are lazy-loaded only when explicitly imported so core `harnest`
stays zero-dependency.

## Where the Harnest side lives

| File / package | Owns |
| --- | --- |
| `cmd/harnest/sdk.go` | `harnest sdk install\|export python\|node` offline installers |
| `cmd/harnest/sidecar.go` | Hidden `harnest sidecar` stdio command |
| `internal/sidecar/` | `SidecarProtocol v1` NDJSON mux, policy RPCs, pack tool RPCs, embedded loop host |
| `cmd/harnest/native_units.go` | Discovery, validation, and compilation of Go and custom `build.toml` / `spec.units` programs |
| `cmd/harnest/native_units_node.go` | JS/TS file checks, entry bundling with esbuild, and `describe` |
| `cmd/harnest/native_go_folder_units.go` | Native in-process Go folder unit compilation and linking |
| `cmd/harnest/native_wasm_units.go` | WASM unit target validation and packaging |
| `internal/goruntime/procunit/` | Subprocess `exec` and `serve` runners and Unit Protocol exchange |
| `internal/goruntime/pyunit/` | Stdlib-only Python unit worker runtime |
| `internal/goruntime/wasm/` | In-process wazero WASM unit runner |
| `internal/goruntime/hostops/` | Reverse host callbacks (`tool.call`, `sandbox.run`, `storage.call`, etc.) |

## Checks

```bash
make test-sdk                             # Go, Node, Python units, Runtime and governance
npx -p typescript@5 tsc -p sdk/node/test  # JS/TS library types
```

Run the Python suites against the local SDK from the repository root.

```bash
PYTHONPATH=sdk/python python3 -m unittest discover -s sdk/python/unit/tests
PYTHONPATH=sdk/python python3 -m unittest discover -s sdk/python/tests
```

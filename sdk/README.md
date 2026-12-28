# Harnest SDKs and wire protocols

Harnest ships pure-source, offline-installable SDKs for Go, Node/TypeScript, and
Python alongside two stdio NDJSON wire protocols:

- **Unit Protocol** ([protocol/PROTOCOL.md](protocol/PROTOCOL.md)) — used by
  standalone folder units (`tools/`, `tasks/`, `cron/`, `lifecycle/`) compiled and
  run through `harnest units sync` and `internal/goruntime/{procunit,pyunit,wasm}`.
- **SidecarProtocol v1** ([sidecar-protocol/PROTOCOL.md](sidecar-protocol/PROTOCOL.md)) —
  used by embedded native `Runtime` loops via the hidden `harnest sidecar` server,
  and by Google ADK / LangGraph apps with a company's pack via `acme sidecar`.

All three SDKs register phase hooks, lifecycle features, background models, and all 22
typed runtime providers through one unified `lifecycle` entry point (`harnest.Lifecycle` in
Go, `lifecycle` in Python and TypeScript) — for example `lifecycle.beforeModel(...)`,
`lifecycle.modelProvider("litellm", ...)`, `lifecycle.sessionStore(...)`, and
`lifecycle.memory(...)`. The [provider protocol](protocol/PROTOCOL.md#application-providers)
defines the underlying wire operations and result shapes. `ConfigureApp`, `configure_app` and
`configureApp` supply declarative application defaults and resource declarations. The
[parity fixtures](../cmd/harnest/testdata/parity/) exercise those APIs in compiled and
embedded applications.

| Directory | What it holds |
| --- | --- |
| `protocol/` | Unit Protocol specification and shared conformance fixtures |
| `sidecar-protocol/` | `SidecarProtocol v1` specification (`sidecar.hello`, `policy.*`, `pack.tool_call`, `loop.{init,run,resume,cancel,host_call,close}`, reverse `unit.invoke`/`unit.resume`) |
| `go/harnest/` | Go SDK (`github.com/usefused/harnest/sdk/go/harnest`) — agents, graphs, models, tools, tasks, cron jobs, lifecycle hooks, extensions, and provider registries |
| `go/unit/` | Unit Protocol package and conformance program that `sdk/go/harnest` is built on; projects never import it |
| `go/stores/` | Opt-in Go store modules (`sdk/go/stores/postgres`, `sdk/go/stores/redis`) kept out of the default CLI binary |
| `../embedded/` | In-process Go runtime (`harnest.dev/harnest/embedded`) with zero subprocesses or TCP ports |
| `node/` | TypeScript/JavaScript SDK (`@harnest/sdk`) — unit builders, `s.*` schema builder, embedded `Runtime`, and `SidecarClient` |
| `python/harnest/sdk/` | Python SDK (`harnest.sdk`) — `tool`, `task`, `cron`, `hook`, `lifecycle`, `Agent`, lifecycle features, the stdlib-only worker (`python -m harnest.sdk`), and `Runtime`, `govern()`, `SidecarClient`, loaded on first use |
| `python/harnest/` | Modules behind `harnest.sdk` (embedded runtime, sidecar client, packs) and the lazy-loaded `harnest.adk` / `harnest.langgraph` |

Every language has one SDK name that projects import: `harnest.sdk` in Python, `@harnest/sdk` in TypeScript and
JavaScript, and `github.com/usefused/harnest/sdk/go/harnest` in Go.

## Installing SDKs offline

The Go `harnest` binary embeds all Python and Node SDK sources and stamps its
own executable path into `_sidecar_binary.py` / `_sidecar_binary.js` so callers
never spawn `harnest sidecar` manually:

```bash
# Install into the active Python virtualenv (or pass --python / --target)
harnest sdk install python

# Install @harnest/sdk into ./node_modules (or pass --project)
harnest sdk install node

# Export pure-source trees for vendoring or offline review
harnest sdk export python --output ./vendor/harnest-sdk
harnest sdk export node --output ./vendor/harnest-sdk-node
```

`harnest sdk install python` writes `harnest/` (with `harnest/sdk/`), `_sidecar_binary.py`,
and a minimal PEP 376 `.dist-info` directory so `importlib.metadata`, `pip`, and
`uv` recognize the installed package with zero network access.

`harnest sdk install node` writes `node_modules/@harnest/sdk` with a stamped `_sidecar_binary.js`.

## Three authoring surfaces

### 1. Folder / standalone agents (`sdk/go` + folder units)

Zero-code agents (`harnest init my-agent`) need only `config.yaml` and
`instructions.md`. Go-authored agents (`harnest init my-agent --lang go`) link
`github.com/usefused/harnest/sdk/go/harnest`. Polyglot units inside `tools/`,
`tasks/`, `cron/`, and `lifecycle/` use:

- **Go:** `github.com/usefused/harnest/sdk/go/harnest` (`harnest.NewTool`, `harnest.NewTask`, `harnest.NewCron`, `harnest.BeforeModel`, ...)
- **TypeScript / JavaScript:** `@harnest/sdk` (`tool`, `clientTool`, `task`, `cron`, `lifecycle`, `s`)
- **Python:** `harnest.sdk` (`from harnest.sdk import tool, task, cron, hook, lifecycle, UnitContext, Suspension, RetryableError, retryable`), served by the stdlib-only worker on host `python3`
- **WASM:** WASI modules executed in-process via `wazero`

`harnest units sync` refreshes `.harnest/sdk/<language>` inside an agent folder
so unit types and protocols always match the installed `harnest` binary.

### 2. Embedded `Runtime` (Go, Node/TS & Python)

Run a native Harnest Loop agent or graph in-process in Go or inside your Node/TS
or Python application while keeping tool, task, cron, and hook closures live in
memory:

- **Go (`harnest.dev/harnest/embedded`):** `embedded.Start(ctx, agent, embedded.Options{Registry: reg, Name: "..."})`, `rt.Run(...)`, `rt.Resume(...)`, `rt.Handler()`, `rt.RoundTripper()`, `rt.Close()`.
- **Node/TS (`@harnest/sdk`):** `Runtime.start(rootAgent)`, `rt.run(...)`, `rt.stream(...)`, `rt.resume(...)`, `rt.close()`.
- **Python (`harnest.sdk`):** `Runtime(root)`, `await rt.run(...)`, `await rt.stream(...)`, `await rt.resume(...)`,
  `await rt.close()`.

### 3. Your company's pack in an ADK or LangGraph app

Teams with a Python Google ADK or LangGraph app keep their own runner and add
the whole original agent of their company's pack with one line:

```python
from harnest.sdk import govern

govern(app_or_graph, pack="acme")   # the company CLI's name on PATH, or its path
```

The app gets the original's instructions and tools, and its rules and hooks
apply to the app's own tools and models too. `harnest.adk` and
`harnest.langgraph` load only when you use them, so `harnest.sdk` itself needs no
other packages. See [frameworks.md](../docs/frameworks.md).

## Where the Harnest side lives

| File / package | Owns |
| --- | --- |
| `cmd/harnest/sdk.go` | `harnest sdk install\|export python\|node` offline installers |
| `cmd/harnest/sidecar.go` | Hidden `harnest sidecar` stdio command, which also serves the pack in a company CLI |
| `internal/sidecar/` | `SidecarProtocol v1` NDJSON mux, packs for ADK and LangGraph apps, embedded loop host |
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
make test-sdk                             # Go, Node, Python units, Runtime and packs
npx -p typescript@5 tsc -p sdk/node/test  # JS/TS library types
```

Run the Python suites against the local SDK from the repository root.

```bash
PYTHONPATH=sdk/python python3 -m unittest discover -s sdk/python/tests/sdk
PYTHONPATH=sdk/python python3 -m unittest discover -s sdk/python/tests
```

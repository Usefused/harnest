# Compiled-unit libraries

With built-in SDKs, agents can write tools, tasks, and cron jobs beside
their Python files, one unit per file, in the same `tools/`, `tasks/`, and
`cron/` folders. Harnest builds all units of one language into one binary and
calls it over the JSON protocol in [protocol/PROTOCOL.md](protocol/PROTOCOL.md).

[Custom programs](https://usefused.com/docs/harnest/build/unit-protocol)
implement the same protocol. Their `describe` responses supply names and
kinds independently of file layout. The compiler packages one program and
a generated `.unit` declaration for each registered tool, task or schedule.

| Directory | What it holds |
| --- | --- |
| `protocol/` | The protocol specification and the shared conformance fixtures every library must pass |
| `go/` | The Go library (`github.com/usefused/harnest/sdk/go/unit`) and its conformance program |
| `node/` | The JavaScript/TypeScript library (`@harnest/unit`), its types, and its conformance program |
| `python/unit/` | The stdlib-only Python unit SDK (`unit`), AST `describe` inspector, protocol loop, and embedded Go package |

## How the libraries reach agents

The Go CLI embeds the Go, Node, and Python unit SDKs directly and writes them
into an agent's `.harnest/sdk/<language>` (`harnest units sync` or during
compilation/init), so the protocol always matches the running Harnest:

- **Go** is its own module, so it can also be fetched straight from this
  repository. Native Go folder units link directly into the agent binary.
- **JavaScript/TypeScript** units are bundled with the agent's esbuild (or one
  on `PATH`) into a single `units.mjs` that `node` runs. An esbuild alias
  points `@harnest/unit` at the bundled copy; the agent's `package.json`
  depends on `file:.harnest/sdk/node` only so editors resolve its types.
- **Python** units (`tools/*.py`, `tasks/*.py`, `cron/*.py`, `hooks/*.py`) run
  through the stdlib-only `sdk/python/unit` package on the host `python3`.

## Packaging boundaries

The `spec.units` properties in [config.schema.json](../schemas/config.schema.json)
supply builder names, file suffixes and process defaults. Native compilation
discovers and builds unit sources directly in Go and executes them over
`internal/goruntime/{procunit,pyunit,wasm}`. Node units need Node.js and Python
units need a host Python 3 interpreter.

## Where the Harnest side lives

| File | Owns |
| --- | --- |
| `cmd/harnest/native_units.go` | Discovery, validation, and compilation of Go and custom `build.toml` / `spec.units` programs |
| `cmd/harnest/native_units_node.go` | JS/TS file checks, entry bundling with esbuild, and `describe` |
| `cmd/harnest/native_go_folder_units.go` | Native in-process Go folder unit compilation and linking |
| `cmd/harnest/native_wasm_units.go` | WASM unit target validation and packaging |
| `internal/goruntime/procunit/` | Subprocess `exec` and `serve` runners and protocol exchange |
| `internal/goruntime/pyunit/` | Stdlib-only Python unit worker runtime |
| `internal/goruntime/wasm/` | In-process wazero WASM unit runner |
| `internal/goruntime/hostops/` | Reverse host callbacks (`tool.call`, `sandbox.run`, `storage.call`, etc.) |

## Checks

```bash
cd sdk/go && go test ./...                                                # Go library + fixtures
cd sdk/node && node --test test/*.test.js                                 # JS library + fixtures
python3 -m unittest discover -s sdk/python/unit/tests -p 'test_*.py'      # Python unit SDK
npx -p typescript@5 tsc -p sdk/node/test                                  # JS library types
```

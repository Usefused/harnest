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

Release wheels include both libraries under `harnest/_unit_sdk/`. The compiler
copies the matching version into an agent's `.harnest/sdk/<language>` (also
`harnest units sync`), so the protocol always matches the running Harnest:

- **Go** is its own module, so it can also be fetched straight from this
  repository. Builds use a private `-modfile` that points the module at the
  bundled copy. A standalone agent without `go.mod` builds in a private module
  with a source overlay. Harnest never rewrites the agent's own `go.mod`.
- **JavaScript/TypeScript** units are bundled with the agent's esbuild (or one
  on `PATH`) into a single `units.mjs` that `node` runs. An esbuild alias
  points `@harnest/unit` at the bundled copy; the agent's `package.json`
  depends on `file:.harnest/sdk/node` only so editors resolve its types.

## Packaging boundaries

The `spec.units` properties in [config.schema.json](../schemas/config.schema.json)
supply builder names, file suffixes and process defaults. Register a language
there and implement `compiled_units_<name>.py`. The compiler uses the same
discovery rules on staged source when selecting the current platform's outputs.

For native runtime packs, the pack probe moves SDK files from the staged
wheel into `compiler/` before the runtime manifest is sealed. The CLI passes
that directory to the build subprocess. The sealed runtime keeps only the
fingerprints needed to validate cached programs. Both embedded and attached
executables can run without the compiler directory. Node units still need Node.js.

## Where the Harnest side lives

| File | Owns |
| --- | --- |
| `src/harnest/compiled_units.py` | Discovery, `config.yaml` settings, validation, and registration |
| `src/harnest/compiled_units_config.py` | Shared validation of optional agent and pack process settings |
| `src/harnest/compiled_units_build.py` | Shared unit-file records, the build cache, and library copying |
| `src/harnest/compiled_units_custom.py` | User-defined builds, prebuilt artifacts and manifest-bound declarations |
| `src/harnest/compiled_units_go.py` | Go file checks, code generation, the cached build, and `describe` |
| `src/harnest/compiled_units_node.py` | JS/TS file checks, the generated entry module, esbuild bundling, and `describe` |
| `src/harnest/compiled_units_bindings.py` | Turning units into `@tool`/`@task`/cron records, approvals, and effects |
| `src/harnest/compiled_units_process.py` | The exec and serve process runners and protocol validation |
| `src/harnest/compiled_units_exchange.py` | One call's conversation: answering calls back into Harnest, aborting on approval pauses |
| `src/harnest/compiled_units_host.py` | The calls units can make: `tool.call`, `sandbox.run`, `storage.call` |
| `src/harnest/compiled_units_errors.py` | `CompiledUnitError` and `CompiledUnitTimeout` |
| `src/harnest/compiled_units_models.py` | TypeScript and Go types generated from the agent's Pydantic `models/` |

## Checks

```bash
cd sdk/go && go test ./...                                    # Go library + fixtures
cd sdk/node && node --test test/*.test.js                     # JS library + fixtures
.venv/bin/python -m unittest discover -s sdk/python/unit/tests -p 'test_*.py'  # Python unit SDK
npx -p typescript@5 tsc -p sdk/node/test                     # JS library types
python -m unittest tests/python/test_compiled_unit_conformance.py
python -m unittest tests/python/test_compiled_units.py tests/python/test_compiled_units_node.py tests/python/test_compiled_units_host.py tests/python/test_compiled_units_models.py
```

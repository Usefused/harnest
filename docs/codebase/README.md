# Harnest codebase guide

This guide is for teams that change Harnest itself: contributors, and companies
running their own fork. It explains how the repository is laid out, how one
command travels through the Go CLI and the Python package, and where to make
common changes. To use Harnest rather than change it, read the public docs at
<https://usefused.com/docs/harnest>.

| Read | When you need |
| --- | --- |
| This page | The layout, the request path, and where each area starts |
| [files.md](files.md) | One line for every source file (generated, always current) |
| [adding-a-package.md](adding-a-package.md) | To ship your own code inside your Harnest build |
| [packs.md](packs.md) | To give your company its own branded command and agent defaults |
| [../frameworks.md](../frameworks.md) | To add or change an agent framework adapter |
| [../extensions.md](../extensions.md) | To add storage, sandboxes, or other Harnest Extensions |
| [../architecture.md](../architecture.md) | The detailed ownership and contract rules |
| [../development.md](../development.md) | Coding standards and the quality gates every change passes |

## Repository layout

| Directory | What it holds |
| --- | --- |
| `cmd/harnest/` | The `harnest` CLI, written in Go: commands, managed Python environments, scaffolding, packaging, hot reload |
| `cmd/harnest-agent/` | The small native launcher placed inside agent executables |
| `engine/` | Go library shared by the CLI and deployment tooling: load bundles, compile through Python, deploy |
| `internal/` | Go internals: `frameworks` (framework metadata), `runtimewheel` (the SDK and adapter wheels embedded in release CLIs), `uvbootstrap` (embedded uv), `agentpack` and `agentlauncher` (agent executables), `agentscaffold`, `pysource` (the Python files the CLI writes into agents or runs, see [its README](../../internal/pysource/README.md)), `features` |
| `src/harnest/` | The Python package: the authoring API agents import, the compiler, the runtime, and the framework adapters |
| `studio/` | Harnest Studio: its Python server (`src/harnest_builder`) and editor frontend |
| `official-extensions/` | Official Threadify extension. Docker and Hatchet live in `examples/extensions/` and RAG in `examples/rag-agent/extensions/`. |
| `schemas/` | JSON schemas for `config.yaml`, extension manifests, eval results, and other file formats. Go code reads them through the `schemas` package instead of keeping its own copies |
| `requirements/` | Known-good and minimum framework versions for the compatibility matrix |
| `examples/` | Sample agents and packs, several of them exercised by tests |
| `tests/python/` | Python tests; `suites.json` assigns each module to the unit, integration, e2e, or live tier. Go tests sit next to the code as `*_test.go` |
| `scripts/` | Build, release, and quality-gate scripts, including the generator for [files.md](files.md) |

## Native and Python framework execution

The Go loop in `internal/goruntime` consumes `agent-ir.json` from declarative
discovery or compiled Go agent apps. Python authoring of loop root agents
(`agent.py`) is not supported; Python remains supported as units (`tools/*.py`,
`tasks/*.py`, `cron/*.py`, `hooks/*.py`) via `sdk/python/unit`. The final IR
includes compiled units before [the launcher plan](../../internal/agentlauncher/plan.go)
selects optional imports and generates the constants in `internal/nativefeatures`.
The ordinary CLI keeps all capabilities available for serving and reload.

Contributor builds use a private Go overlay. Release CLIs embed matching Go
archives, compiler and linker from `scripts/prepare_agent_launchers.py` so
native compilation also works offline. Feature-dependent packages compile
against the selected constants. Files with optional imports use
`!harnest_slim || harnest_<Capability>` constraints. Keep these tags aligned
with the plan, and check linked modules and ZIP contents on the signed
executable in `cmd/harnest/native_bench_test.go`. The independent
`harnest_pack` launcher runs attached and embedded Python framework packs.

## Python framework projects

The `harnest` binary is Go. It never imports agent code. It finds agent
folders, creates and locks each agent's Python environment with an embedded
uv, scaffolds files, packages artifacts and executables, and supervises the
server process.

The Python package in `src/harnest` owns the API authors import
(`harnest.agent`, `harnest.graph`, `harnest.lifecycle`, ...), the compiler that
turns an agent folder into a framework-native application, and the runtime that
serves it. Compiler commands run through
`python -m harnest.cli <command>` inside the agent's environment
([cli.py](../../src/harnest/cli.py)). The CLI passes paths and flags and reads
JSON from stdout. Hot reload keeps one compiler process alive instead
([compiler_daemon.py](../../src/harnest/compiler_daemon.py)).

[build_runtime_wheel.py](../../scripts/build_runtime_wheel.py) builds the SDK and
one distribution per default adapter from this tree. The SDK keeps the catalogue,
public storage types and import paths. [adapter_wheel.py](../../scripts/adapter_wheel.py)
packages the implementation modules and their provider requirements. The CLI checks
each companion against the SDK manifest before offering it to the dependency
resolver. Only selected extras install adapters into a project or runtime pack.

Shared metadata crosses the boundary in the default framework catalogue
(`internal/frameworks/frameworks.json`, generated by
`scripts/framework_catalogue.py` from each default adapter's `framework.json`)
and the JSON schemas in `schemas/`. Plugin frameworks are named in
`config.yaml` with the package that installs them; see
[../frameworks.md](../frameworks.md).

After a successful `init` or `upgrade --apply`, the CLI runs the runtime profile
of `env sync` through [environment.go](../../cmd/harnest/environment.go).
The final project owns the lock and IDE settings. Pack staging, dry runs and
upgrade previews skip this step. A failed sync leaves the written project
available for a retry.

[environment_switch.go](../../cmd/harnest/environment_switch.go) compares the
configured framework with the project pin under the environment lock. On a
switch it installs and verifies the runtime in a separate slot before resolving
any requested test or compile profile. It retires obsolete generated locks and
lets lease-aware pruning remove unused environments. Python-authored native
agents record the SDK version. [runtime_pack.go](../../cmd/harnest/runtime_pack.go)
refreshes switched owners before computing the final pack identity. Frozen
checks and attachment to an existing pack never resolve a switch.

## Compiled unit programs

The `spec.units` properties in [config.schema.json](../../schemas/config.schema.json)
register built-in languages, their source suffixes and default process modes. The Go
engine embeds the schema. The Python compiler uses the same file to load
`compiled_units_<language>.py` builders. Each builder owns its file exclusions,
program filename and SDK inputs. An explicit `artifact` selects
`compiled_units_custom.py`. It builds in a project copy or loads a prebuilt
program and generates manifest-bound `.unit` declarations from `describe`.
The engine verifies those declarations against `.harnest/units/.declarations/`.
[The SDK guide](../../sdk/README.md) maps
the remaining responsibilities.

## Follow one command: `harnest serve my-agent`

1. **CLI.** [commands.go](../../cmd/harnest/commands.go) `newServeCommand`
   loads `my-agent/config.yaml` with [engine/load.go](../../engine/load.go) and
   picks the agent's Python with [python.go](../../cmd/harnest/python.go). The
   environment is created or reused by
   [environment.go](../../cmd/harnest/environment.go), using the framework
   extras from the framework catalogue (or a plugin's `spec.framework.package`)
   and the hashed lock from
   [environment_runtime_lock.go](../../cmd/harnest/environment_runtime_lock.go).
2. **Compile.** The CLI runs `python -m harnest.cli compile my-agent --output
   <artifact>` (with `--reload`, [reload.go](../../cmd/harnest/reload.go) sends
   the same request to the compiler daemon instead).
   [bundle.py](../../src/harnest/bundle.py) `compile_artifact` calls
   `compile_application`, which:
   - receives the framework selected from `config.yaml` by the CLI and gets its adapter from
     [frameworks/registry.py](../../src/harnest/frameworks/registry.py);
   - imports the authored entrypoint (`agent.py:root_agent`);
   - in managed mode, composes the folders (`tools/`, `mcp/`, `skills/`,
     `subagents/`, `lifecycle/`, extensions) into one `AgentDefinition` or
     `Graph`, then calls `adapter.lower_managed(...)` to build the native ADK or
     LangGraph object; in advanced mode, validates the native object with
     `adapter.validate_advanced(...)`;
   - returns a `CompiledApplication`
     ([application.py](../../src/harnest/application.py)).
3. **Artifact.** `compile_artifact` writes a folder: `source/` (the agent's
   files), a generated `agent.py` and `__main__.py`, a `harnest-agent`
   launcher, `server.yaml`, and `harnest-manifest.json` (file hashes, framework,
   tasks, crons). The Go side checks the manifest
   ([engine/compile.go](../../engine/compile.go)).
   For embedded executables, [executable_runtime.go](../../cmd/harnest/executable_runtime.go)
   reads `onlineEvaluations` from the compile report and seals a smaller runtime
   when no active policy was discovered. Attached packs retain their shared inventory.
4. **Start.** The CLI runs `<artifact>/harnest-agent serve`. That calls
   [runtime.py](../../src/harnest/runtime.py) `main`, which recompiles from the
   artifact's `source/` and builds the web app with `create_fastapi_app`.
5. **Runtime driver.** `_runtime_driver` asks the adapter for its driver
   (`adapter.create_runtime_driver`, e.g.
   [frameworks/adk/runtime.py](../../src/harnest/frameworks/adk/runtime.py)),
   then wraps it in framework-neutral layers: agent plugins, lifecycle hooks and
   extensions, credentials, external continuations, tasks. Every layer
   implements the `RuntimeDriver` protocol in
   [runtime_contract.py](../../src/harnest/runtime_contract.py).
6. **Transports.** [neutral_runtime.py](../../src/harnest/neutral_runtime.py)
   mounts the HTTP, SSE, and WebSocket routes. A2A and AG-UI live in
   `runtime_a2a.py` and `runtime_agui.py`. Each request goes through
   [runtime_invocation.py](../../src/harnest/runtime_invocation.py) to the
   driver, so every transport gets the same sessions, limits, and lifecycle.

`harnest run` takes the same path to step 3 and then invokes the agent once in
the terminal ([runtime_cli.py](../../src/harnest/runtime_cli.py)). `harnest
test` compiles the same way and runs pytest, followed by offline suites from
`tests/evals/` when `--evals` is selected
([testing.py](../../src/harnest/testing.py)).

## Where each Python area starts

[files.md](files.md) lists every module by area. These are the entry points
worth reading first.

| Area | Start at | Owns |
| --- | --- | --- |
| Authoring API | `agent/__init__.py`, `graph.py`, `model.py`, `lifecycle.py` | Everything an agent author imports. Public names are frozen in `tests/fixtures/public-api.json` |
| Compiler | `bundle.py` | Folder discovery and composition, lowering through the adapter, artifact writing |
| Framework adapters | `frameworks/base.py` | All framework-specific code. Shared code never names a framework |
| Runtime | `runtime.py`, `runtime_contract.py`, `runtime_pipeline.py` | Driver wrappers, invocation flow, sessions, transports |
| Lifecycle and extensions | `lifecycle.py`, `extension_loader.py` | Decorator hooks and Harnest Extensions, discovered at compile time |
| Nested recovery | `_child_definitions.py`, `_child_config.py`, `_child_runs.py`, `_child_sessions.py` | Bind static child paths and collect tool and model references during compilation. One worker recovers static and runtime children from their private leases and timers |
| Replay and waits | `durable.py`, `_durability_config.py`, `_journal.py`, `_scoped_durability.py`, `_wake.py`, `runtime_durable_actions.py` | One record-backed tool runtime for every store, per-call journals, timers, signal delivery and inspection |
| Workers | `_local_work.py`, `_mixed_work.py`, `_record_work.py`, `_claim_controls.py`, `runtime_task_store.py` | Local queues for ordinary work. All marked jobs use the same record queue and leases, including in memory. Mixed queues route by job identity |
| Compiled units | `compiled_units.py`, `compiled_units_bindings.py`, `sdk/` | Built-in and custom programs, protocol and recorded unit replies |
| Storage | `session.py`, `store.py`, `durability.py`, `_record_checkpoints.py`, `_record_waits.py`, `_record_work.py` | Session providers and the shared record implementations for runs, checkpoints, continuations and workers |
| Session deletion | `session.py`, `store_postgres.py`, `store_redis.py`, `_session_cleanup.py`, `response_status.py` | The lease owner revokes its pending receipts and cancels execution. PostgreSQL uses a session-specific notification and Redis checks token-bound requests in batches. The deleting replica acquires the lock before purging history. A per-call index locates standalone tool leases, signal waits and journals even without a deployed tool worker. Separate durability providers lend their application-scoped record gateway to the session store. Cleanup runs under the session lock before the session row is removed, so failures can be retried. |
| Internal notifications | `_runtime_events.py`, `_record_work.py`, `_wake.py` | Store-scoped wake-ups for committed work, coalesced deadlines, and periodic rescans for missed or remote changes |
| Run recovery | `runtime_run_ownership.py`, `_run_recovery.py`, framework adapters | Owner leases, request snapshots and native checkpoint resume |
| Record expiry | `runtime_run_ownership.py`, `_durability_records.py`, `durability_store_memory.py` | Separate cleanup worker subscribed to store expiry notifications. Memory tracks the earliest deadline. Shared stores also reconcile missed writes at startup and once a minute. |
| Testing and evals | `testing.py`, `judges.py`, `evals.py`, `evaluators/`, `_eval_components.py`, `_eval_exports.py` | Reusable judges, scoped package selection, CLI suites and result delivery |
| Online evaluations | `_eval_components.py`, `_eval_policy.py`, `_tool_call.py`, `_eval_observations.py`, `_eval_online_runtime.py`, `_eval_handoff.py`, `_eval_process.py`, `_eval_worker.py`, `_eval_projection.py`, `_eval_jobs.py` | Policy selection at compile and serve time, function registration, managed tool observations, bounded handoff, isolated scoring, capture validation and deferred job leases |
| Packs | `authoring/packs.py` | Harnest packs and branded CLIs; see [packs.md](packs.md) |

Two rules hold everywhere. Modules whose names start with `_` are private.
Public modules load their heavy dependencies lazily, so importing `harnest`
never imports a framework SDK.

Internal workers use `_runtime_events.Subscription` to listen for changes on
the same store object and topic. Subscribe before the first scan, publish after
a successful write, and close the subscription on shutdown. Each subscriber
gets a wake-up that can cover many writes. Drain ready records from storage
and keep a bounded rescan for restarts and writes from other processes. The
notification carries no agent input, result or credentials.

## How files connect

[files.md](files.md) says what each file is for. To see how one connects to the
rest, ask the import graph:

```bash
python scripts/codebase_map.py deps bundle            # what bundle.py imports, and what imports it
python scripts/codebase_map.py deps frameworks/adk    # the same for a whole package
python scripts/codebase_map.py graph --json graph.json  # every Python import edge, for other tools
```

The graph includes imports inside functions, which Harnest uses widely to keep
startup light. For Go, `go list -deps ./cmd/harnest` shows package
dependencies; the CLI is one package, so its files call each other directly.

## Common changes

| Change | Where |
| --- | --- |
| Support a new agent framework | [../frameworks.md](../frameworks.md#adding-a-framework) |
| Add a `harnest` subcommand | A new `cmd/harnest/<name>.go` with `newXCommand`, registered in [root.go](../../cmd/harnest/root.go). If it needs agent code, add a subcommand to [cli.py](../../src/harnest/cli.py) and call it with `runPythonCLI`; [mcp.go](../../cmd/harnest/mcp.go) is a short example |
| Change the Python that `harnest init`, `harnest add`, extensions or packs write | Edit the file under [internal/pysource/files/](../../internal/pysource/README.md); `.py.tmpl` files are Go templates |
| Ship your own module or package with your build | [adding-a-package.md](adding-a-package.md) |
| Give your company a branded command and defaults | [packs.md](packs.md) |
| Add a storage backend, sandbox provider, or other plug-in | [../extensions.md](../extensions.md) |
| Add or change a public authoring name | Update `tests/fixtures/public-api.json` and the public Mintlify docs; the typing gate requires full annotations |
| Add a file format or config field | The JSON schema in `schemas/`, the Go loader in `engine/`, and the Python reader together |

## Before you open a change

- Give every new source file a module docstring (Python) or a comment above
  its `package` clause (Go), then run `python scripts/codebase_map.py`.
  `test_codebase_map` fails until [files.md](files.md) matches.
- Register new Python test modules in `tests/python/suites.json`.
- Run `make test` and `make quality`. The gates (complexity at most 10, full
  type annotations, ruff, public API snapshot) are described in
  [../development.md](../development.md).
- Add a line under `## Unreleased` in `CHANGELOG.md` for anything users can
  notice.

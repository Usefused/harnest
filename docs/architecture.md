# Architecture

Harnest (built by Fused) is a **pure-Go CLI, compiler, native turn-loop runtime,
and visual Studio** with three user-facing workflows:

1. **Folder / standalone agents** — zero-code YAML (`config.yaml` +
   `instructions.md`) or Go-authored (`agent.go` using `sdk/go/harnest`), with
   optional polyglot folder units (`tools/`, `tasks/`, `cron/`, `lifecycle/`) in Go,
   TypeScript/JavaScript, stdlib-only Python, or WASM.
2. **Embedded agents (`Runtime`)** — native Harnest Loop agents/graphs running
   in-process in Go (`harnest.dev/harnest/embedded`) or inside a host
   Node/TypeScript (`@harnest/sdk`) or Python (`harnest.sdk`) app over
   `SidecarProtocol v1`, keeping host closures live in memory.
3. **A company's pack in existing ADK & LangGraph apps** — teams keep their own
   Python runner and call `govern(app, pack="acme")` from `harnest.sdk`, which gets the
   original agent from `acme sidecar`.

## Control flow

```text
Authoring source (config.yaml + instructions.md  OR  agent.go  OR  describe.app)
      │
      ▼
Pure-Go compiler (`internal/agentir`, `cmd/harnest/native*.go`)
      │  discovers folders, validates schemas, merges Go/YAML, combines packs
      ▼
`agent-ir.json` (canonical intermediate representation)
      │
      ▼
`goruntime.BuildFull` (`internal/goruntime`)
      ├── native turn loop (`loop`) & workflow graph engine (`graph`)
      ├── HTTP/SSE/WebSocket/AG-UI/A2A server (`httpserver`) & Studio (`internal/studio`)
      ├── polyglot unit runners (`procunit`, `pyunit`, `wasm`) + reverse `hostops`
      ├── MCP clients (`mcp`), sandboxes (`sandbox`), stores (`store`, `assets`, `durability`)
      └── `spec.rules` from `config.yaml` (`internal/rules`, `wire_rules.go`)
```

For standalone distribution, `harnest compile . --output ./dist/agent --format executable`
bundles `agent-ir.json`, assets, and compiled unit artifacts into a single
self-contained native binary backed by `internal/agentlauncher` (`agent serve`
and `agent run`, supporting `--server-config` and `--watch-stdin`).

## Zero-code vs Go-authored roots

### Zero-code root

`harnest init my-agent` scaffolds:

- `config.yaml` (`apiVersion: harnest.dev/v1alpha1`, `kind: Agent`)
- `instructions.md` (system prompt)
- `agent-card.yaml` (public metadata / A2A card)
- `lifecycle/{models,memory,compaction,evals_improvement,skills_improvement}.go`
  with `go.mod` (`.py` or `.ts` with `--lang`; none with `--minimal`)
- `harnest.lock`
- `.gitignore`

`agentir.LoadDeclarativeBundle` compiles the folder directly to `agent-ir.json`.

### Lifecycle features

Each `lifecycle/` feature file fills `runtime.features.<name>` in the IR. Every
step of a feature is either a Harnest `builtin` or a `unit` that the project
wrote. `internal/agentir/features.go` lists the features, steps and model roles;
`internal/goruntime/lifecycle` runs them after the answer on the work scheduler.
A unit can call the builtin it replaces through the `step.run` host op.
`runtime.modelRoles` names the small and decision models, which never fall back
to the agent's model. Hooks observe a phase and any number may run. A step does
the work, so exactly one function runs.

### Go-authored root

`harnest init my-agent --lang go` adds `go.mod`
(`github.com/usefused/harnest/sdk/go`) and `agent.go`:

```go
package main

import "github.com/usefused/harnest/sdk/go/harnest"

var RootAgent = harnest.NewAgent(harnest.AgentConfig{
    Name:  "support_agent",
    Model: harnest.FromOpenAIEnvironment(),
})
```

`sdk/go/harnest` covers:

- **Agents & graphs:** `NewAgent`, `AgentConfig`, `SubAgent`, `NewRemoteAgent`,
  `NewGraph`, `GraphConfig`, `Edge`, `Join`, `START`, `END`,
  `DecisionSkillSelector`, `KeywordSkillSelector`, `CompactionConfig`,
  `TokenPolicy`.
- **Models:** `NewModel`, `ModelConfig` (including `TLS` for custom CAs/mTLS),
  `FromOpenAIEnvironment`, `NewDeferredModel`. Custom gateways, cloud SDKs
  (Bedrock, Vertex, Azure), and model request/response hooks plug in through
  `harnest.Lifecycle.ModelProvider` and `harnest.Lifecycle.ModelLifecycle`.
- **Tools, tasks, cron, MCP, extensions:** `Tool[In]`, `ClientTool[In]`
  (`.Approval`, `.OnDeny`, `.EndRunOnDeny`, `.Durable`, `.Timeout`,
  `.ApprovalTimeout`, `.ClientToolTimeout`, `.Permission`, `.PrivateInput`,
  `.PrivateInputResponse`, `.OnResume`), `Task[In]`, `Cron`, `NewMCPServer`
  (`MCPConfig`), `NewExtension`, `RegisterExtension`.
- **Unified lifecycle namespace (`lifecycle_namespace.go`, `lifecycle_providers.go`):**
  `harnest.Lifecycle` (and `reg.Lifecycle()`) is the single entry point for all
  27 phase hooks (`OnAuthenticate`, `BeforeAgent`, `AfterAgent`, `OnEvent`,
  `OnAgentError`, `BeforeModel`, `AfterModel`, `AfterModelMutator`,
  `OnModelError`, `BeforeTool`, `AfterTool`, `OnToolError`, `BeforeMCP`,
  `AfterMCP`, `OnMCPError`, `HTTPScope`, `BeforeHTTP`, `AfterHTTP`,
  `OnHTTPError`, `HTTPAgentPrincipal`, `HTTPAgentRuntimePrincipal`,
  `BeforeCreateSession`, `BeforeListSessions`, `OnSessionCreated`,
  `ConfigureFeedback`, `BeforeFeedback`, `AfterFeedback`, `OnFeedbackError`,
  `OnlineEval`), all 6 lifecycle features (`SmallModel`, `DecisionModel`,
  `Memory`, `Compaction`, `EvalsImprovement`, `SkillsImprovement`, plus
  `Decide`), runtime policies (`OutputPolicy`, `ProtectedStateKeys`,
  `ServerConfig`, `Sandbox`, `Extension`), and all 22 typed portable providers
  (`ModelProvider`, `ModelLifecycle`, `SessionStore`, `AssetStore`,
  `MemoryStore`, `DurabilityStore`, `DurabilityCodec`, `CustomStore`,
  `Credentials`, `SkillSource`, `Telemetry`, `SandboxProvider`, `HTTPRoute`,
  `Resource`, `TokenCounter`, `TokenObserver`, `ToolSelector`,
  `RequestTransform`, `TokenScope`, `Interaction`, `OnlineEvaluator`,
  `EvalExporter`). Native Go interface registrations (`RegisterSessionStore`,
  `RegisterMemoryStore`, etc. in `providers.go`) also remain available for
  Go-native store modules.

Heavy database drivers are kept out of the default ~24 MB CLI binary in opt-in
Go store modules:

- `github.com/usefused/harnest/sdk/go/stores/postgres` (`pgx/v5`)
- `github.com/usefused/harnest/sdk/go/stores/redis` (`go-redis/v9`)

## `agent-ir.json` intermediate representation

`internal/agentir` defines the canonical JSON IR shared by compilation,
rules, serving, testing, and Studio:

- `Metadata`, `Entrypoint` (`agent` or `graph`), `Models`, `Agents`, `Graphs`
- `Tools`, `Tasks`, `Crons`, `Hooks`, `MCPServers`, `Skills`, `Extensions`
- `Runtime` (`Server`, `Auth`, `Telemetry`, `Permissions`, `Rules`,
  `OutputPolicy`, `ModelRoles`, `Features`)

A **phase** in `Runtime.Hooks` is a moment that many hooks can watch. A **step**
in `Runtime.Features` is a job with one owner: a Harnest built-in or a hook unit
in any language. `internal/agentir/features.go` lists the features, their steps
and options, and rejects unknown names. A feature that is missing is off. Code
that replaces a step can still run the built-in through the `step.run` host call.

`skills_improvement` runs its steps in `internal/goruntime/improvement` after a
run of the entry agent completes, so they never delay or fail an answer. It
stores tool names and run references; drafts read the text from the session.
Each row in `harnest_learned_skills` belongs to an `agent` and a `user_id`,
which is empty for skills that everyone shares. With the scope `user`, a run
loads the shared skills and those of its own user, taken from
`contract.RunUserFromContext`.

Declarative YAML folders, Go apps, and `loop.init` payloads from embedded
Node/Python `Runtime` instances all lower to this same `agentir.Document` and
run through `goruntime.BuildFull`.

## Folder conventions & polyglot units

Harnest discovers capabilities relative to the agent root (or
`subagents/<name>/`):

| Path | Contents |
| --- | --- |
| `config.yaml`, `instructions.md`, `agent-card.yaml` | Agent declaration, system prompt, and public card |
| `tools/`, `tasks/`, `cron/`, `lifecycle/` | Polyglot executable units |
| `mcp/<name>.yaml` | Declarative MCP servers (`stdio`, `streamable_http`, `sse`) |
| `agent-plugins/<name>/` | Agent Plugins 1.0 (`plugin.json`, optional `mcp.json`, `skills/`) |
| `skills/<name>/SKILL.md` | Progressive-disclosure skills |
| `subagents/<name>/` | Scoped child agents (do not inherit parent resources) |
| `extensions/<name>/` | Reusable Go Harnest Extensions (`extension.go`, `extension.yaml`) |
| `tests/evals/*.evalset.json` | Evaluation datasets |

Polyglot units speak the Unit Protocol ([../sdk/protocol/PROTOCOL.md](../sdk/protocol/PROTOCOL.md))
and are synced with `harnest units sync`:

| Language | SDK | Runtime executor |
| --- | --- | --- |
| Go | `github.com/usefused/harnest/sdk/go/harnest` | Compiled and linked natively (or `procunit`) |
| TypeScript / JS | `@harnest/sdk` (`s.*` schema builder) | Bundled with `esbuild` into `units.mjs`, run via `procunit` on `node` |
| Python | `harnest.sdk` (`from harnest.sdk import ...`) | Executed on host `python3` via `internal/goruntime/pyunit` (stdlib only) |
| WASM | Any WASI module | Executed in-process via `wazero` (`internal/goruntime/wasm`) |

Reverse host callbacks (`tool.call`, `sandbox.run`, `storage.call`, credentials,
memory, assets, tasks, UI) flow through `internal/goruntime/hostops`.

## Single-binary launcher (`internal/agentlauncher`)

`harnest compile . --output ./dist/agent --format executable` produces a
standalone native binary wrapping `agent-ir.json` and compiled artifacts:

- `agent serve [--server-config PATH] [--watch-stdin]` starts the HTTP server
  (`/healthz`, `/agent`, `/sessions`, `/responses`, `/approvals/{id}`, `/agui`,
  `/a2a`, and embedded Playground at `/`).
- `agent run "prompt" [--session ID] [--output text|json|ndjson]` runs a single
  turn without binding a port.

## Rules, packs & `SidecarProtocol v1`

`spec.rules` in `config.yaml` allows, blocks or asks about tools and models. In a
pack, the rules, hooks, instructions and tools of the original apply to every
agent and app that uses it. See [codebase/packs.md](codebase/packs.md).

`internal/sidecar` serves the SDKs over stdio NDJSON (`SidecarProtocol v1`):

- `sidecar.hello`, `sidecar.ping`, `sidecar.shutdown`
- `policy.*` for each step of a turn, `pack.tool_call` and `pack.end_run`, in a
  company CLI
- `loop.{init,run,resume,cancel,host_call}`, in standard `harnest`, with live `event` frames, host
  helper calls, and reverse `unit.invoke`/`unit.resume` callbacks into host
  closures

See [../sdk/sidecar-protocol/PROTOCOL.md](../sdk/sidecar-protocol/PROTOCOL.md)
and [frameworks.md](frameworks.md).

## Source map

- `cmd/harnest/` — CLI commands (`init`, `upgrade`, `add`, `units`, `test`,
  `compile`, `run`, `serve`, `studio`, `mcp`, `skills`, `sdk`, hidden
  `sidecar`, `doctor`, `extensions`)
- `embedded/` — in-process Go runtime (`harnest.dev/harnest/embedded`)
- `internal/agentir/` — IR schema, folder discovery, validation
- `internal/goruntime/` — native turn loop, graph engine, HTTP server, unit
  runners, MCP, sandboxes, stores, rules
- `internal/rules/` — decides which tools and models the rules allow
- `internal/packagent/` — combines a pack with a team's files and refuses changes to it
- `internal/sidecar/` — `SidecarProtocol v1` NDJSON mux, packs for ADK and
  LangGraph apps, embedded loop host
- `internal/agentlauncher/` — compiled executable launcher
- `internal/packbinary/` — writes and reads company CLIs
- `internal/studio/` — Go-native Harnest Studio
- `sdk/{go,node,python}/` — embedded pure-source SDKs
- [codebase/files.md](codebase/files.md) — auto-generated file index (`python3 scripts/codebase_map.py`)

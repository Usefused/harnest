# Harnest feature parity

Harnest is built and maintained by [Fused](https://usefused.com). This matrix follows the [feature classifier](feature-classifier.md) in order. It covers **32 Agent Loop features and 68 Agent Harness features** in the current source tree. Each row rates the behavior described in that classifier.

All six paths use the same Go Loop. Embedded apps can opt into the full runtime HTTP server. Live Go, Python and TypeScript roots can use the same providers and unit operations. Hosts can also open a trusted compiled bundle to use its packaged extensions and mixed-language units.

[Agent Loop](#agent-loop) · [Agent Harness](#agent-harness) · [Lifecycle steps](#lifecycle-steps) · [Providers](#application-providers) · [Unit calls](#unit-host-operations) · [Hooks and factories](#hooks-and-factories) · [Verification](#verification)

## Reading the matrix

- **C** means a project compiled from a Go, Python or TypeScript root. It includes the project CLI, compiler, launcher and served runtime. A build or Studio row rates the tooling available for that project. Editable workspace features require the project directory.
- **E** means an application hosted by an SDK, either from a live root or the SDK’s compiled-bundle loader. A row that requires a compiled bundle says so. Go includes both direct calls and the handler returned by [`embedded.Start`](../../embedded/embedded.go). Python and TS use [`Runtime` in Python](../../sdk/python/harnest/runtime.py) and [`Runtime` in Node](../../sdk/node/runtime.js) with the [Loop sidecar](../../internal/sidecar/embedded_loop.go). Starting a separate project server does not count as embedding.
- **Full** means the public path provides the classified behavior with its normal prerequisites, such as enabled features, models, grants, drivers and stores. **Partial** means only part of the behavior is reachable. **None** means this path has no public entry point for the feature. This includes tools specific to the other deployment mode.
- A feature counts when a supported SDK, configuration or served route reaches it. Internal types, a declaration in IR, and a helper with no runtime dispatch are insufficient on their own. The totals include mode-specific features. Compare the same row across languages to judge parity.

| Ratings across 100 features | Go C | Py C | TS C | Go E | Py E | TS E |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Full | 98 | 98 | 98 | 87 | 87 | 87 |
| Partial | 2 | 2 | 2 | 6 | 6 | 6 |
| None | 0 | 0 | 0 | 7 | 7 | 7 |

**Where the ratings differ**

- **Agent Loop** — All 32 rows are available across the six paths. Each SDK exposes per-call budget policy, direct child-agent handles, suspensions and UI events.
- **Agent Harness** — Project authoring, distribution and standalone development tools have a separate scope from a running agent. Each language now has the same ratings within its hosting mode. Python framework objects still run in Python, including when the root uses Go or TypeScript.

## Agent Loop

The [Go agent](../../internal/goruntime/loop/agent.go) executes turns for every path. [Direct Go calls](../../embedded/embedded.go) accept structured input and expose the suspension, state delta, retry flag and metadata. Embedded hosts can also use the same HTTP continuation routes as the launcher.

### Prepare the turn

| Feature | Go C | Py C | TS C | Go E | Py E | TS E | Coverage |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | --- |
| Entry checks | Full | Full | Full | Full | Full | Full | Validate input and grants before inference. The host supplies identity on direct calls. |
| Conversation context | Full | Full | Full | Full | Full | Full | History modes affect model context separately from saved state. |
| History repair | Full | Full | Full | Full | Full | Full | Repair incomplete tool exchanges before model calls. |
| Prompt construction | Full | Full | Full | Full | Full | Full | Stable instructions, skill index, schema hints and tool ordering. |
| Multimodal input | Full | Full | Full | Full | Full | Full | The server handler accepts parts. Sidecar `input` accepts arrays with inline media or resolvable asset references. |
| User memory | Full | Full | Full | Full | Full | Full | Load notes for the identified user on the entry agent. |
| History compaction | Full | Full | Full | Full | Full | Full | Use saved summaries, in-turn compaction and history trimming. |
| Skill selection and loading | Full | Full | Full | Full | Full | Full | The model and units can both load skill documents and resources. |
| Turn hooks | Full | Full | Full | Full | Full | Full | Apply hook rewrites, restrictions and early answers. |

[Context and media](../../internal/goruntime/loop/context.go) · [Memory and summaries](../../internal/goruntime/loop/lifecycle.go) · [Input types](../../internal/sidecar/protocol.go) · [Turn hooks](../../internal/goruntime/loop/hooks.go)

### Decide and act

| Feature | Go C | Py C | TS C | Go E | Py E | TS E | Coverage |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | --- |
| Model selection | Full | Full | Full | Full | Full | Full | A step can override the model or provider. |
| Request shaping | Full | Full | Full | Full | Full | Full | Budget reductions, tool selection and request transforms. |
| Token and call budgets | Full | Full | Full | Full | Full | Full | Trusted `tokenScope` callbacks patch an agent’s limits for one run or resume. The Loop accounts for prior usage. |
| Usage reporting | Full | Full | Full | Full | Full | Full | Counters, observations, dry runs and model usage. |
| Overflow behavior | Full | Full | Full | Full | Full | Full | Warn, truncate, compact or fail under the configured policy. |
| Inference and streaming | Full | Full | Full | Full | Full | Full | Stream model output and hold provisional answers for hooks. |
| Stream filtering | Full | Full | Full | Full | Full | Full | Apply visibility policy and event rewrites before delivery. |
| Next action | Full | Full | Full | Full | Full | Full | Choose the tool, repair or answer path. |
| Tool availability | Full | Full | Full | Full | Full | Full | Apply step restrictions and recheck calls at execution. |
| Tool dispatch | Full | Full | Full | Full | Full | Full | Validate, limit concurrency, apply timeouts and commit in order. |
| Tool results | Full | Full | Full | Full | Full | Full | Validate output and reuse a matching successful journal entry. |
| Tool effects | Full | Full | Full | Full | Full | Full | Commit deferred tasks and deliver UI events on the originating stream. |
| Scheduling requests | Full | Full | Full | Full | Full | Full | The entry agent can request opted-in targets via `manage_cron`. |
| Subagent calls | Full | Full | Full | Full | Full | Full | Delegate to a registered child, isolate the call and propagate waits. |
| Programmatic delegation | Full | Full | Full | Full | Full | Full | An active tool or session-owned task can start, run, resume and close a declared child with isolated state and an optional timeout. |
| Failure recovery | Full | Full | Full | Full | Full | Full | Report actionable tool errors and stop repeated failures. |

[Token enforcement](../../internal/goruntime/loop/token_policy.go) · [Trusted scopes](../../internal/goruntime/contract/tokens.go) · [Tool execution](../../internal/goruntime/loop/tools.go) · [UI sink](../../internal/goruntime/runtime_wiring.go) · [Scheduling](../../internal/goruntime/cron.go) · [Imperative runner](../../internal/goruntime/loop/subagent.go)

### Pause, resume and finish

| Feature | Go C | Py C | TS C | Go E | Py E | TS E | Coverage |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | --- |
| Human approval | Full | Full | Full | Full | Full | Full | Suspend for approval, handle denial and continue. Inline unit helpers vary separately. |
| Client tools and private input | Full | Full | Full | Full | Full | Full | Client results and one-shot private input use the same redaction rules. |
| Continuations | Full | Full | Full | Full | Full | Full | Restore the checkpoint, check the approval arguments and continue with the returned continuation ID. |
| Structured output | Full | Full | Full | Full | Full | Full | Schema validation, bounded repair and rejection of unusable output. |
| Answer publication | Full | Full | Full | Full | Full | Full | Apply final hooks, write the output key and release withheld text after commit. |
| Session commit | Full | Full | Full | Full | Full | Full | Resolve revision conflicts without rerunning effects. |
| Termination | Full | Full | Full | Full | Full | Full | Stop on completion, error, suspension, limits or cancellation. Sidecar cancellation uses `client.request` with `loop.cancel` and a known run ID. |

[Checkpoints and resume](../../internal/goruntime/loop/agent.go) · [Schema validation](../../internal/goruntime/loop/schema.go) · [Session writes](../../internal/goruntime/loop/session.go) · [Sidecar cancellation](../../internal/sidecar/embedded_loop.go)

## Agent Harness

### Authoring, compilation and distribution

| Feature | Go C | Py C | TS C | Go E | Py E | TS E | Coverage |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | --- |
| Project lifecycle | Full | Full | Full | None | None | None | Scaffolding, upgrades, diagnostics and component generation operate on projects. |
| Agent definitions | Full | Full | Full | Full | Full | Full | Use the compiler for folder discovery and merging. All SDKs can load its output through their bundle entry points. |
| SDKs and units | Full | Full | Full | Partial | Partial | Partial | Embedded hosts can execute mixed-language units from a compiled bundle. Project SDK export remains a CLI operation. |
| Editor support and type generation | Full | Full | Full | None | None | None | The project CLI syncs SDKs and emits Go structs, Python typed dictionaries and TS interfaces from the same schema. |
| Intermediate representation | Full | Full | Full | Full | Full | Full | Compiled projects write IR. Embedded apps build and validate it in memory. |
| Artifacts | Full | Full | Full | Partial | Partial | Partial | The CLI builds artifacts and reports their contents. Embedded hosts can open a compiled directory. |
| Local operation | Full | Full | Full | Full | Full | Full | All hosts run and serve artifacts, reuse sessions and write [text, JSON and NDJSON](../../internal/goruntime/run_output.go) via `RunTo`, `run_to` or `runTo`. |
| Local reload | Full | Full | Full | None | None | None | The loopback development server builds, switches and drains versions. |
| Batch deployment | Full | Full | Full | None | None | None | The gated Go deployment engine accepts project bundles in all three languages and requires a deployer. |

[Project loading](../../engine/load.go) · [CLI](../../cmd/harnest/root.go) · [Unit sync](../../cmd/harnest/units.go) · [Generators](../../internal/agentir/models_gen.go) · [Artifacts](../../cmd/harnest/compile_executable.go) · [Reload](../../cmd/harnest/native_reload.go) · [Deployment](../../engine/deploy.go)

### Models, tools and external capabilities

| Feature | Go C | Py C | TS C | Go E | Py E | TS E | Coverage |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | --- |
| Model connectivity | Full | Full | Full | Full | Full | Full | Shared provider clients, custom models, credentials, TLS, streaming and retries. |
| Model configuration | Full | Full | Full | Full | Full | Full | Generation settings, lifecycle callbacks and dedicated small and decision models. Custom providers only use explicitly named environment overrides. |
| Typed decisions | Full | Full | Full | Full | Full | Full | Declare named templates in `runtime.decisions` or send ad hoc predicate, choice and score questions. |
| Tool registration | Full | Full | Full | Full | Full | Full | Typed and client tools work on live roots and compiled bundles across Go, Python, and TypeScript. |
| Unit execution | Full | Full | Full | Full | Full | Full | Use live closures or a compiled bundle with mixed-language, process and WASI workers. |
| Unit host operations | Full | Full | Full | Full | Full | Full | All [42 host operations](#unit-host-operations) have a shared route and SDK helpers. Caller scope, backends and permissions still apply. |
| MCP and OpenAPI | Full | Full | Full | Full | Full | Full | Runtime MCP clients support tools, resources, prompts, subscriptions and OpenAPI. Unit-level reads are separate. |
| Sandboxes | Full | Full | Full | Full | Full | Full | The current agent’s sandbox selection survives reverse calls. Named profiles, Docker and custom providers use the same runtime. |
| Fused connectors | Full | Full | Full | Full | Full | Full | The Playground mounts connector routes when a project workspace is attached. Adding connectors requires explicit write access. |
| Skill sources | Full | Full | Full | Full | Full | Full | Live applications supply skill sources. Project and installed plugin skills are available through a compiled bundle. |
| Managed resources | Full | Full | Full | Full | Full | Full | Runtime-owned resources start and close with the application. Embedded callbacks retain their host state. |

[Model clients](../../internal/goruntime/llm/) · [Decisions](../../internal/goruntime/decide.go) · [Model roles](../../internal/goruntime/lifecycle_improvement.go) · [Unit factories](../../internal/goruntime/wire.go) · [MCP and OpenAPI](../../internal/goruntime/wire_mcp.go) · [Sandbox](../../internal/goruntime/sandbox/) · [Connector routes](../../cmd/harnest/native_playground_routes.go) · [Worker lifetime](../../internal/goruntime/private_workers.go)

### State, memory and durability

| Feature | Go C | Py C | TS C | Go E | Py E | TS E | Coverage |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | --- |
| Sessions | Full | Full | Full | Full | Full | Full | Serve the session routes for listing, hiding, expiry and deletion. Direct turns reuse the same store. |
| Session leases | Full | Full | Full | Full | Full | Full | A unit can read and mutate a session it owns through a lease. Replacement preserves mandatory and configured protected keys. |
| Storage adapters | Full | Full | Full | Full | Full | Full | Memory, SQLite and custom stores are available. PostgreSQL and Redis require a binary linked with the matching driver. |
| Assets | Full | Full | Full | Full | Full | Full | Use the served upload and download routes or the owner-scoped SDK helpers. |
| Long-term memory | Full | Full | Full | Full | Full | Full | Projects own capture, load and save callbacks. Explicit scoped search and storage are separate. |
| Conversation persistence | Full | Full | Full | Full | Full | Full | Session records, checkpoints and journals use the configured store. |
| Run durability | Full | Full | Full | Full | Full | Full | Checkpoints and durable storage support direct turns. Receipts, waits and signals use the server. |
| Transcript privacy | Full | Full | Full | Full | Full | Full | Exclude temporary prompts, private values and raw media bytes from the safe transcript. |

[Sessions](../../internal/goruntime/httpserver/routes_sessions.go) · [Lease contract](../../internal/goruntime/contract/session_lease.go) · [Backend selection](../../internal/goruntime/store/factory.go) · [Launcher drivers](../../internal/agentlauncher/plan.go) · [Assets](../../internal/goruntime/assets/content.go) · [Persistence](../checkpoints.md)

### Orchestration and background work

| Feature | Go C | Py C | TS C | Go E | Py E | TS E | Coverage |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | --- |
| Agent composition | Full | Full | Full | Full | Full | Full | Bind local children or configure remote A2A clients. Publishing a local A2A server is a separate feature. |
| Workflow graphs | Full | Full | Full | Full | Full | Full | Graph roots support parallel branches, joins, routing, state merging and suspension. |
| Task definitions | Full | Full | Full | Full | Full | Full | Live Python and Node hosts accept standalone tasks via `units`. Bundled hosts load compiled declarations. |
| Task execution | Full | Full | Full | Full | Full | Full | Call or defer tasks and use served work routes for inspection and cancellation. |
| Schedule targets | Full | Full | Full | Full | Full | Full | Schedule registered tasks, inline callbacks on their original worker, and future agent turns. |
| Schedule management | Full | Full | Full | Full | Full | Full | An authorized entry agent can create, inspect, edit, pause, resume and delete schedules through `manage_cron`. |
| Lifecycle jobs | Full | Full | Full | Full | Full | Full | Memory capture, summary preparation, evaluation and skill learning run as background jobs on eligible turns. |

[Remote clients](../../internal/goruntime/remotea2a/) · [Graph execution](../../internal/goruntime/graph/engine.go) · [Task binding](../../internal/goruntime/dynamic_task.go) · [Work controls](../../internal/goruntime/httpserver/playground_work.go) · [Callback requirement](../../internal/goruntime/cron.go) · [Sidecar calls](../../internal/sidecar/embedded_loop.go) · [Go callback test](../../embedded/cron_targets_test.go)

### Identity, safety and governance

| Feature | Go C | Py C | TS C | Go E | Py E | TS E | Coverage |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | --- |
| Identity | Full | Full | Full | Full | Full | Full | The host supplies identity on direct calls. Served requests pass through authentication and principal hooks. |
| Credentials | Full | Full | Full | Full | Full | Full | Environment references, secrets and credential providers resolve through the runtime. |
| Permissions | Full | Full | Full | Full | Full | Full | Agent grants, tool and model restrictions, approvals and configured filesystem and network checks apply to runtime-mediated actions. |
| Output privacy | Full | Full | Full | Full | Full | Full | Output policy controls reasoning, tool activity, child messages, decision events and metadata. |
| Rules | Full | Full | Full | Partial | Partial | Partial | `config.yaml` holds the rules, whichever language the project uses. Embedded hosts apply them in a compiled bundle. A live root has no `config.yaml`. |
| Approval service | Full | Full | Full | Full | Full | Full | Serve the approval service for authenticated decisions or resume a direct wait from the trusted host. |

[Security](../../internal/goruntime/security/) · [Rules](../../internal/rules/) · [Rules in the runtime](../../internal/goruntime/wire_rules.go) · [HTTP approvals](../../internal/goruntime/httpserver/routes_continuations.go) · [Direct resumes](../../internal/goruntime/loop/agent.go)

### Serving, embedding and extensibility

| Feature | Go C | Py C | TS C | Go E | Py E | TS E | Coverage |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | --- |
| Agent server | Full | Full | Full | Full | Full | Full | Serve HTTP, SSE, WebSocket and metadata via the launcher or an opt-in embedded listener. |
| Response controls | Full | Full | Full | Full | Full | Full | Poll results, inspect steps, send signals and cancel through served routes. |
| Event replay | Full | Full | Full | Full | Full | Full | The server supports cursor replay with bounded history and stored terminal results. |
| Protocols | Full | Full | Full | Full | Full | Full | Optional A2A, AG-UI, OpenAPI and interactive documentation routes share the runtime server. |
| Interactive UI | Full | Full | Full | Full | Full | Full | Streams carry UI events. Approvals and client-tool results can use suspensions or a live responder. |
| Server customization | Full | Full | Full | Full | Full | Full | Serve custom routes with request controls and configured TLS or mTLS. Remote embedded binds require explicit opt-in. |
| Embedding | Full | Full | Full | Full | Full | Full | All three SDKs can host live roots and launch compiled directories via [bundle loading](../../internal/embeddedapp/project.go). |
| Framework governance | Full | Full | Full | Full | Full | Full | `govern()` adds a pack to ADK and LangGraph objects in Python. All roots can do the same inside a Python unit. Embedded Go and TS need a compiled bundle with that unit. Supply the framework, Python and the company CLI. |
| Lifecycle hooks | Full | Full | Full | Full | Full | Full | Invocation, model, tool and MCP phases run in the Loop. HTTP, session, feedback and evaluation phases run through served requests. |
| Resource factories | Full | Full | Full | Full | Full | Full | All three SDKs can run the 12 ordered setup phases. Portable factories return live callbacks or an output policy. |
| Extensions and plugins | Full | Full | Full | Partial | Partial | Partial | Live apps declare extensions. Compiled bundles preserve merged plugin contributions. Discovery and installation require project tooling. |
| Packs | Full | Full | Full | Partial | Partial | Partial | Embedded hosts can open a compiled agent that was made from a pack. Building the company CLI, and creating and upgrading agents with it, use project tools. |

[Mounted routes](../../internal/goruntime/httpserver/types.go) · [Controls and replay](../../internal/goruntime/httpserver/routes_durability.go) · [Go handler](../../embedded/embedded.go) · [Sidecar operations](../../internal/sidecar/embedded_loop.go) · [Python frameworks](../../sdk/python/harnest/runtime.py) · [Extensions](../../internal/goruntime/extensions.go) · [Plugins](../plugins.md) · [Packs](packs.md)

### Evaluation, feedback and learning

| Feature | Go C | Py C | TS C | Go E | Py E | TS E | Coverage |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | --- |
| Project tests | Full | Full | Full | None | None | None | `harnest test` discovers Go, Python and Node test files, smoke probes and evaluation sets in a project. |
| Offline evaluation | Full | Full | Full | Full | Full | Full | The CLI and [embedded runner](../../internal/goruntime/offline.go) replay evaluation sets with business or strict trajectories, the project judge and JSON reports. SDK hosts supply identity separately from case data. |
| Evaluators and judges | Full | Full | Full | Full | Full | Full | Each SDK offers reusable thresholds, choice fallback, a daily UTC budget and a bound judge. |
| Online evaluation | Full | Full | Full | Full | Full | Full | HTTP hooks score immediately. `onlineEvaluator` scores leased assignments in memory with bounded retries. `evalExporter` receives committed results. |
| Post-run evaluation | Full | Full | Full | Full | Full | Full | Entry-agent selection, daily limits, judging and result delivery run independently of HTTP online evaluation. |
| Human feedback | Full | Full | Full | Full | Full | Full | Use the served feedback API for forms, votes, revisions, inboxes and delivery. |
| Evaluation review | Full | Full | Full | Full | Full | Full | Authorized reviewers can filter and page through evaluations on the served routes. |
| Regression cases | Full | Full | Full | Full | Full | Full | The Playground supports capture and download. Saving requires an editable project workspace. |
| Skill learning | Full | Full | Full | Full | Full | Full | The active run reaches explicit outcomes and proposals through the bridge and sidecar. Automatic learning remains a lifecycle feature. |
| Skill review | Full | Full | Full | Partial | Partial | Partial | Embedded agents can withhold or release proposals through lifecycle callbacks. The review and rollback commands operate on project stores. |

[Project runner](../../cmd/harnest/native_test_runner.go) · [Offline scoring](../../internal/goruntime/offline.go) · [Go judges](../../sdk/go/harnest/parity.go) · [Online hooks](../../internal/goruntime/httpserver/hooks.go) · [Background evaluation](../../internal/goruntime/evals/worker.go) · [Post-turn checks](../../internal/goruntime/lifecycle_improvement.go) · [Review](../../internal/goruntime/httpserver/routes_online_eval.go) · [Feedback](../../internal/goruntime/httpserver/routes_feedback.go) · [Learning](../../internal/goruntime/lifecycle/skills.go) · [Skill commands](../../cmd/harnest/skills.go)

### Observability and developer tools

| Feature | Go C | Py C | TS C | Go E | Py E | TS E | Coverage |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | --- |
| Telemetry | Full | Full | Full | Full | Full | Full | Shared tracing, sampling, audit events and span export. HTTP-specific spans require the handler. |
| Playground | Full | Full | Full | Full | Full | Full | Serve Playground assets, chat, traces, work controls and UI events. Attach a local workspace for project tools. |
| Local development tools | Full | Full | Full | Full | Full | Full | An explicit workspace enables local authoring, Studio projection and MCP inspection routes. Writes require an editable workspace. |
| Studio | Partial | Partial | Partial | None | None | None | Studio recognizes, creates and scaffolds Go, Python and TypeScript projects. Standalone Studio adds every component, edits and moves source, edits workflows, runs commands and previews the agent. A graph that code computes can only be edited in its source. |
| Studio integrations | Partial | Partial | Partial | None | None | None | Studio supports MCP connections with Fused sign-in, company resources and screens from a pack, and Build with AI. `harnest-studio.lock` records installed resources. |

[Telemetry](../../internal/goruntime/telemetry/) · [Playground assets](../../internal/goruntime/httpserver/types.go) · [Project routes](../../cmd/harnest/native_playground_routes.go) · [Launcher routes](../../cmd/harnest-agent/playground.go) · [Studio root detection](../../internal/studio/project.go) · [Studio routes](../../internal/studio/routes.go) · [Fused sign-in](../../internal/studio/mcp.go) · [Studio integrations](../../internal/studio/)

## Lifecycle steps

The following tables expand the 100 feature rows. They group names with identical ratings and do not add to the totals. The four [entry-agent features](../../internal/goruntime/lifecycle_features.go) use the same [13 step contracts](../../schemas/lifecycle-steps.schema.json). An agent used as a graph node or subagent does not inherit them. Built-in steps can require a small or decision model. A project supplies memory load and save independently.

| Names | Go C | Py C | TS C | Go E | Py E | TS E |
| --- | :---: | :---: | :---: | :---: | :---: | :---: |
| `memory.load`, `memory.when`, `memory.extract`, `memory.save` | Full | Full | Full | Full | Full | Full |
| `compaction.when`, `compaction.summarize` | Full | Full | Full | Full | Full | Full |
| `evals_improvement.select`, `evals_improvement.judge`, `evals_improvement.on_result` | Full | Full | Full | Full | Full | Full |
| `skills_improvement.capture`, `skills_improvement.decide`, `skills_improvement.draft`, `skills_improvement.on_proposal` | Full | Full | Full | Full | Full | Full |

These ratings cover running steps. Recording an outcome from a tool is a separate path. So are the HTTP evaluation hook and the skill review commands.

[Go steps](../../sdk/go/harnest/features.go) · [Python steps](../../sdk/python/harnest/sdk/features.py) · [TS steps](../../sdk/node/features.js) · [Runtime dispatch](../../internal/goruntime/lifecycle_features.go)

## Application providers

The [22 IR binding kinds](../../internal/agentir/bindings.go) describe services the application supplies to the runtime. Each binding is lowered to a private unit. Listener-only services require an HTTP request.

| Names | Go C | Py C | TS C | Go E | Py E | TS E |
| --- | :---: | :---: | :---: | :---: | :---: | :---: |
| `modelProvider`, `modelLifecycle` | Full | Full | Full | Full | Full | Full |
| `tokenCounter`, `tokenObserver`, `toolSelector`, `requestTransform` | Full | Full | Full | Full | Full | Full |
| `sessionStore`, `assetStore`, `memoryStore`, `customStore` | Full | Full | Full | Full | Full | Full |
| `durabilityStore`, `durabilityCodec` | Full | Full | Full | Full | Full | Full |
| `credentialProvider`, `skillSource`, `sandboxProvider` | Full | Full | Full | Full | Full | Full |
| `resource`, `spanExporter` | Full | Full | Full | Full | Full | Full |
| `httpRoute`, `interaction`, `tokenScope` | Full | Full | Full | Full | Full | Full |
| `onlineEvaluator`, `evalExporter` | Full | Full | Full | Full | Full | Full |

[Go registration](../../sdk/go/harnest/bindings.go) · [Python registration](../../sdk/python/harnest/sdk/app.py) · [TS registration](../../sdk/node/app.js) · [Binding dispatch](../../cmd/harnest-agent/goappbridge/bindings.go) · [Model and token callbacks](../../cmd/harnest-agent/goappbridge/provider_model.go)

## Unit host operations

These [42 calls](../../sdk/protocol/PROTOCOL.md#calls-back-into-harnest) go in the opposite direction. A unit asks the Harness to do work. The rating includes the public helper and the route back to the runtime. Permissions, connected backends and an appropriate call context still apply.

| Names | Go C | Py C | TS C | Go E | Py E | TS E |
| --- | :---: | :---: | :---: | :---: | :---: | :---: |
| `tool.call`, `storage.call`, `credential.get` | Full | Full | Full | Full | Full | Full |
| `sandbox.run` | Full | Full | Full | Full | Full | Full |
| `session.lease`, `subagent.call` | Full | Full | Full | Full | Full | Full |
| `state.get`, `state.set`, `state.update`, `state.delete` | Full | Full | Full | Full | Full | Full |
| `state.server_get`, `state.server_set`, `state.server_delete`, `state.server_snapshot` | Full | Full | Full | Full | Full | Full |
| `journal.get`, `journal.put` | Full | Full | Full | Full | Full | Full |
| `asset.get`, `asset.put` | Full | Full | Full | Full | Full | Full |
| `asset.stat`, `asset.delete`, `asset.url` | Full | Full | Full | Full | Full | Full |
| `task.create`, `task.run`, `task.defer`, `cron.create` | Full | Full | Full | Full | Full | Full |
| `ui.emit` | Full | Full | Full | Full | Full | Full |
| `approval.request` | Full | Full | Full | Full | Full | Full |
| `client_tool.request` | Full | Full | Full | Full | Full | Full |
| `memory.search`, `memory.store` | Full | Full | Full | Full | Full | Full |
| `skill.load` | Full | Full | Full | Full | Full | Full |
| `skill.list`, `skill.load_resource` | Full | Full | Full | Full | Full | Full |
| `skill.record_outcome`, `skill.propose` | Full | Full | Full | Full | Full | Full |
| `decision.evaluate`, `model.delta`, `step.run` | Full | Full | Full | Full | Full | Full |
| `mcp.call` | Full | Full | Full | Full | Full | Full |
| `mcp.read_resource`, `mcp.get_prompt` | Full | Full | Full | Full | Full | Full |
| `resource.get` | Full | Full | Full | Full | Full | Full |

### Callback behavior

- [Shared host dispatch](../../internal/goruntime/hostops/dispatch_ext.go) sends skill reads to the current catalog and MCP reads through capability hooks and allowlists. A managed resource owner supplies its own JSON projection.
- [Turn operations](../../internal/goruntime/turn_operations.go) verify the lease owner and bind opaque subagent handles to their parent turn. Only declared children are eligible.
- [Compiled Go callbacks](../../cmd/harnest-agent/goappbridge/proxies.go) and [sidecar callbacks](../../internal/sidecar/embedded_loop.go) resolve private per-call identifiers. The runtime keeps the principal, agent name, active run and event sink together.
- [Python](../../sdk/python/harnest/runtime.py) and [Node](../../sdk/node/runtime.js) accept explicit task and cron registrations. Inline callbacks require a live originating worker.
- [Interaction providers](../../cmd/harnest-agent/goappbridge/bindings.go) answer inline calls. Without a responder the host reports a pending wait. Explicit Loop suspensions and declared client tools have their own resume paths.
- [Embedded serving](../../internal/goruntime/embedded_server.go) starts on loopback by default and stops with the runtime. [Workspace routes](../../internal/embeddedapp/project.go) require an explicit project directory. The Python host must keep its event loop available while serving callbacks.

## Hooks and factories

The [27 runtime phases](../../internal/goruntime/contract/types.go) are declared in [Go](../../sdk/go/harnest/lifecycle.go), [Python](../../sdk/python/harnest/sdk/app.py) and [TS](../../sdk/node/app.js). HTTP authentication, session management, feedback and online review hooks require the [server path](../../internal/goruntime/httpserver/hooks.go).

| Names | Go C | Py C | TS C | Go E | Py E | TS E |
| --- | :---: | :---: | :---: | :---: | :---: | :---: |
| `before_invoke`, `after_invoke`, `on_event`, `on_error` | Full | Full | Full | Full | Full | Full |
| `before_model`, `after_model`, `on_model_error` | Full | Full | Full | Full | Full | Full |
| `before_tool`, `after_tool`, `on_tool_error` | Full | Full | Full | Full | Full | Full |
| `before_mcp`, `after_mcp`, `on_mcp_error` | Full | Full | Full | Full | Full | Full |
| `authenticate`, `http_scope`, `http_agent_principal` | Full | Full | Full | Full | Full | Full |
| `before_http`, `after_http`, `on_http_error` | Full | Full | Full | Full | Full | Full |
| `before_create_session`, `before_list_sessions`, `session_created` | Full | Full | Full | Full | Full | Full |
| `feedback_configure`, `feedback_before`, `feedback_after`, `feedback_on_error` | Full | Full | Full | Full | Full | Full |
| `online_eval` | Full | Full | Full | Full | Full | Full |

The [12 setup phases](../../sdk/go/harnest/factory_phases.go) run explicitly. [Python](../../sdk/python/harnest/sdk/app.py) and [TS](../../sdk/node/app.js) install results through portable providers and application configuration.

| Names | Go C | Py C | TS C | Go E | Py E | TS E |
| --- | :---: | :---: | :---: | :---: | :---: | :---: |
| `session_store`, `asset_store`, `custom_store`, `memory_store` | Full | Full | Full | Full | Full | Full |
| `durability_store`, `durability_codec` | Full | Full | Full | Full | Full | Full |
| `credential_provider`, `skill_source`, `resource` | Full | Full | Full | Full | Full | Full |
| `http_routes`, `output_policy`, `telemetry_exporter` | Full | Full | Full | Full | Full | Full |

## Verification

- [SDK parity tests](../../cmd/harnest/sdk_parity_test.go) compile, serve and run the same fixture through Go, Python and TS. They check all 22 binding kinds, callbacks, streamed deltas, UI events, active leases, nested child turns, skill resources, live interactions, managed resources and loading compiled bundles. They check offline suite results and online score delivery. Live sidecar fixtures also run named and inline tasks. A [pack fixture](../../cmd/harnest/testdata/parity/governed.py) uses a real company CLI from a Python unit in each compiled project and each embedded bundle loader. The [ADK](../../sdk/python/tests/test_pack_adk.py) and [LangGraph](../../sdk/python/tests/test_pack_langgraph.py) tests run real apps with a pack.
- [Runtime tests](../../internal/goruntime/turn_operations_test.go) check child isolation, leases, MCP allowlists, named questions and token scopes. [Evaluation tests](../../internal/goruntime/evals/worker_test.go) cover retries, storage, export and shutdown.
- [Matrix checks](../../scripts/check_feature_parity.py) verify the feature inventory, SDK packaging for all three languages, protocol operations, providers, hooks, factory phases, ratings and totals. CI rejects differences between languages within a mode. Only the 13 rows with explicit limits may fall below Full, and their current ratings are the minimum. The slim build also checks that metadata reaches child agents without optional worker backends. The [CI workflow](../../.github/workflows/ci.yml) requires the three toolchains and checks SDK types.
- The suite uses local providers and mock services. It does not execute 600 independent end-to-end scenarios, live cloud calls or external deployments.

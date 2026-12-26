# Harnest feature parity

Harnest is built and maintained by [Fused](https://usefused.com). This matrix follows the [feature classifier](feature-classifier.md) in order. It covers **32 Agent Loop features and 68 Agent Harness features** in the current source tree. Each row rates the behavior described in that classifier.

**The largest difference is how the host enters the runtime.** All six paths run the same Go Loop. A compiled project can serve the full API. Embedded Go also exposes a handler. Embedded Python and TypeScript send turns to a sidecar and receive events and results. A direct turn can pause for approval without providing an authenticated approval endpoint.

[Agent Loop](#agent-loop) · [Agent Harness](#agent-harness) · [Lifecycle steps](#lifecycle-steps) · [Providers](#application-providers) · [Unit calls](#unit-host-operations) · [Hooks and factories](#hooks-and-factories) · [Verification](#verification)

## Reading the matrix

- **C** means a project compiled from a Go, Python or TypeScript root. It includes the project CLI, compiler, launcher and served runtime. A build or Studio row rates the tooling available for that project. Editable workspace features require the project directory.
- **E** means an application started from a live SDK root. Go includes both direct calls and the handler returned by [`embedded.Start`](../../embedded/embedded.go). Python and TS use [`Runtime` in Python](../../sdk/python/harnest/runtime.py) and [`Runtime` in Node](../../sdk/node/runtime.js) with the [Loop sidecar](../../internal/sidecar/embedded_loop.go). Starting a separate project server does not count as embedding.
- **Full** means the public path provides the classified behavior with its normal prerequisites, such as enabled features, models, grants, drivers and stores. **Partial** means only part of the behavior is reachable. **None** means this path has no public entry point for the feature. This includes tools specific to the other deployment mode.
- A feature counts when a supported SDK, configuration or served route reaches it. Internal types, a declaration in IR, and a helper with no runtime dispatch are insufficient on their own. The totals include mode-specific features. Compare the same row across languages to judge parity.

| Ratings across 100 features | Go C | Py C | TS C | Go E | Py E | TS E |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Full | 88 | 87 | 88 | 70 | 50 | 49 |
| Partial | 8 | 8 | 7 | 16 | 27 | 27 |
| None | 4 | 5 | 5 | 14 | 23 | 24 |

**Where the ratings differ**

- **Loop** — All three compiled paths and embedded Go cover the same 30 rows in full. Embedded Python and TS cover 29 in full because direct turns lack UI event delivery. Two limits apply everywhere. Trusted token overrides and the imperative subagent handle are internal.
- **Harness** — The largest differences involve HTTP services, workspace tooling and callbacks that depend on turn context. Check [callback limits](#callback-limits) before relying on a helper from a live agent.

## Agent Loop

The [Go agent](../../internal/goruntime/loop/agent.go) executes turns for every path. For embedded Go, structured and multimodal requests and complete suspension details are available through the handler. Its direct `RunRequest.Input` is a string and its direct `RunResult` omits the suspension record. The [handler test](../../embedded/embedded_test.go) exercises the continuation flow.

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
| Skill selection and loading | Full | Full | Full | Full | Full | Full | Built-in model tools can load skills and resources. [Unit calls](#unit-host-operations) have a separate gap. |
| Turn hooks | Full | Full | Full | Full | Full | Full | Apply hook rewrites, restrictions and early answers. |

[Context and media](../../internal/goruntime/loop/context.go) · [Memory and summaries](../../internal/goruntime/loop/lifecycle.go) · [Input types](../../internal/sidecar/protocol.go) · [Turn hooks](../../internal/goruntime/loop/hooks.go)

### Decide and act

| Feature | Go C | Py C | TS C | Go E | Py E | TS E | Coverage |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | --- |
| Model selection | Full | Full | Full | Full | Full | Full | A step can override the model or provider. |
| Request shaping | Full | Full | Full | Full | Full | Full | Budget reductions, tool selection and request transforms. |
| Token and call budgets | Partial | Partial | Partial | Partial | Partial | Partial | Agent limits and resumed usage work. Trusted per-call scope overrides require an internal Go context helper. |
| Usage reporting | Full | Full | Full | Full | Full | Full | Counters, observations, dry runs and model usage. |
| Overflow behavior | Full | Full | Full | Full | Full | Full | Warn, truncate, compact or fail under the configured policy. |
| Inference and streaming | Full | Full | Full | Full | Full | Full | Stream model output and hold provisional answers for hooks. |
| Stream filtering | Full | Full | Full | Full | Full | Full | Apply visibility policy and event rewrites before delivery. |
| Next action | Full | Full | Full | Full | Full | Full | Choose the tool, repair or answer path. |
| Tool availability | Full | Full | Full | Full | Full | Full | Apply step restrictions and recheck calls at execution. |
| Tool dispatch | Full | Full | Full | Full | Full | Full | Validate, limit concurrency, apply timeouts and commit in order. |
| Tool results | Full | Full | Full | Full | Full | Full | Validate output and reuse a matching successful journal entry. |
| Tool effects | Full | Full | Full | Full | Partial | Partial | Deferred work and UI events share the commit path. Direct sidecar agent turns lack the interactive UI event sink. |
| Scheduling requests | Full | Full | Full | Full | Full | Full | The entry agent can request opted-in targets via `manage_cron`. |
| Subagent calls | Full | Full | Full | Full | Full | Full | Delegate to a registered child, isolate the call and propagate waits. |
| Programmatic delegation | None | None | None | None | None | None | `SubAgentRunner` lives in an internal package. No SDK exposes the start, run, resume and close handle. |
| Failure recovery | Full | Full | Full | Full | Full | Full | Report actionable tool errors and stop repeated failures. |

[Token enforcement](../../internal/goruntime/loop/token_policy.go) · [Trusted scopes](../../internal/goruntime/contract/tokens.go) · [Tool execution](../../internal/goruntime/loop/tools.go) · [UI sink](../../internal/goruntime/runtime_wiring.go) · [Scheduling](../../internal/goruntime/cron.go) · [Imperative runner](../../internal/goruntime/loop/subagent.go)

### Pause, resume and finish

| Feature | Go C | Py C | TS C | Go E | Py E | TS E | Coverage |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | --- |
| Human approval | Full | Full | Full | Full | Full | Full | Suspend for approval, handle denial and continue. Inline unit helpers vary separately. |
| Client tools and private input | Full | Full | Full | Full | Full | Full | Client results and one-shot private input use the same redaction rules. |
| Continuations | Full | Full | Full | Full | Full | Full | Restore the checkpoint, verify approval arguments and resume pending work. Use the Go handler for the continuation ID. |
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
| Agent definitions | Full | Full | Full | Partial | Partial | Partial | Live roots describe agents and graphs. Folder discovery and merging belong to the compiler. |
| SDKs and units | Full | Full | Full | Partial | Partial | Partial | Embedded roots use their own registry. Mixed-language folder assembly and SDK export are project operations. |
| Editor support and type generation | Full | Partial | Full | None | None | None | The CLI syncs all SDKs. Model generation emits Go structs and TS interfaces. Python gets editor files only. |
| Intermediate representation | Full | Full | Full | Full | Full | Full | Compiled projects write IR. Embedded apps build and validate it in memory. |
| Artifacts | Full | Full | Full | None | None | None | Bundle and executable packaging, asset selection and build reports. |
| Local operation | Full | Full | Full | Partial | Partial | Partial | Live roots run prompts and sessions. CLI output formats and artifact launching belong to the project path. |
| Local reload | Full | Full | Full | None | None | None | The loopback development server builds, switches and drains versions. |
| Batch deployment | Full | Full | Full | None | None | None | The gated Go deployment engine accepts project bundles in all three languages and requires a deployer. |

[Project loading](../../engine/load.go) · [CLI](../../cmd/harnest/root.go) · [Unit sync](../../cmd/harnest/units.go) · [Generators](../../internal/agentir/models_gen.go) · [Artifacts](../../cmd/harnest/compile_executable.go) · [Reload](../../cmd/harnest/native_reload.go) · [Deployment](../../engine/deploy.go)

### Models, tools and external capabilities

| Feature | Go C | Py C | TS C | Go E | Py E | TS E | Coverage |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | --- |
| Model connectivity | Full | Full | Full | Full | Full | Full | Shared provider clients, custom models, credentials, TLS, streaming and retries. |
| Model configuration | Full | Full | Full | Full | Full | Full | Generation settings, lifecycle callbacks and dedicated small and decision models. |
| Typed decisions | Partial | Partial | Partial | Partial | Partial | Partial | Batched predicate, choice and score prompts work with the decision model or JEV. The name-only registry has no public SDK registration path. |
| Tool registration | Full | Full | Full | Partial | Partial | Partial | Live registries support typed and client tools. Declarative HTTP tool files use the folder loader. |
| Unit execution | Full | Full | Full | Partial | Partial | Partial | Go hosts registered Go handlers. Python and TS invoke live closures. External programs, mixed workers and WASI use the compiler. |
| Unit host operations | Partial | Partial | Partial | Partial | Partial | Partial | Four protocol calls lack routes. Some helpers and callback transports also differ. See [unit calls](#unit-host-operations). |
| MCP and OpenAPI | Full | Full | Full | Full | Full | Full | Runtime MCP clients support tools, resources, prompts, subscriptions and OpenAPI. Unit-level reads are separate. |
| Sandboxes | Partial | Full | Full | Full | Partial | Partial | Named profiles, Docker and custom providers work. Per-agent selection depends on [callback context](#callback-limits). |
| Fused connectors | Full | Full | Full | None | None | None | Connector management routes are installed by the project server and launcher. Workspace writes require editable mode. |
| Skill sources | Full | Full | Full | Partial | Partial | Partial | Embedded apps can register skill sources. Plugin installation and project skill discovery require a workspace. |
| Managed resources | Full | Full | Full | Full | Full | Full | Runtime-owned resources start and close with the application. Embedded callbacks retain their host state. |

[Model clients](../../internal/goruntime/llm/) · [Decisions](../../internal/goruntime/decide.go) · [Model roles](../../internal/goruntime/lifecycle_improvement.go) · [Unit factories](../../internal/goruntime/wire.go) · [MCP and OpenAPI](../../internal/goruntime/wire_mcp.go) · [Sandbox](../../internal/goruntime/sandbox/) · [Connector routes](../../cmd/harnest/native_playground_routes.go) · [Worker lifetime](../../internal/goruntime/private_workers.go)

### State, memory and durability

| Feature | Go C | Py C | TS C | Go E | Py E | TS E | Coverage |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | --- |
| Sessions | Full | Full | Full | Full | Partial | Partial | Direct turns can reuse a session. Listing, visibility, expiry controls and deletion use the server. |
| Session leases | None | None | None | None | None | None | The snapshot and replacement methods of `SessionLease` are internal. Public state and journal calls are listed [separately](#unit-host-operations). |
| Storage adapters | Full | Full | Full | Full | Full | Full | Memory, SQLite and custom stores are available. PostgreSQL and Redis require a binary linked with the matching driver. |
| Assets | Full | Full | Full | Full | Partial | Partial | Direct turns resolve attachments and use asset providers. Sidecar runtimes expose no session upload or download routes. |
| Long-term memory | Full | Full | Full | Full | Full | Full | Projects own capture, load and save callbacks. Explicit scoped search and storage are separate. |
| Conversation persistence | Full | Full | Full | Full | Full | Full | Session records, checkpoints and journals use the configured store. |
| Run durability | Full | Full | Full | Full | Partial | Partial | Direct turns retain checkpoints and can use durable storage. Response receipts, wait management and signals use the server. |
| Transcript privacy | Full | Full | Full | Full | Full | Full | Exclude temporary prompts, private values and raw media bytes from the safe transcript. |

[Sessions](../../internal/goruntime/httpserver/routes_sessions.go) · [Lease contract](../../internal/goruntime/contract/session_lease.go) · [Backend selection](../../internal/goruntime/store/factory.go) · [Launcher drivers](../../internal/agentlauncher/plan.go) · [Assets](../../internal/goruntime/assets/content.go) · [Persistence](../checkpoints.md)

### Orchestration and background work

| Feature | Go C | Py C | TS C | Go E | Py E | TS E | Coverage |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | --- |
| Agent composition | Full | Full | Full | Full | Full | Full | Bind local children or configure remote A2A clients. Publishing a local A2A server is a separate feature. |
| Workflow graphs | Full | Full | Full | Full | Full | Full | Graph roots support parallel branches, joins, routing, state merging and suspension. |
| Task definitions | Full | Full | Full | Full | Partial | Partial | The sidecar accepts task descriptors. Standalone Python and Node task declarations did not enter the live agent registry. |
| Task execution | Full | Full | Full | Full | Partial | Partial | The shared scheduler runs background work. Sidecar task registration is limited and the inspection and cancellation routes are absent. |
| Schedule targets | Full | Full | Full | Full | Partial | Partial | Sidecars accepted future agent turns. Standalone tasks lacked registration and inline callbacks lacked the persistent worker. |
| Schedule management | Full | Full | Full | Full | Full | Full | An authorized entry agent can create, inspect, edit, pause, resume and delete schedules through `manage_cron`. |
| Lifecycle jobs | Full | Full | Full | Full | Full | Full | Memory capture, summary preparation, evaluation and skill learning run as background jobs on eligible turns. |

[Remote clients](../../internal/goruntime/remotea2a/) · [Graph execution](../../internal/goruntime/graph/engine.go) · [Task binding](../../internal/goruntime/dynamic_task.go) · [Work controls](../../internal/goruntime/httpserver/playground_work.go) · [Callback requirement](../../internal/goruntime/cron.go) · [Sidecar calls](../../internal/sidecar/embedded_loop.go) · [Go callback test](../../embedded/cron_targets_test.go)

### Identity, safety and governance

| Feature | Go C | Py C | TS C | Go E | Py E | TS E | Coverage |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | --- |
| Identity | Full | Full | Full | Full | Partial | Partial | Sidecars accept a user ID and claims from the host. HTTP authentication and request identity hooks require a served request. |
| Credentials | Full | Full | Full | Full | Full | Full | Environment references, secrets and credential providers resolve through the runtime. |
| Permissions | Full | Full | Full | Full | Full | Full | Agent grants, tool and model restrictions, approvals and configured filesystem and network checks apply to runtime-mediated actions. |
| Output privacy | Full | Full | Full | Full | Full | Full | Output policy controls reasoning, tool activity, child messages, decision events and metadata. |
| Pack governance | Full | Full | Full | Full | Full | Full | The compiler, Go host and sidecar can apply governance packs. Framework adapters are rated separately. |
| Approval service | Full | Full | Full | Full | Partial | Partial | Sidecars can resume a wait. The embedding application owns responder authentication and deadlines outside the HTTP approval service. |

[Security](../../internal/goruntime/security/) · [Policy composition](../../internal/governance/) · [Runtime governance](../../internal/goruntime/wire_governance.go) · [HTTP approvals](../../internal/goruntime/httpserver/routes_continuations.go) · [Direct resumes](../../internal/goruntime/loop/agent.go)

### Serving, embedding and extensibility

| Feature | Go C | Py C | TS C | Go E | Py E | TS E | Coverage |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | --- |
| Agent server | Full | Full | Full | Full | None | None | HTTP, SSE, WebSocket and metadata routes require the server. A Go host supplies the listener. |
| Response controls | Full | Full | Full | Full | Partial | Partial | The sidecar supports in-flight cancellation by run ID. Polling receipts, signaling and step inspection require HTTP. |
| Event replay | Full | Full | Full | Full | None | None | Cursor replay uses the server's bounded event buffer. A stored result can supply a terminal event after restart. |
| Protocols | Full | Full | Full | Full | None | None | A2A serving, AG-UI, OpenAPI and interactive docs use optional server routes. |
| Interactive UI | Full | Full | Full | Full | Partial | Partial | Sidecars can handle client-tool and approval waits. Direct agent turns lack an HTTP UI sink. |
| Server customization | Full | Full | Full | Partial | None | None | Go embedding exposes custom routes, hooks and request limits. Its host owns listener binding and TLS. Sidecar registrations do not expose a web endpoint. |
| Embedding | None | None | None | Full | Full | Full | Direct start, run, event delivery, resume, cancellation and close are embedding APIs. Go also offers a handler and in-memory transport. |
| Framework governance | None | None | None | None | Full | None | Only Python's embedded wrapper governs existing ADK or LangGraph runners. |
| Lifecycle hooks | Full | Full | Full | Full | Partial | Partial | Sidecars reach invocation, model, tool and MCP phases. The [other phases](#hooks-and-factories) depend on HTTP requests. |
| Go resource factories | Full | None | None | Full | None | None | Go applications can explicitly run the 12 registry factory phases. Portable service providers have different entry points. |
| Extensions and plugins | Full | Full | Full | Partial | Partial | Partial | Live applications can declare extensions. Discovery, installation and merging of project plugins use the compiler. |
| Packs | Full | Full | Full | Partial | Partial | Partial | Embedded hosts can load governance packs. Pack authoring, project migration, custom CLI commands and binary branding use project tools. |

[Mounted routes](../../internal/goruntime/httpserver/types.go) · [Controls and replay](../../internal/goruntime/httpserver/routes_durability.go) · [Go handler](../../embedded/embedded.go) · [Sidecar operations](../../internal/sidecar/embedded_loop.go) · [Python frameworks](../../sdk/python/harnest/runtime.py) · [Extensions](../../internal/goruntime/extensions.go) · [Plugins](../plugins.md) · [Packs](packs.md)

### Evaluation, feedback and learning

| Feature | Go C | Py C | TS C | Go E | Py E | TS E | Coverage |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | --- |
| Project tests | Full | Full | Full | None | None | None | `harnest test` discovers Go, Python and Node test files, smoke probes and evaluation sets in a project. |
| Offline evaluation | Full | Full | Full | None | None | None | The project runner supports business and strict trajectories and structured result files. |
| Evaluators and judges | Full | Partial | Partial | Full | Partial | Partial | All can supply a judge step. Go also exposes reusable threshold, choice and daily-budget judge helpers. |
| Online evaluation | Partial | Partial | Partial | Partial | None | None | HTTP hooks handle sampling, scoring, capture and deferral. The full leased worker and exporter pipeline is not exposed by the public app bindings. |
| Post-run evaluation | Full | Full | Full | Full | Full | Full | Entry-agent selection, daily limits, judging and result delivery run independently of HTTP online evaluation. |
| Human feedback | Full | Full | Full | Full | None | None | Configurable forms, votes, revision checks, inboxes and delivery use the feedback API. |
| Evaluation review | Full | Full | Full | Full | None | None | The review API filters and pages summaries for authorized callers. |
| Regression cases | Full | Full | Full | Partial | None | None | A Go handler can serve the Playground for chat capture and download. Saving to project files needs the project authoring routes. |
| Skill learning | Partial | Full | Full | Full | Partial | Partial | Automatic learning uses the shared lifecycle. Explicit outcomes and proposals require the active run context. See [callback limits](#callback-limits). |
| Skill review | Full | Full | Full | Partial | Partial | Partial | Embedded agents can withhold or release proposals through lifecycle callbacks. The review and rollback commands operate on project stores. |

[Project runner](../../cmd/harnest/native_test_runner.go) · [Offline scoring](../../cmd/harnest/native_evaluator.go) · [Go judges](../../sdk/go/harnest/parity.go) · [Online hooks](../../internal/goruntime/httpserver/hooks.go) · [Background evaluation](../../internal/goruntime/lifecycle_improvement.go) · [Review](../../internal/goruntime/httpserver/routes_online_eval.go) · [Feedback](../../internal/goruntime/httpserver/routes_feedback.go) · [Learning](../../internal/goruntime/lifecycle/skills.go) · [Skill commands](../../cmd/harnest/skills.go)

### Observability and developer tools

| Feature | Go C | Py C | TS C | Go E | Py E | TS E | Coverage |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | --- |
| Telemetry | Full | Full | Full | Full | Full | Full | Shared tracing, sampling, audit events and span export. HTTP-specific spans require the handler. |
| Playground | Full | Full | Full | Partial | None | None | Go embedding can serve Playground assets and work routes. The full builder and development APIs come from the project server. |
| Local development tools | Full | Full | Full | None | None | None | Local inspection and workspace editing require the project server. Packaged launchers mount a read-only subset. |
| Studio | Partial | Partial | Partial | None | None | None | Workspace editing, scaffolding and jobs exist. Visual graph update and conversion handlers return HTTP 422. Root detection also favors Go and YAML. |
| Studio integrations | Partial | Partial | Partial | None | None | None | Studio supports MCP configuration, pack previews, UI packs and assisted review. Its OAuth callback always reports no pending sign-in. |

[Telemetry](../../internal/goruntime/telemetry/) · [Playground assets](../../internal/goruntime/httpserver/types.go) · [Project routes](../../cmd/harnest/native_playground_routes.go) · [Launcher routes](../../cmd/harnest-agent/playground.go) · [Studio root detection](../../internal/studio/project.go) · [Graph editing](../../internal/studio/catalog.go) · [Studio MCP callback](../../internal/studio/mcp.go) · [Studio integrations](../../internal/studio/)

## Lifecycle steps

The following tables expand the 100 feature rows. They group names with identical ratings and do not add to the totals. The four [entry-agent features](../../internal/goruntime/lifecycle_features.go) use the same [13 step contracts](../../schemas/lifecycle-steps.schema.json). An agent used as a graph node or subagent does not inherit them. Built-in steps can require a small or decision model. A project supplies memory load and save independently.

| Names | Go C | Py C | TS C | Go E | Py E | TS E |
| --- | :---: | :---: | :---: | :---: | :---: | :---: |
| `memory.load`, `memory.when`, `memory.extract`, `memory.save` | Full | Full | Full | Full | Full | Full |
| `compaction.when`, `compaction.summarize` | Full | Full | Full | Full | Full | Full |
| `evals_improvement.select`, `evals_improvement.judge`, `evals_improvement.on_result` | Full | Full | Full | Full | Full | Full |
| `skills_improvement.capture`, `skills_improvement.decide`, `skills_improvement.draft`, `skills_improvement.on_proposal` | Full | Full | Full | Full | Full | Full |

These ratings cover running steps. Recording an outcome from a tool is a separate path. So are the HTTP evaluation hook and the skill review commands.

[Go steps](../../sdk/go/harnest/features.go) · [Python steps](../../sdk/python/unit/features.py) · [TS steps](../../sdk/node/features.js) · [Runtime dispatch](../../internal/goruntime/lifecycle_features.go)

## Application providers

The [18 IR binding kinds](../../internal/agentir/bindings.go) describe services supplied **by the application**. A provider rating covers registration and use by the runtime. For example, the runtime can ask a `skillSource` for its catalog even where a unit cannot call `skill.list`. Sidecar apps can declare `httpRoute` but the embedded protocol has no HTTP request entry point.

| Names | Go C | Py C | TS C | Go E | Py E | TS E |
| --- | :---: | :---: | :---: | :---: | :---: | :---: |
| `modelProvider`, `modelLifecycle` | Full | Full | Full | Full | Full | Full |
| `tokenCounter`, `tokenObserver`, `toolSelector`, `requestTransform` | Full | Full | Full | Full | Full | Full |
| `sessionStore`, `assetStore`, `memoryStore`, `customStore` | Full | Full | Full | Full | Full | Full |
| `durabilityStore`, `durabilityCodec` | Full | Full | Full | Full | Full | Full |
| `credentialProvider`, `skillSource`, `sandboxProvider` | Full | Full | Full | Full | Full | Full |
| `resource`, `spanExporter` | Full | Full | Full | Full | Full | Full |
| `httpRoute` | Full | Full | Full | Full | None | None |

[Go registration](../../sdk/go/harnest/bindings.go) · [Python registration](../../sdk/python/unit/app.py) · [TS registration](../../sdk/node/app.js) · [Binding dispatch](../../cmd/harnest-agent/goappbridge/bindings.go) · [Model and token callbacks](../../cmd/harnest-agent/goappbridge/provider_model.go)

## Unit host operations

These [40 calls](../../sdk/protocol/PROTOCOL.md#calls-back-into-harnest) go in the opposite direction. A unit asks the Harness to do work. The rating includes the public helper and the route back to the runtime. Permissions, connected backends and an appropriate call context still apply.

| Names | Go C | Py C | TS C | Go E | Py E | TS E |
| --- | :---: | :---: | :---: | :---: | :---: | :---: |
| `tool.call`, `storage.call`, `credential.get` | Full | Full | Full | Full | Full | Full |
| `sandbox.run` | Partial | Full | Full | Full | Partial | Partial |
| `state.get`, `state.set`, `state.update`, `state.delete` | Full | Full | Full | Full | Full | Full |
| `state.server_get`, `state.server_set`, `state.server_delete`, `state.server_snapshot` | Full | Full | Full | Full | Full | Full |
| `journal.get`, `journal.put` | Full | Full | Full | Full | Full | Full |
| `asset.get`, `asset.put` | Full | Full | Full | Full | Full | Full |
| `asset.stat`, `asset.delete`, `asset.url` | Full | Partial | Full | Full | Partial | Full |
| `task.create`, `task.run`, `task.defer`, `cron.create` | Full | Full | Full | Full | Partial | Partial |
| `ui.emit` | Partial | Full | Full | Full | None | None |
| `approval.request` | None | Partial | None | None | Partial | None |
| `client_tool.request` | Partial | Partial | Partial | Partial | Partial | Partial |
| `memory.search`, `memory.store` | Full | Full | Full | Full | Full | Full |
| `skill.load` | Full | Full | Full | Full | Full | Full |
| `skill.list`, `skill.load_resource` | None | None | None | None | None | None |
| `skill.record_outcome`, `skill.propose` | Partial | Full | Full | Full | None | None |
| `decision.evaluate`, `model.delta`, `step.run` | Full | Full | Full | Full | Full | Full |
| `mcp.call` | Full | Full | Full | Full | Full | Full |
| `mcp.read_resource`, `mcp.get_prompt` | None | None | None | None | None | None |
| `resource.get` | Partial | Partial | Partial | Partial | Partial | Partial |

**Four calls have no shared dispatch route.** The SDKs declare `skill.list`, `skill.load_resource`, `mcp.read_resource` and `mcp.get_prompt`. The [core switch](../../internal/goruntime/hostops/dispatch.go) and [extended switch](../../internal/goruntime/hostops/dispatch_ext.go) route the other 36 names. The [built-in skill tools](../../internal/goruntime/loop/tools.go) and [MCP client](../../internal/goruntime/mcp/capabilities.go) operate independently.

### Callback limits

| Area | What changes the rating |
| --- | --- |
| Assets | [Python’s asset proxy](../../sdk/python/unit/__init__.py) exposes get and put. Its synchronous worker bridge can request the other operations by name. [Go](../../sdk/go/unit/ctx_ext.go) and [TS](../../sdk/node/protocol.js) have dedicated helpers. URL generation requires store support. |
| Inline approvals | [Go declares the live helper](../../sdk/go/unit/ctx_ext.go), but the [Go app callback switch](../../sdk/go/harnest/unit_runner_callbacks.go) omits `approval.request`. Python can issue it. TS returns a suspension instead. The [default runtime](../../internal/goruntime/wire.go) reports a pending wait for inline approval and client-tool requests. Ordinary approval suspensions and declared client tools have their own Loop paths. |
| Resources | The default [resource lookup](../../internal/goruntime/wire_extended.go) searches connected MCP servers by URI. Starting a managed application resource does not make its object available through this call. |
| Task targets | The [sidecar](../../internal/sidecar/embedded_loop.go) can register supplied task descriptors. [Python](../../sdk/python/harnest/runtime.py) collects registered units and [Node](../../sdk/node/runtime.js) builds its worker with an empty folder list. In both probes a separately declared task was absent. Passing it as a tool failed validation. Creating a schedule for a future agent turn worked. |
| Inline callbacks | The [scheduler](../../internal/goruntime/cron.go) requires a persistent worker for live callbacks. The [Python worker](../../internal/goruntime/pyunit/callbacks.go), [persistent process worker](../../internal/goruntime/procunit/callbacks.go) and [Go bridge](../../cmd/harnest-agent/goappbridge/proxies.go) attach one. A sidecar reverse call does not. |
| Turn context | [Skill learning](../../internal/goruntime/skill_learning.go) reads the active run tracker, [UI events](../../internal/goruntime/runtime_wiring.go) need a sink and [sandbox selection](../../internal/goruntime/wire.go) uses the agent name in the Go context. The [compiled Go bridge](../../cmd/harnest-agent/goappbridge/client.go) can use an in-process transport or a separate app process. The [in-process path](../../cmd/harnest-agent/goappbridge/inproc.go) preserves context. Separate HTTP and sidecar requests do not inherit those values. The Go process-boundary ratings come from tracing the code. |
| Observed sidecar behavior | During a locally simulated model’s tool call in each embedded sidecar, `skill.record_outcome` and `skill.propose` reported no active run. `ui.emit` acknowledged the call but no UI event reached the turn stream. The ratings cover delivery to the caller. |

## Hooks and factories

The [27 runtime phases](../../internal/goruntime/contract/types.go) are declared in [Go](../../sdk/go/harnest/lifecycle.go), [Python](../../sdk/python/unit/app.py) and [TS](../../sdk/node/app.js). The sidecar enters the Loop directly. HTTP authentication, session management, feedback and online review hooks require the [server path](../../internal/goruntime/httpserver/hooks.go).

| Names | Go C | Py C | TS C | Go E | Py E | TS E |
| --- | :---: | :---: | :---: | :---: | :---: | :---: |
| `before_invoke`, `after_invoke`, `on_event`, `on_error` | Full | Full | Full | Full | Full | Full |
| `before_model`, `after_model`, `on_model_error` | Full | Full | Full | Full | Full | Full |
| `before_tool`, `after_tool`, `on_tool_error` | Full | Full | Full | Full | Full | Full |
| `before_mcp`, `after_mcp`, `on_mcp_error` | Full | Full | Full | Full | Full | Full |
| `authenticate`, `http_scope`, `http_agent_principal` | Full | Full | Full | Full | None | None |
| `before_http`, `after_http`, `on_http_error` | Full | Full | Full | Full | None | None |
| `before_create_session`, `before_list_sessions`, `session_created` | Full | Full | Full | Full | None | None |
| `feedback_configure`, `feedback_before`, `feedback_after`, `feedback_on_error` | Full | Full | Full | Full | None | None |
| `online_eval` | Full | Full | Full | Full | None | None |

The [12 Go resource factories](../../sdk/go/harnest/factory_phases.go) require an explicit registry call. Python and TS can supply many of the same resources through [application providers](#application-providers).

| Names | Go C | Py C | TS C | Go E | Py E | TS E |
| --- | :---: | :---: | :---: | :---: | :---: | :---: |
| `session_store`, `asset_store`, `custom_store`, `memory_store` | Full | None | None | Full | None | None |
| `durability_store`, `durability_codec` | Full | None | None | Full | None | None |
| `credential_provider`, `skill_source`, `resource` | Full | None | None | Full | None | None |
| `http_routes`, `output_policy`, `telemetry_exporter` | Full | None | None | Full | None | None |

## Verification

- **Code review** followed [compiled startup](../../cmd/harnest-agent/goappbridge/client.go), [in-process Go startup](../../cmd/harnest-agent/goappbridge/inproc.go) and [sidecar startup](../../internal/sidecar/embedded_loop.go) through [runtime assembly](../../internal/goruntime/runtime.go). The ratings include the working tree's SDK and IR changes.
- **Repository tests** passed for the [six SDK paths](../../cmd/harnest/sdk_parity_test.go), [TypeScript extension loading](../../cmd/harnest/sdk_extension_parity_test.go), [Go embedding](../../embedded/embedded_test.go), [sidecar behavior](../../internal/sidecar/server_test.go) and [schema parity](../../schemas/sdk_parity_test.go). The compiled fixture checks all 18 binding names and calls selected services. The embedded fixture checks a smaller set of callbacks.
- **Additional local probes** used a deterministic model provider and live Python and Node runtimes. Both completed a mid-call approval and resume, accepted a future-turn schedule and reproduced the callback limits above. These were one-off checks, outside CI.
- **Scope** covers implementation paths. The tests do not exercise all 600 cells independently. Live cloud providers, every optional storage driver and external deployments were not exercised for this inventory.

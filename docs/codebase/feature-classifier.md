# Harnest feature classifier

Harnest is built and maintained by [Fused](https://usefused.com). This inventory groups its features by the responsibility they carry in an agent system.

| Category | Question it answers | Includes |
| --- | --- | --- |
| [Agent Loop](#agent-loop) | What happens next in this turn? | Preparing context, calling the model, taking actions, waiting, resuming, checking the answer and stopping |
| [Agent Harness](#agent-harness) | What makes the agent runnable, controllable and useful across turns? | Authoring, tools, models, memory, orchestration, permissions, persistence, serving, evaluation and operations |

**Classify the behavior, even when one feature spans both categories.** For a refund request, the Harness authenticates the customer, supplies the refund tool and requires approval. The Loop asks the model what to do, pauses at the tool call, and continues from that call after approval. The Harness keeps the checkpoint while the user decides and records the outcome afterward.

This inventory classifies behavior across Go, Python and TypeScript. A row can cover several related operations. SDK-specific entry points are labeled where they matter. For differences between the SDKs and runtime, see [unit host operations](#unit-host-operations) and [repository verification](#repository-verification).

**Find a feature**

- [Agent Loop](#agent-loop) — [Prepare](#1-prepare-the-turn) · [Decide and act](#2-decide-and-act) · [Pause, resume and finish](#3-pause-resume-and-finish)
- [Agent Harness](#agent-harness) — [Build](#1-authoring-compilation-and-distribution) · [Capabilities](#2-models-tools-and-external-capabilities) · [State](#3-state-memory-and-durability) · [Orchestration](#4-orchestration-and-background-work) · [Governance](#5-identity-safety-and-governance) · [Serving](#6-serving-embedding-and-extensibility) · [Evaluation](#7-evaluation-feedback-and-learning) · [Developer tools](#8-observability-and-developer-tools)
- [Where the categories meet](#where-the-categories-meet) — [Lifecycle features](#the-four-lifecycle-features) · [Application providers](#application-providers) · [Unit host operations](#unit-host-operations) · [Hook phases](#hook-phases) · [Go resource factories](#go-resource-factories)

## Agent Loop

The Loop owns the sequence of decisions within a turn. A turn can include several model calls, parallel tools and a wait that outlives the process that started it.

### 1. Prepare the turn

| Feature | Loop responsibility |
| --- | --- |
| Entry checks | Check agent permissions, validate structured input and reject invalid attachments before inference. |
| Conversation context | In `session` mode, include previous messages. Both `turn` and `none` omit earlier turns from the prompt while preserving the stored conversation. Merge session state and request updates separately. |
| History repair | Remove unanswered tool calls and orphaned results from model history, including incomplete exchanges left by an abandoned wait. |
| Prompt construction | Keep base instructions, skill index, output schema instructions and tool order stable. Apply temporary model directives only to the current step. |
| Multimodal input | Keep supported images, audio, video and PDFs available across tool and repair steps. A tool-only file can appear in the prompt as a named asset reference. Keep its bytes out of the prompt. |
| User memory | Load the user's notes once for the run. Insert them as labeled data in the model's view while keeping them out of the saved conversation. |
| History compaction | Use a saved summary and recent messages. If necessary, extend the summary or shorten the context while keeping tool calls paired with their results. |
| Skill selection and loading | Show an index of all skills or select entries by keyword or decision model. Load instructions and resources on demand through `load_skill` and `load_skill_resource` with tool permissions and hooks. |
| Turn hooks | Apply permitted changes to the input, state, identity, instructions and tools. Accept an early answer supplied by a hook. |

[Turn entry](../../internal/goruntime/loop/agent.go) · [Context construction](../../internal/goruntime/loop/context.go) · [Attachment handling](../../internal/goruntime/assets/content.go) · [Memory and summaries](../../internal/goruntime/loop/lifecycle.go)

### 2. Decide and act

| Feature | Loop responsibility |
| --- | --- |
| Model selection | Resolve the model for this step, apply model overrides and temporary instructions, and expose only permitted tools. |
| Request shaping | Limit recent turns and tool-result size, select tools and transform the messages or schemas sent to the model. |
| Token and call budgets | Prefer a trusted per-agent policy, then a scope-wide policy, then the agent default. Reserve output capacity and enforce input, output, total token and call limits across steps and resumes. |
| Usage reporting | Estimate or count the proposed request, account for reported model usage and emit `token.report` when observation is enabled. Support dry runs. |
| Overflow behavior | Apply the configured response to excess context or input, such as warning, truncation, compaction or failure. |
| Inference and streaming | Process text, reasoning, usage and tool calls as they arrive. Hold provisional answer text when a hook can replace or reject it. |
| Stream filtering | Filter reasoning, tool activity, subagent messages, decision results and metadata before `on_event` hooks can drop or rewrite an event. |
| Next action | When the model requests tools, run them and use their results in the next step. Otherwise, validate the answer, request a correction or finish. |
| Tool availability | Apply per-step tool allowlists and hiding directives. Recheck access when a model requests a hidden or unlisted action. Return a denial or stop according to policy. |
| Tool dispatch | Validate and rewrite arguments, enforce timeouts and run eligible calls concurrently up to the configured limit. Commit outcomes in call order. |
| Tool results | Validate outputs, apply hook changes and state updates and feed results back to the model. For durable tools, reuse a successful result matching the tool, call ID and canonical arguments. |
| Tool effects | Dispatch deferred tasks and UI events as each outcome is committed. Supply correlation IDs so the Harness can associate the work with the originating call. |
| Scheduling requests | The entry agent can choose `manage_cron` and supply arguments for an enabled dynamic target. The Harness grants access, manages the schedule and dispatches future work. |
| Subagent calls | Check depth, derive an isolated child session when the parent has one, copy state and pass the principal and parent hooks. Propagate the child's result or suspension. |
| Programmatic delegation | Let a tool or task start, run, resume and close a subagent handle with its own limits and optional timeout. |
| Failure recovery | Report tool errors to the model where allowed. Detect repeated failing calls, prompt a change of approach and stop persistent repetition. |

[Model and action sequence](../../internal/goruntime/loop/agent.go) · [Event filtering and effects](../../internal/goruntime/loop/hooks.go) · [Token policy](../../internal/goruntime/loop/token_policy.go) · [Schedule tool](../../internal/goruntime/cron.go) · [Tool execution](../../internal/goruntime/loop/tools.go) · [Subagents](../../internal/goruntime/loop/subagent.go)

### 3. Pause, resume and finish

| Feature | Loop responsibility |
| --- | --- |
| Human approval | Pause before an action when required. On denial, tell the model or end the run according to policy. Approval precedes client execution when both are required. |
| Client tools and private input | Ask the client to perform work or supply a one-shot private value. Keep a safe replacement in the transcript. Reject durable execution for private-input tools. |
| Continuations | Preserve the pending tool batch and completed results. Resume the waiting call, including a mid-call or nested subagent suspension, and verify the approved arguments. |
| Structured output | Validate the proposed answer against its schema, attempt bounded repairs and reject an unusable answer, including a reasoning-only reply. |
| Answer publication | Apply final hooks and output policy. Store the accepted structured value or fallback text under the configured output key. Release held answer text after the session commit succeeds. |
| Session commit | Merge messages and state changes. Retry conflicting writes without repeating model calls or tool effects. Respect session deletion or replacement during the turn. |
| Termination | Finish, suspend or fail the turn. Honor cancellation, step and token ceilings, and hand completed work to the configured lifecycle services. |

[Continuation handling](../../internal/goruntime/loop/agent.go) · [Schema validation](../../internal/goruntime/loop/schema.go) · [Session commits](../../internal/goruntime/loop/session.go)

## Agent Harness

The Harness supplies the environment in which a Loop runs. It can also coordinate multiple loops, run a tool without a model, or govern a framework that owns its own execution.

### 1. Authoring, compilation and distribution

| Feature | Harness responsibility |
| --- | --- |
| Project lifecycle | Initialize, scaffold, upgrade and diagnose projects. Add tools, tasks, cron jobs, subagents, MCP servers, lifecycle files and evals. Install authoring guidance separately from runtime skills. |
| Agent definitions | Discover YAML, Markdown, agent cards, instructions, typed data models and code-defined agents or graphs. Merge folder contributions with explicit registrations. |
| SDKs and units | Discover Go, Python and TypeScript/JavaScript applications and combine units written in different languages. Install bundled Python and Node SDKs offline or export SDK files. |
| Editor support and type generation | Use `units sync` to write version-matched SDK files for editors and generate Go structs and TypeScript interfaces from declared `dataModels`. |
| Intermediate representation | Compile to `agent-ir.json`. Validate schemas, references, policies, service bindings and lifecycle steps. Keep executable callbacks behind unit references. |
| Artifacts | Build runnable bundles or native executables, include required assets and workers, track digests and report runtime components and sizes. Python and Node workers still need their host interpreters. |
| Local operation | Run prompts with text, JSON or NDJSON output, reuse sessions, serve projects and launch compiled artifacts. |
| Local reload | On loopback, build a replacement before switching traffic. Keep the running version on build failure and drain the previous version after a successful switch. |
| Batch deployment | The gated deployment engine runs multiple deployments with bounded parallelism, optional fail-fast behavior and per-target results. |

[CLI](../../cmd/harnest/root.go) · [Unit synchronization](../../cmd/harnest/units.go) · [Type generation](../../internal/agentir/models_gen.go) · [Reload](../../cmd/harnest/native_reload.go) · [Compiler and IR](../../internal/agentir/) · [Launcher](../../internal/agentlauncher/) · [Packaging](../../internal/agentpack/) · [Deployment engine](../../engine/deploy.go) · [Feature gate](../../internal/features/deployment.go)

### 2. Models, tools and external capabilities

| Feature | Harness responsibility |
| --- | --- |
| Model connectivity | Supply OpenAI Responses and Chat Completions, Anthropic Messages and Gemini clients, Azure, Bedrock and Vertex configuration, and custom model providers. Manage credentials, TLS, retries and streaming transports. |
| Model configuration | Configure sampling, reasoning, thinking budgets, prompt caching and model lifecycle callbacks. Supply separate small and decision models for supporting work. |
| Typed decisions | Answer predicate, choice and score questions. Support named decisions, batches, confidence or distributions where available, fallback behavior, model-backed decisions and a dedicated JEV service. |
| Tool registration | Bind typed tools, client tools and declarative HTTP tools to agents. Supply schemas, executors and execution policies. |
| Unit execution | Run native Go code, Python and Node workers, custom processes and WASI modules. Pass deadlines and invocation context. |
| Unit host operations | Check operation allowlists and route calls from units back to the host. A unit can call another tool across languages, use a store or request an approval mid-call. See [operation coverage](#unit-host-operations). |
| MCP and OpenAPI | Discover and filter MCP tools, read resources, render prompts and manage subscriptions over stdio, SSE or streamable HTTP. Adapt OpenAPI operations into callable tools. |
| Sandboxes | Assign named execution profiles to agents, select Docker or a custom provider, stage files, constrain network access and enforce resource, time and output limits. |
| Fused connectors | Authorize access to a Fused workspace, discover services and operations, deploy or select a versioned MCP server and issue execution tokens. |
| Skill sources | Discover project, plugin, remote and application-provided skills. Cache and load skill documents and resources. Check whether learned skills remain permitted. |
| Managed resources | Initialize shared dependencies, keep compatible private callbacks on the same persistent worker within a runtime, drain outstanding work and close resources. |

[Model clients](../../internal/goruntime/llm/) · [Decisions](../../internal/goruntime/decisions/) · [Unit protocol](../../sdk/protocol/PROTOCOL.md) · [Host operations](../../internal/goruntime/hostops/) · [MCP](../../internal/goruntime/mcp/) · [Fused connectors](../../internal/goruntime/connectors/) · [Sandbox](../../internal/goruntime/sandbox/) · [Skills](../../internal/goruntime/skills/) · [Worker ownership](../../internal/goruntime/private_workers.go)

### 3. State, memory and durability

| Feature | Harness responsibility |
| --- | --- |
| Sessions | Create, reserve, list, retrieve, update, hide, expire and delete conversations. Check ownership and clean up session-owned work on deletion. |
| Session leases | Return snapshots and support revision-aware updates to public and server-private state. Preserve `_harnest` and configured protected keys or prefixes when replacing application data. |
| Storage adapters | Provide named custom stores and backend-specific support for in-memory, SQLite, PostgreSQL and Redis storage. |
| Assets | Inspect media and enforce upload limits. Bind temporary tool files to an invocation and durable uploads to an owner and session. Support retrieval, download and cleanup retries. |
| Long-term memory | Run the project's capture, save and load callbacks. Separately provide a searchable memory store for explicit operations. The project decides which facts to retain. |
| Conversation persistence | The session store holds the transcript, state, active checkpoint and durable tool journal. A successful journal match avoids re-execution. External effects can still occur before a write succeeds. |
| Run durability | Track run status, result receipts, pending waits, signals and leases where supported. Allow custom serialization and recovery of interrupted work. |
| Transcript privacy | Keep temporary prompt material, raw attachment bytes and private inputs out of the saved transcript. Store summaries separately so compaction preserves the conversation. |

[Session and storage contracts](../checkpoints.md) · [Session leases](../../internal/goruntime/contract/session_lease.go) · [Storage adapters](../../internal/goruntime/store/) · [Assets](../../internal/goruntime/assets/) · [Durability](../../internal/goruntime/durability/) · [Memory](../../internal/goruntime/lifecycle/memory.go)

### 4. Orchestration and background work

| Feature | Harness responsibility |
| --- | --- |
| Agent composition | Bind local subagents and connect remote agents through Agent2Agent (A2A). Discover cards, validate remote interfaces, stream or poll tasks, subscribe to updates and cancel work. |
| Workflow graphs | Route and join parallel branches in a directed acyclic graph. Isolate node sessions, merge state deterministically and checkpoint suspended siblings. A graph can run several agent loops or only tools. |
| Task definitions | Register tasks or create reusable session-owned bindings with arguments. Creation can be independent of execution. Run a binding on demand or use it in a schedule. |
| Task execution | Queue immediate or delayed work. Control queue concurrency, retries, backoff, timeouts and cancellation. Track results and recover eligible runs by stable ID with durable storage. |
| Schedule targets | Dispatch fixed UTC cron jobs and session-owned dynamic schedules. Target a registered task, a callback on its original worker or a future turn in the same session. Worker-local callbacks depend on that worker staying alive. |
| Schedule management | Create, edit, pause, resume and delete dynamic schedules. Enforce run and consecutive-failure limits. Recheck the target, policy and session owner before execution. |
| Lifecycle jobs | Schedule memory capture, summary preparation, evaluation and skill learning after eligible runs. Track idle conversations and separate background queues from application tasks. |

[Graphs](../../internal/goruntime/graph/engine.go) · [Remote agents](../../internal/goruntime/remotea2a/) · [Task bindings](../../internal/goruntime/work/dynamic_task.go) · [Task runs](../../internal/goruntime/work/task_run.go) · [Schedules](../../internal/goruntime/work/dynamic_cron.go) · [Cron dispatch](../../internal/goruntime/cron_dispatch.go) · [Lifecycle jobs](../../internal/goruntime/lifecycle_features.go)

### 5. Identity, safety and governance

| Feature | Harness responsibility |
| --- | --- |
| Identity | Authenticate anonymous, bearer, header or JWT/JWKS requests. Verify required claims and distinguish the caller from the agent's runtime identity. |
| Credentials | Resolve environment references, secrets and scoped downstream credentials. Manage access and cleanup for a session or invocation. |
| Permissions | Define agent and tool grants, model and tool allowlists, approval requirements, denial behavior, filesystem boundaries and outbound network rules. |
| Output privacy | Decide whether to expose reasoning, tool activity, subagent messages, decision results and agent metadata. Control raw metadata retention and private input handling. |
| Pack governance | Compose organization policies, protected state prefixes, auth and transport requirements, model budgets and ordered hooks. Apply enforcement across projects and framework adapters. |
| Approval service | Store pending requests, authenticate the responding party, enforce deadlines and deliver approval or client-tool results to the suspended run. |

[Security](../../internal/goruntime/security/) · [Governance](../../internal/governance/) · [Policy enforcement](../../internal/goruntime/wire_governance.go) · [Continuation routes](../../internal/goruntime/httpserver/routes_continuations.go)

### 6. Serving, embedding and extensibility

| Feature | Harness responsibility |
| --- | --- |
| Agent server | Serve HTTP requests, SSE streams and live WebSocket sessions. Provide health and agent metadata. |
| Response controls | Poll results, inspect execution steps, send named signals and cancel running or waiting responses within the caller's scope. |
| Event replay | Resume from an `after` cursor and follow live events in a bounded memory buffer. After restart a saved receipt can supply a terminal event. Earlier stream frames are lost. |
| Protocols | Publish A2A cards and task operations, stream AG-UI events and serve OpenAPI descriptions and interactive API documentation. |
| Interactive UI | Forward application UI events, client-tool requests and approval decisions between the running agent and its client. |
| Server customization | Register routes and HTTP hooks. Configure TLS, CORS, remote binding, request limits and timeouts. |
| Embedding | Run, stream, cancel, resume and shut down in a Go host or through the Python and Node sidecar. Go also exposes tool names, an HTTP handler and an in-memory HTTP transport. |
| Framework governance | Apply policies to existing Python ADK and LangGraph applications while their own runners retain control of execution. |
| Lifecycle hooks | Order invocation, model, tool, MCP, HTTP, session, identity, feedback and evaluation callbacks. Pass supported rewrites and redactions forward to later callbacks in the same phase. |
| Go resource factories | Let a Go application run [ordered factories](#go-resource-factories) and register the returned stores, policies, routes and services. |
| Extensions and plugins | Compose reusable extension packages with dependencies, capabilities and contributions. Install Agent Plugins that supply skills and MCP servers. |
| Packs | Distribute governance, skills, resources, project initialization, migrations and custom commands. Validate packs, track versions and build branded CLI binaries. |

[HTTP server](../../internal/goruntime/httpserver/) · [Response controls](../../internal/goruntime/httpserver/routes_durability.go) · [Event buffer](../../internal/goruntime/httpserver/response_events.go) · [Go embedding](../../embedded/embedded.go) · [Sidecar](../../internal/sidecar/) · [Python adapters](../../sdk/python/harnest/) · [Extensions](../../internal/agentir/extensions.go) · [Plugins](../plugins.md) · [Packs](packs.md)

### 7. Evaluation, feedback and learning

| Feature | Harness responsibility |
| --- | --- |
| Project tests | Validate a project and run unit, smoke and offline evaluation suites with `harnest test`. |
| Offline evaluation | Run evaluation sets, compare answers and tool trajectories in `business` or `strict` mode, reuse the live evaluator and export structured JSON results. |
| Evaluators and judges | Score deterministic metrics and rubrics or use custom and model-backed judges. Map typed decisions to scores with thresholds, allowed choices and fallbacks. Track budgets, versions and reasons for missing scores. |
| Online evaluation | Select, sample, capture or skip observations. Score immediately or queue metrics for leased processing with retries. Store scores and export results. |
| Post-run evaluation | The `evals_improvement` lifecycle feature samples completed runs, applies a daily limit to live evaluator calls and delivers results to the configured callback. |
| Human feedback | Configure forms, ratings, reasons and corrections. Manage revisions, expiry, reviewer inboxes and retried delivery. |
| Evaluation review | Give authorized reviewers paginated summaries without raw payloads. Filter by configuration, policy version, mode, reason or revision and inspect missing scores. |
| Regression cases | Capture visible Playground chat text as an editable test case. Reviewer actions open a blank draft to keep unverified feedback out of tests. Save to the workspace where enabled or download the suite. |
| Skill learning | Group repeated workflows by tool sequence or decision. Exclude scheduled runs, failures and negative outcomes from automatic learning. Units can explicitly record an outcome or request a proposal. |
| Skill review | Scope drafts to an agent or user. Withhold them until approval unless the project explicitly releases them. Support rejection, retirement, rollback and permission checks on use. |

[Project tests](../../cmd/harnest/commands.go) · [Offline evaluator](../../cmd/harnest/native_evaluator.go) · [Online evaluation](../../internal/goruntime/evals/) · [Post-run evaluation](../../internal/goruntime/lifecycle/evals.go) · [Judges](../../internal/goruntime/decisions/) · [Feedback](../../internal/goruntime/feedback/) · [Review API](../../internal/goruntime/httpserver/routes_online_eval.go) · [Regression cases](../../internal/playground/builder.js) · [Skill learning](../../internal/goruntime/lifecycle/skills.go) · [Skill review](../../internal/goruntime/skills/learning_catalog.go)

### 8. Observability and developer tools

| Feature | Harness responsibility |
| --- | --- |
| Telemetry | Propagate trace context, sample runs, record spans, collect usage reports and export traces, logs and privacy-conscious audit events through OpenTelemetry or custom exporters. |
| Playground | Chat with a running agent, inspect traces, test evaluations, manage tasks and schedules, and display application UI events. |
| Local development tools | Inspect architecture, source and MCP capabilities locally. With workspace reload enabled, edit project documents, forms and MCP definitions from the running development server. |
| Studio | Browse workspaces, edit projects and graphs, scaffold components, review ownership and restore deleted components. Preview changes, inspect diagnostics and manage jobs. |
| Studio integrations | Configure MCP connections and OAuth, preview packs and transports, use UI packs and review AI-assisted change proposals. |

[Telemetry](../../internal/goruntime/telemetry/) · [Playground](../../internal/playground/) · [Local development tools](../../internal/goruntime/devstudio/) · [Studio](../../internal/studio/)

## Where the categories meet

### The four lifecycle features

The four entries under `runtime.features` attach only to the **entry agent**. Subagents do not inherit them. A graph entry point leaves them idle, even if its nodes run agents. Ordinary phase hooks can still run.

Each of the 13 steps has one implementation. A project replacement can call `step.run` where a built-in exists. The project supplies memory loading and saving independently. Loading can run on its own. A missing small or decision model can leave a dependent feature idle. [Startup status](../../internal/goruntime/lifecycle_features.go) reports why.

| Feature | Agent Loop | Agent Harness |
| --- | --- | --- |
| `memory` | Calls `memory.load` when connected and places the user’s notes in context. | Runs `memory.when` and `memory.extract` for eligible conversations when the project supplies `memory.save`. |
| `compaction` | Fits a summary and recent messages into the next request. Can request a fresh summary during the turn. | Supplies `compaction.when` and `compaction.summarize`. Prepares cross-turn summaries only when the agent uses earlier turns. |
| `evals_improvement` | Commits the answer and hands off the finished run. | Runs `evals_improvement.select`, `evals_improvement.judge` and `evals_improvement.on_result` in the background. |
| `skills_improvement` | Executes the workflow. Later turns can select and load released skills. | Runs `skills_improvement.capture`, `skills_improvement.decide`, `skills_improvement.draft` and `skills_improvement.on_proposal`. Controls review and release. |

Units can use the [host operations](../../internal/goruntime/hostops/) `skill.record_outcome` and `skill.propose` to give the learning service explicit feedback or ask it to draft a skill.

**Scheduled turns** illustrate the split. The Harness starts a scheduled turn and identifies its owner. The Loop can use that person's existing memory. Background processing excludes scheduled prompts from user-memory extraction, skips learning skills from scheduled repetition and labels scheduled runs for evaluators.

[Feature definitions](../../internal/agentir/features.go) · [Step contracts](../../schemas/lifecycle-steps.schema.json) · [Scheduled-run tests](../../internal/goruntime/lifecycle_scheduled_test.go)

### Application providers

The Harness binds these 18 provider kinds to application code. For example, a token counter reports the size of the request. The Loop uses that count to decide whether another model call can proceed.

| Capability | Provider kinds | Effect |
| --- | --- | --- |
| Inference | `modelProvider`, `modelLifecycle` | Supply a model stream and prepare, inspect or revise model calls. |
| Request and budget controls | `tokenCounter`, `tokenObserver`, `toolSelector`, `requestTransform` | Count and report usage, select tools and shape a model request. The Loop enforces the limits. |
| Conversation and application data | `sessionStore`, `memoryStore`, `assetStore`, `customStore` | Supply history, memory entries, attachments and application data. |
| Recovery | `durabilityStore`, `durabilityCodec` | Retain and encode execution state that a later invocation can restore. |
| External capabilities | `credentialProvider`, `skillSource`, `sandboxProvider` | Resolve credentials, supply skills and execute isolated work. |
| Application operations | `httpRoute`, `resource`, `spanExporter` | Handle custom requests, manage shared dependencies and export completed spans. |

[Provider definitions](../../internal/agentir/bindings.go) · [Provider protocol](../../sdk/protocol/PROTOCOL.md#application-providers)

### Unit host operations

The [unit protocol](../../sdk/protocol/PROTOCOL.md#calls-back-into-harnest) names 40 calls that a unit can make back into the Harness. The shared [core dispatcher](../../internal/goruntime/hostops/dispatch.go) and [extended dispatcher](../../internal/goruntime/hostops/dispatch_ext.go) recognize these 36. Each call also depends on permissions, the active invocation and the configured callbacks.

| Harness capability | Routed operations |
| --- | --- |
| Tools and services | `tool.call`, `sandbox.run`, `mcp.call`, `credential.get`, `resource.get` |
| Public state | `state.get`, `state.set`, `state.update`, `state.delete` |
| Server-private state | `state.server_get`, `state.server_set`, `state.server_delete`, `state.server_snapshot` |
| Storage and memory | `storage.call`, `journal.get`, `journal.put`, `memory.search`, `memory.store` |
| Assets | `asset.get`, `asset.put`, `asset.stat`, `asset.delete`, `asset.url` |
| Background work | `task.create`, `task.run`, `task.defer`, `cron.create` |
| Interaction | `approval.request`, `client_tool.request`, `ui.emit` |
| Skills and learning | `skill.load`, `skill.record_outcome`, `skill.propose` |
| Decisions, model streams and lifecycle steps | `decision.evaluate`, `model.delta`, `step.run` |

**Four SDK calls lack a route in the shared dispatcher.** This affects [process](../../internal/goruntime/procunit/callbacks.go), [Python](../../internal/goruntime/pyunit/callbacks.go) and [WASI](../../internal/goruntime/wasm/host.go) workers that use it.

| Unrouted operations | Where related behavior is implemented |
| --- | --- |
| `skill.list`, `skill.load_resource` | The [Loop](../../internal/goruntime/loop/context.go) builds a skill index and its [built-in tools](../../internal/goruntime/loop/tools.go) can load a skill resource. |
| `mcp.read_resource`, `mcp.get_prompt` | The [Harness MCP client](../../internal/goruntime/mcp/capabilities.go) reads resources and renders prompts directly. |

The [Go](../../sdk/go/unit/ctx_ext.go), [Python](../../sdk/python/unit/__init__.py) and [TypeScript/Node](../../sdk/node/protocol.js) unit helpers expose all four unrouted calls. They also differ on two routed capabilities.

- Go and Node provide asset metadata, deletion and URL helpers. Python’s `AssetsProxy` exposes get and put.
- Go and Python offer inline approval requests when the host supports them. Node’s `requestApproval` returns a suspension for later resumption.

### Hook phases

The Harness registers and orders the callbacks. The Loop applies the results of the phases it reaches during execution. HTTP, authentication and feedback hooks can run outside an agent turn.

| Point of intervention | Phase names |
| --- | --- |
| Invocation | `before_invoke`, `after_invoke`, `on_event`, `on_error` |
| Model call | `before_model`, `after_model`, `on_model_error` |
| Tool call | `before_tool`, `after_tool`, `on_tool_error` |
| MCP request | `before_mcp`, `after_mcp`, `on_mcp_error` |
| Identity and scope | `authenticate`, `http_scope`, `http_agent_principal` |
| HTTP request | `before_http`, `after_http`, `on_http_error` |
| Session lifecycle | `before_create_session`, `before_list_sessions`, `session_created` |
| Feedback | `feedback_configure`, `feedback_before`, `feedback_after`, `feedback_on_error` |
| Evaluation | `online_eval` |

[Runtime phase definitions](../../internal/goruntime/contract/types.go) · [Loop hook handling](../../internal/goruntime/loop/hooks.go) · [Hook rewrites](../../internal/goruntime/contract/hook_rewrites.go) · [Pack hook validation](../../internal/governance/schema.go)

### Go resource factories

The [Go SDK registry](../../sdk/go/harnest/factory_phases.go) provides 12 factory phases. The application calls `RunFactoryPhase` or `RunAllFactoryPhases` to build and register typed resources. These phases are separate from the runtime hooks and the IR provider kinds above.

| Resource group | Factory phases |
| --- | --- |
| Storage and recovery | `session_store`, `asset_store`, `custom_store`, `memory_store`, `durability_store`, `durability_codec` |
| Credentials and capabilities | `credential_provider`, `skill_source`, `resource` |
| Serving and visibility | `http_routes`, `output_policy`, `telemetry_exporter` |

## Repository verification

SDK conformance checks cover both categories. The [SDK parity tests](../../cmd/harnest/sdk_parity_test.go) exercise compiled and embedded agents, provider callbacks, worker isolation and extension loading. The [schema checks](../../schemas/sdk_parity_test.go) and [wire contracts](../../contracts/wire/) cover shared definitions and protocol behavior. A passing suite does not establish end-to-end support for every [unit host operation](#unit-host-operations).

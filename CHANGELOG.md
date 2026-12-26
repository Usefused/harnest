# Changelog

## Unreleased

- **Breaking change. Choose the language once.** `harnest init --lang` sets the language of the project. Every `harnest add` command, `harnest extensions init` and Studio then write that language, whatever other files the project contains. `--lang` is an option of `harnest init` only. Files in other languages, including `.yaml` and `.wasm` units, still work when you write them by hand.
- Studio adds components by running `harnest add`, so it writes the same files in the project's language. The component list was empty before. Schedules offer the triggers of `harnest add cron`, and evaluations offer the metrics of `harnest add eval`.
- Studio can delete, restore and move complete skills, subagents and extensions. It checks for newer changes on disk first and never overwrites a file. Deleted parts stay in the project's `.harnest` folder and can be restored after a restart.
- Studio saves all files of a change or none, keeps file permissions, and shows syntax errors in Go, Python, YAML and JSON while you type.
- Studio stops a command together with the processes it started, runs one command per project at a time and ends one after 15 minutes. The preview waits up to 5 minutes for an answer and says when an agent needs sign-in.
- MCP connections in Studio keep the token you enter in a private file outside the project and pass it to the commands of that project. Before, Studio discarded it. Signing in to Fused works, with existing and new servers.
- Build with AI in Studio proposes file changes again. It reads the Harnest guides, asks for the source it needs, corrects a syntax error once and can install company resources or prepare an MCP connection. `builder` in `studio/studio.yaml` of a pack agent sets its model, endpoint, limits and CA certificates.
- Company resources in Studio support bundles, profiles and new agents from a template. `harnest-studio.lock` records the version and files of each installed resource, and Studio does not replace a file that you changed since. The agent builds without the company setup. An agent from a template is made from the pack like any other, so the original stays enforced, and a template can also be added to an existing agent.
- Studio edits workflows. **+ Workflow** makes the root agent the first step, and you then add subagents and joins, connect steps by dragging, and set routes. It changes only the graph in `agent.go`, `agent.py` or `agent.ts`. A graph that code computes stays in the source.
- A Go workflow can name a subagent from `subagents/` as a step, as Python and TypeScript workflows can: `Nodes: map[string]any{"refunds": "refunds"}`.
- In a workflow, the step with the workflow's name gets the instructions, tools, skills and connections of the project's folders. Before, Go and TypeScript agents lost the tools in `tools/` when they became a step in a project with subagents.
- A schedule can name a task that is written in Go or TypeScript. `harnest add cron NAME --dynamic --task TASK_ID` made such a project fail to load.
- `harnest add cron NAME --dynamic` also writes TypeScript and JavaScript handlers. In a Go project it explains that `--task` or `--agent-turn` is needed.
- `harnest add eval NAME --metric custom` now says to call the scorer from `Judge` in `lifecycle/evals_improvement`. The `customMetrics` entry it named before cannot load a scorer.
- Python and TypeScript models outside the OpenAI and OpenAI-compatible providers no longer inherit `OPENAI_MODEL`, `OPENAI_BASE_URL` or `OPENAI_API_KEY`. Set environment references explicitly if a custom provider uses them.
- Embedded Go, Python and TypeScript hosts can serve the agent API, attach a local workspace, open compiled projects and write text, JSON or NDJSON output. Python and TypeScript also support standalone tasks, inline callbacks, ordered factories and budgeted judges.
- All three SDKs now expose session leases, child-agent handles, named decisions, per-run token scopes, live interaction responders and online scoring and export. Unit callbacks preserve the originating turn and can read skill resources, MCP prompts and resources, and managed resource projections.
- Embedded hosts can replay evaluation sets with the CLI’s trajectory checks and project judge. All SDK roots can invoke governed ADK and LangGraph runners through a Python unit in a compiled bundle.
- `units sync` now emits Python model types alongside Go and TypeScript. Studio creates and recognizes projects in all three languages.
- Go, Python and TypeScript can register custom models, storage, lifecycle callbacks, token policies, credentials, skills, telemetry exporters, sandboxes, HTTP routes and managed resources through the same IR. Embedded memory and evaluation callbacks now receive their own results and the caller’s identity. Dynamic schedules preserve zero retries.
- `harnest extensions init` creates TypeScript extension packages in TypeScript projects. The compiler bundles their entrypoints, tools and lifecycle callbacks with the Node SDK.
- **Breaking change.** The Python SDK and Python units need Python 3.13 or newer. An older interpreter is refused with a message that names its version. If `python3` on the `PATH` is older, Harnest uses `python3.14` or `python3.13` when one is installed.
- **Breaking change.** `lifecycle/` is the only folder for hooks. `hooks/` is no longer read, and `harnest add hook` is removed. A project with hook files in `hooks/` stops compiling with a message; run `harnest upgrade` to move them.
- Go, Python, TypeScript and JavaScript hooks can be mixed in `lifecycle/`, whatever language the root agent uses. Before, a Python hook in a Go project was skipped without a warning, and a Go hook broke Python and TypeScript agents.
- `harnest add lifecycle` follows the project's language. The Go template no longer registers an empty `AfterAgent` hook, which stopped answers from streaming.
- `harnest upgrade` updates the project layout without a pack.
- **An agent can be a pack.** `harnest init NAME --pack` writes `pack: true` in `config.yaml`. The agent runs and tests like any other, but `harnest compile NAME --output ./dist/acme` creates a company CLI instead of a runnable agent. Teams run `acme init sales` to make their own agent. The original's instructions, tools, skills and hooks stay inside the CLI and are applied on every build. A team needs Go only if it writes Go code itself. A team can add tools, skills, subagents, MCP servers, tasks, cron jobs and settings that the original leaves empty. A build that changes the original, or adds lifecycle hooks or extensions, stops and lists every conflict. `acme show` prints the complete agent, and `acme upgrade` moves an agent to a new version of the original. Use `--base-binary` to build the CLI for another platform.
- **Breaking change.** "Pack" now has one meaning: an agent that other agents are made from. The `harnest pack` commands, `pack.go` with its Go package `sdk/go/pack`, and the `--pack` option of `compile`, `test`, `run`, `serve`, `upgrade` and `skills` are removed. So are `init --option`, `init --dry-run` and `studio --option`, which only served them. To give teams shared files, rules or tools, put them in an agent created with `harnest init --pack`. Rules that a build read from `pack.yaml` become lifecycle hooks or settings of that agent.
- **ADK and LangGraph apps get the whole original.** `govern(app, pack="acme")` in Python takes the name or path of your company CLI. The app gets the original's instructions, tools, subagents and skills, and its rules and hooks also check the app's own tools and models. Nothing is copied into the app, which keeps its runner, model and tools. An app with a tool of the same name as one in the pack does not start and lists the names. The packages that the original's Python tools need are checked at the start.
- **Rules in `config.yaml`.** `spec.rules` blocks tools, allows only listed tools or models, asks a person before a tool runs, and limits the tokens of a run. Every agent can have rules. Those of a pack apply to all agents and apps that use it, and no hook can allow what they block.
- **Breaking change.** `pack.yaml` folders and `pack.py` are removed. Create the agent with `harnest init --pack`, move `governance.tools` and `governance.models` to `spec.rules`, the hooks to `lifecycle/`, and auth, telemetry and permissions to the agent's own settings. Then replace `pack="./acme-rules"` with `pack="acme"`. `expose_pack_tools` and `binary` of `govern` are gone.
- **Breaking change.** `pack` in the `Runtime` of Python and TypeScript, and `Options.Packs` in Go, no longer apply to Harnest agents that live in your program. Create such an agent with `acme init`, compile it and open the folder with `Runtime.from_bundle`, `Runtime.fromBundle` or `embedded.StartBundle`. TypeScript and JavaScript ignore the old option, so remove it.
- Fixed rules in LangGraph apps. `invoke`, `stream` and `batch` ran without them, and only the asynchronous methods were checked. Models and tools that a node function creates itself are now checked too.
- **`acme studio` opens your company's Studio.** Put screens, themes, and files that teams can add to their agents in the `studio/` folder of a pack agent, and describe them in `studio/studio.yaml`. `harnest compile` checks them, stops if a template or resource conflicts with the original, and puts them in the company CLI, so teams need no option and no extra folder. Try them first with `harnest studio` in the agent's folder; add `--trust-ui` if they use JavaScript, stylesheets or AI builder settings.
- **Breaking change.** `harnest studio --pack` and `--trust-ui-pack` are removed. Move the content under `studio:` in `pack.yaml` to `studio/studio.yaml` in an agent created with `harnest init --pack`.
- Fixed company screens in Studio. Pages can use the styles and scripts written in them, which Studio's own security policy blocked, but still have no network access. `replaces` now replaces the built-in screen instead of adding a second one, the company's theme and layout are used from the start, and stylesheets need trust like JavaScript does.
- `harnest upgrade` says when a project is already up to date.
- Agents can turn workflows they keep repeating into skills. `harnest init` writes `lifecycle/models` and `lifecycle/skills_improvement` in Go by default, or in Python or TypeScript with `--lang`. They stay idle until `SMALL_MODEL` and `DECISION_MODEL` are set. Each step (`Capture`, `Decide`, `Draft`, `OnProposal`) can be replaced by your own function in any language, and your function can still call Harnest's version. `Capture` can record your own `Facts` about a run, so `Decide` can create a skill for any reason and not only because runs repeat. `harnest add lifecycle skills_improvement` adds it to an existing project.
- **Breaking change.** `spec.learning` in `config.yaml` and Go's `RegisterSkillLearning` are replaced by `lifecycle/skills_improvement`. `harnest upgrade` moves the setting. `Scope` says who shares learned skills: `agent`, the default, gives them to everyone who uses the agent, and `user` keeps the runs, drafts and skills of each signed-in user separate. The team and organization scopes are gone, and `harnest upgrade` gives their projects separate skills for each user. Before, a skill approved for one user was also given to others. `harnest skills learning` no longer takes `--scope`, `--subject`, `--min-runs` or `--evaluation`, and needs `--agent` only when the store holds several agents, and `--user` only when several users have the same version.
- **Generated skills are stored in your own database and withheld until you release them.** Set `spec.storage.skills` to `sqlite`, `postgres` or `redis`; without it, skills use the database of `spec.storage.sessions`. Each skill is a row in `harnest_learned_skills` with a `withheld` flag, and a `user_id` when it belongs to one user. While it is set, neither the agent nor any subagent is offered the skill or can load it by name. Clear the flag in the database, or run `harnest skills learning approve`; it takes effect on the next turn, and setting it again withdraws the skill. To release skills without a person, set `OnProposal` to `harnest.ReleaseSkill`, or call it from your own function when your rule allows it. The old `automatic` approval and `evaluation` setting are gone; `harnest upgrade` keeps such a project's drafts withheld and says so.
- `harnest skills learning` opens the database that the project configures. `--project` replaces `--store`.
- A scheduled prompt is not taken for the user's words: nothing from one is passed to `Save`, and it does not count as a turn. Lifecycle steps see such a prompt with the role `schedule`. Online evals still score scheduled runs, and `scheduled` in `Select`, `Judge`, `OnResult`, the stored score and the export tells them apart.
- Learning now ignores runs that a schedule started and runs with a failed tool, honors `record_outcome(false)`, counts the whole run, and includes MCP tools.
- Session messages carry the `run_id` that added them.
- Hooks in the same phase now build on each other. Before, every hook received the original answer, tool result or input and the last one won, so a hook that removed private data was undone by a later hook.
- A Python agent without tools, such as a new `harnest init --lang py` project, now compiles.
- Compaction also follows a token policy's `contextWindow` and reserved output, so a summary is ready before the policy shortens or stops a long conversation.
- Closed the remaining Harnest Loop parity gaps with the legacy Python stack: calibrated predicate probabilities and choice/score probability distributions on typed decisions; named decision bindings with provenance, `on_error` fallbacks and batch answers; LLM rubric judges, configured judge factories and choice/level/predicate scoring builders; `EvaluationDecision` versioned assignments, a SQL-backed deferred lease queue, and MCP observation registry resolution; tiered durability record stores (memory and SQLite), the full `CheckpointStore` protocol and durable run-result checkpoints; `TokenPolicy` model-call/context-window/reserve-output controls with custom token counters and observers; memory cleanup APIs and session leases with server-state/application-data mutations; typed feedback reasons/events/deliveries and inbox cohort totals; and Go SDK dispatch for the twelve non-framework lifecycle factory phases.
- Extended the agent IR `tokenPolicySpec` (`agent-ir.schema.json`, `app-describe.schema.json`, `agentir.TokenPolicySpec`) with the new loop token controls (`maxModelCalls`, `contextWindow`, `reserveOutputTokens`, `outputTokenParameter`, `enabled`, `observe`, `enforce`), validated them, lowered them into `contract.TokenPolicy`, merged them in governance token-policy floors, and emitted them from the Go SDK's IR.
- Tool-only graphs can create, run and schedule tasks without a model. Deleting the graph session removes its private jobs.
- `ctx.tasks.create` and Go’s `Ctx.TaskCreate` bind reusable tasks without executing them. Call `handle.run()` or `handle.Run(ctx)` for an immediate result, or pass the handle to cron. Durable handles recover unfinished runs with a stable invocation ID.
- Custom tools can use `ctx.cron.create` or Go’s `Ctx.CronCreate` with a task ID, registered task object or worker-local function. Registered tasks need no extra cron declaration. Inline callbacks expire with the worker.
- Loop agents can schedule approved tasks and future turns in their own session when builders opt in per target. Dynamic schedule edits now persist across restarts when durability storage is configured.
- Python workers now keep the CLI’s selected virtualenv when starting inside a compiled agent directory.
- Built-in `load_skill` and `load_skill_resource` now run tool hooks. Go `AfterTool` receives the executed arguments and result, so policies can unlock tools on the next model step.
- Native chat now checks every pack's allowlist and publishes only the final governed answer.
- Concurrent turns preserve each other's messages and respect session deletion. Deleting a session removes owned uploads across restarts and reports cleanup failures for retry.
- Token limits now include earlier steps and resumed usage. Warnings report actual overages, and history cleanup and trimming keep tool calls and results together.
- Playground flags interrupted response streams as incomplete.

- Switching Playground sessions during reload recovery now clears unsent attachments. The file removal button scales with the browser's font size.
- Fixed file attachments in native chat, streaming, Live and AG-UI. The Playground now accepts multiple files and file-only messages. Uploads preserve filenames, and tools can read files only within the owning user and session.
- Native chat agents can analyze images and PDFs together. For other files, such as CSVs, the model gets the name and an ID that your own tools can open. Attachment bytes stay out of chat history, traces, approval checkpoints and later turns.
- Fixed a sidecar bug that let requests proceed without governance after a pack failed to load or compose. Requests now keep reporting the error until the packs are corrected.
- `harnest extensions init` in a Python project now creates `extension.py` and a matching manifest. The CLI shows how to install the Python SDK and test or install the extension.
- Added public `harnest.dev/harnest/embedded` Go package (with `Options.Packs` non-relaxable governance support) and stateless `goappbridge.BuildInProcessApp` helper so Go hosts can embed Harnest Loop applications directly in-process with isolated per-instance registries, zero subprocesses, and zero TCP ports.
- Added Python `pack.py` (`GovernancePack` and checks of the required `packages:`) and one `harnest.Runtime(...)` / `harnest.govern(...)` API for the Loop, ADK and LangGraph.
- Fixed standalone Go executable compilation (`harnest compile --format executable`) to stage `//go:embed` companion files inside Go agent packages, link dynamic `SkillSource` and `SandboxProvider` features into slim native binaries, and sanitize continuation identifiers to URL-safe `[A-Za-z0-9_-]` tokens.
- Merged Harnest Loop and Go-owned Harnest Studio directly into `harnest` as a single lightweight Go binary with no `harnest-python` runtime or download fallback. Preserved the legacy Python/ADK/LangGraph stack on the `harnest-python` branch. Polyglot unit SDKs (`sdk/go`, `sdk/node`, and stdlib-only `sdk/python/unit`) remain supported.
- `harnest sdk install python` installs the bundled `harnest` and `unit` packages offline. Existing ADK and LangGraph applications keep their own framework dependencies and runners.
- Added a Go-native Harnest runtime (`internal/goruntime`) and canonical `agent-ir.json` (`harnest.dev/ir/v1` + `schemas/agent-ir.schema.json`) so agents omitting `spec.framework` (or setting `spec.framework.name: "harnest"`) execute on Harnest's native event-sourced loop, DAG graph runner, streaming LLM clients (OpenAI Responses/Chat Completions, Anthropic Messages, Gemini), MCP client (`streamable_http`/`sse`/`stdio`), progressive skills, Memory/Postgres/Redis session stores, and HTTP/SSE server with no default CPython dependency.
- Native executables now link the model protocols, stores, worker engines and optional server features selected by the compiled agent. The build report lists capabilities and byte counts.
- Declarative agents compile from `config.yaml` and `instructions.md`. Python agents and units use the host interpreter.
- Added pure-Go `wazero` WebAssembly tool execution (`internal/goruntime/wasm`) supporting WASI stdin/stdout and `harnest.host_call` callbacks, plus the stdlib-only `sdk/python/unit` worker and `internal/goruntime/pyunit` supervisor.
- Added `SidecarProtocol v1` for embedded Python and Node runtimes and in-app governance for ADK and LangGraph.
- Memory search returns entries saved before a restart together with new ones. Replaced and deleted entries stay consistent for units and long-term memory.
- `RegisterServerConfig` and other runtime settings in `lifecycle/` now take effect in projects without `agent.go`. A setting that the CLI does not know fails the build.
- Python and TypeScript agents keep the MCP servers they name in `mcp_servers` and `mcpServers`.
- Every new agent can now summarise long conversations, score finished runs and draft skills from repeated workflows, and has hooks for your own memory. `harnest init` writes these features as short files in `lifecycle/`: delete a file to turn its feature off, or put your own function in place of any step. `harnest add lifecycle memory` brings a default file back.
- **Connect your own memory.** Harnest stores none itself. In `lifecycle/memory`, `Capture` says in your words what a memory is, `Save` receives what the small model found, and what `Load` returns, as text or JSON, is added next to the user's message. Use both or only one: `Load` alone needs no model. Without either, memory stays idle, and the startup output says so. A project that saves without saying what a memory is does not compile. To choose what is saved, wrap `ExtractMemory` in your own `Extract`.
- **Ask the decision model from your own code.** `harnest.Decide` in Go, and `decide` in Python and TypeScript, answer yes/no, multiple-choice and score questions in one call, from any hook or tool. They need only the decision model, not evaluations or any other feature. For example, let it choose which details your memory saves; `lifecycle/_README.md` in a new project shows how.
- **One evaluator for live answers and tests.** `Judge` in `lifecycle/evals_improvement` scores finished runs in the background, without delaying the answer, and every case of `harnest test --evals`. Use Harnest's evaluator with a decision model, or call your own package in Go, Python or TypeScript. `Units: {"judge": "name"}` in Go, or a hook's name in Python and TypeScript, gives the step to a program in any other language through `spec.units`. Test cases also pass the expected answer. A score below `PassScore` (0.5 by default) fails the case, and the command prints the reason.
- Online scoring has a daily limit. `DailyLimit` (`daily_limit` in Python, `dailyLimit` in TypeScript) caps evaluator calls per agent and UTC day, across every server that shares the database. New projects start at 1000; without the setting there is no limit. Runs beyond it are stored without scores. Test cases do not count.
- A selected run whose scoring fails is stored with a status (`error`, `timeout` or `budget`) and a short reason that never quotes the conversation. A later success replaces it, and a retry after a failed export no longer pays for a second verdict.
- Each score is stored and exported with the version of its evaluator and the pass mark. Set `Version` for your own evaluator; otherwise it changes with the question, the decision model and Harnest's instructions. The Playground shows versions, pass marks and reasons.
- `spec.storage.evals` accepts `kind: postgres`. Compiled agents include the driver; the standard `harnest serve` does not, as with conversations and learned skills.
- `harnest test --evals` no longer reports results for packages it cannot run. A judge or runner named by `entrypoint` in `config.yaml` was skipped or replaced by a word comparison, and the command still passed. It now stops and says where to call the package.
- Runs of `harnest test --evals` no longer reach the project's scores, memory or learned skills.
- A lifecycle step can name a hook in a TypeScript file or a `spec.units` program. Before, the compiler rejected the name before it had built those units.
- Connect a small model with `SMALL_MODEL` and a decision model with `DECISION_MODEL`, each with its own address, key and certificates. A feature without its model stays idle, and `harnest serve` says so at startup. The agent's own model and key are never used for this work, and Harnest never guesses an address for a model without one.
- **Changed default.** `harnest init` writes Go files into `lifecycle/` and a `go.mod`, so a new project needs Go to compile. Use `--lang py` or `--lang ts` for another language, or `--minimal` for a project without code. Existing projects do not change.
- Go, Python and TypeScript projects describe these features in the same IR (`runtime.features` and `runtime.modelRoles`). A replaced step can call Harnest's version through the new `step.run` host operation.
- New projects keep evaluation scores and learned skills in SQLite, so both survive a restart. `harnest init` also writes a `.gitignore` that keeps `.harnest/`, with its local data, out of version control.
- Scores in `spec.storage.evals` with `kind: sqlite` survive a restart of `harnest serve` and of compiled agents. Before, they were written to a temporary copy of the project. `harnest serve` stores them in the project's `.harnest/`, compiled agents in the directory they run in.
- A Python project with files in `tools/` accepts helper functions of any name in `lifecycle/*.py`.
- The memory hooks run only for callers that sign in with an identity of their own. With a shared token or an open server, nothing about its users is saved or loaded.
- **Changed paths.** Every SQLite file and uploaded file whose path is relative now goes into the project's folder. Before, some went to the folder in which you ran `harnest serve`. If you serve a project from another folder, move its `.harnest/` files into the project to keep them.
- Tables of learned skills from earlier builds get the column for the skill's owner by themselves, also when several servers start together. Skills keep their state.
- Learned skills in PostgreSQL reuse their connections, so looking them up no longer opens a new one on every turn.
- The text of a scheduled prompt no longer reaches the small model that looks for things to remember.
- A slow skill draft no longer delays memory, summaries or scores. Time that a background job spends waiting does not count towards its limit.
- An agent whose `history` hides earlier turns no longer pays for summaries that it cannot use.
- Certificate files of a model are found in the project's folder, wherever you run the command.
- Checkpoints: parallel writers of one run no longer overwrite each other. Before, writes that were reported as saved could be lost, and two servers could both believe that they had ended a run.
- TypeScript agents get the tools in `tools/`, as Go and Python agents do.
- `harnest add lifecycle` creates a missing `.gitignore` for `.harnest/`, or says what to add to the one you have. It also points out a missing `storage.evals`.
- Harnest says when an exporter in `config.yaml` names a package that it cannot load: scores of live runs are not sent, and test results without `options.url` or `options.path` go to a file.
- The daily evaluator count keeps only the last two days.
- `harnest serve` says when it finishes background work before stopping. Press Ctrl+C again to stop at once.
- Reloading notices an edit of the same length made within one tick of the file system's clock.
- The TypeScript SDK's types compile without the `esnext.disposable` library.

## [0.5.1](https://github.com/Usefused/harnest/compare/v0.5.0...v0.5.1) (2026-12-18)

- A `durable.Agent` response keeps running when its streaming client disconnects. Reconnect with `GET /responses/{id}/events`, or stop it with the new `POST /responses/{id}/cancel?sessionId=`, which also stops waiting responses and works through any server. Plain agents, AG-UI and WebSockets behave as before.
- Durable responses that are still running when a server shuts down are handed over, so another server or the restarted one continues them at once.
- Added `harnest.store.SQLiteStore`, one file for the conversations and durable work of a single server. Harnest now warns at startup when durable work is stored but conversations are only in memory, because such runs cannot continue after a restart.
- `GET /responses/{id}` no longer returns 404 while a waiting response wakes up, and reports `cancelled` instead of `failed` after a restart.
- On ADK, the answer of a recovered graph no longer contains the values of earlier steps.
- On ADK, the first model call no longer blocks other requests while LiteLLM is imported.
- Fixed three human-in-the-loop approval and durability issues across ADK and LangGraph: a durable agent inside a plain graph now surfaces approvals and client tools cleanly instead of hanging, WebSocket `/live` now routes and resumes durable (`dur_*`) approvals and client tools, and expired approvals or client tools on plain agents now close `requires_action` responses to terminal `denied` / `failed` states.

### Features

* **durability:** keep runs going without their client and add SQLiteStore ([93aba89](https://github.com/Usefused/harnest/commit/93aba89c563d08dff292fa82c0f47b2cc607dedc))


### Fixes

* **runtime:** fix durable approvals, live WS resume, and CI packaging checks ([bef4b36](https://github.com/Usefused/harnest/commit/bef4b36b3670486a295b65b9bb072f24d77af703))
* **runtime:** keep pruned embedded executables free of upgrade and learning imports ([4d02f1b](https://github.com/Usefused/harnest/commit/4d02f1b3701b470139fe236accd0ffc44c89393a))

## [0.5.0](https://github.com/Usefused/harnest/compare/v0.4.0...v0.5.0) (2026-12-18)

- A `File` field accepts any format, such as CSV, Word, or MP3, inline and uploaded. The model reads PDFs and images; for other formats it gets a note with the `asset_id`, and an authored tool reads the file with `context.assets.get(asset_id)`. Before, unknown types were refused, and a generic file failed the request on ADK. WAV and MP4 in a `File` field no longer go to the model: use `Audio` or `Video`.
- `Audio` accepts MP3, M4A, and WebM, and `Video` accepts WebM. A field with a duration limit still refuses MP3 and WebM, whose length cannot be established.
- `application/octet-stream` uploads are named by their content if Harnest knows the format. Downloads of other formats carry `Content-Disposition: attachment`.
- A file uploaded to `/sessions/{id}/assets` and used in a field without `Stored` is shown to the model once, like a file inside the message. Before, ADK sent it with every later model call. Add `Stored()` to let the model open it again.
- `FileConstraints(max_pages=...)` works. Harnest now counts PDF pages; before, this limit refused every PDF. Uploads of a PDF return `pageCount`. A PDF whose pages cannot be counted, such as some encrypted files, is refused only when the limit is set.
- **Breaking change.** Removed the built-in channels subsystem (`harnest channels`, `harnest add channel`, `harnest.channels`, and Studio channel scaffolding) and the built-in manifest-driven provisioner (`harnest provision`, `harnest.provisioner*`, `provisioner.schema.json`, and Studio's deployment panel/routes). The Go `engine.Deployer` interface remains available for programmatic embedders.
- Modularized the framework-neutral HTTP runtime into lazy-loaded route modules under `harnest._http`.
- **Breaking change.** Optional HTTP transports `a2a` (including `/.well-known/agent-card.json`) and `agui` now default to `false` alongside `live` in `ServerConfig`, `server.yaml`, `create_neutral_app`, `create_neutral_router`, and `create_fastapi_app`; enable them explicitly via `server.a2a: true` / `server.agui: true` or keyword arguments. The Playground UI now defaults to `false` in compiled production artifacts and `ServerConfig`, while local `harnest serve` enables it by default unless explicitly configured in `config.yaml`/`server.yaml` or overridden with `--playground`/`--no-playground`.
- **Breaking change.** All frameworks and modes (including advanced ADK applications) now serve on Harnest's modular framework-neutral HTTP server by default (`frameworkServer: false` / `framework_server=False`). Opt in to a framework's native HTTP server explicitly via `server.frameworkServer: true` or `create_fastapi_app(..., framework_server=True)`.
- Decoupled runtime startup from the compiler and deferred optional subsystem imports across `harnest.runtime`, `harnest.application`, `harnest.storage_registry`, `harnest.runtime_invocation`, `harnest.lifecycle_runtime`, `harnest.runtime_content`, `harnest._http`, and the ADK and LangGraph runtime drivers, cutting cold runtime import from 156 to 38 `harnest.*` modules.
- Moved `asyncpg`, `redis`, `croniter`, `a2a-sdk`, and `opentelemetry-*` out of unconditional base runtime dependencies into explicit optional extras (`postgres`, `redis`, `cron`, `a2a`, `telemetry`) auto-selected by `harnest env sync` based on project usage, with zero-overhead no-op stubs and bring-your-own OpenTelemetry provider support when `harnest[telemetry]` is not installed.
- Slimmed the runtime driver pipeline to pay-for-what-you-use wrapping: stateless text-only agents no longer auto-attach `MemoryAssetStore`, `StorageRuntimeDriver`, `ContentRuntimeDriver`, `DynamicAgentPluginRuntimeDriver`, or `RunOwnershipRuntimeDriver`, while HTTP `/sessions/{id}/assets` routes remain lazily available on demand.
- Generalized embedded executable pruning using a full capability map in `harnest-build-report.json`, stripping CLI/dev modules (`upgrade*`, `testing*`, `studio_*`, `_studio/`), unused optional subsystems (online evaluations, compiled units and `_unit_sdk/{go,node}`, feedback, skill learning, A2A, AG-UI, live WS, Playground), and bidirectional server surfaces: `frameworkServer: true` runs only the framework's native server without bundling or mounting Harnest's neutral HTTP server (`_http/`, `neutral_runtime.py`), while default `frameworkServer: false` builds omit framework-specific native server wrappers (`frameworks/*/server.py`).
- Enabled platform native TLS certificates (`UV_SYSTEM_CERTS=true`) by default on macOS alongside Windows, made `harnest runtime build` and `harnest compile --format executable` check cached managed Pythons (`uv` cache and `~/.harnest/python`) offline-first before downloading, and added `--python-root`, `--python-archive`, `--python-mirror` (`HARNEST_PYTHON_*` env vars), and `pack.yaml` `python_mirror` support for restricted corporate networks.

- A model sees a `Stored` file once instead of with every later model call, which saves its tokens. Agents with `Stored` fields get a `view_stored_file` tool to open a file again. Set `Stored(show="always")` for the earlier behavior.
- `Stored` media works with every asset store, including `MemoryAssetStore`. A store with `signed_url` still gives the model a link. Any other store sends the file itself, up to 3 MB for images and 20 MB for other files. A larger or expired file becomes a short note for the model instead of failing the request.
- Fixed managed LangGraph agents without MCP tools, whose model never received images or other files from users or tools, stored or not. Files are also no longer sent twice, and reasoning blocks in model answers are kept. Files in a named store stay available on later messages, and a file uploaded to `/sessions/{id}/assets` also reaches the model when its input field has no `Stored`.
- Fixed ADK agents that lost all but one file when several tools returned files in the same turn.
- After a person denies an approval, the model is now told and the run continues, so the agent can answer the user. Set `on_deny="end_run"` on `require_human_approval` or `request_human_approval`, `.EndRunOnDeny()` in Go, or `onDeny: "end_run"` in JavaScript and TypeScript to end the run with status `denied` as before. Code that calls a denied tool still receives `ApprovalDenied`.
- `harnest compile` now includes OpenAPI documents that an agent keeps in its `mcp/` folder, so `MCPClient.from_openapi` also works on the server.
- Graphs behave the same on ADK and LangGraph in three more cases: a `Join` on LangGraph passes the output of every branch keyed by node name instead of one branch's output, nodes after a first agent node now run on ADK instead of the graph ending silently, and a later message replaces a `RemoteAgent` node's answer on ADK.
- `ADKStore` now starts and serves requests in advanced mode, with and without run recovery.
- Sessions with their own Agent Plugins can be created while the Playground is on.
- Skill learning on a plain `Agent` keeps drafts in the configured durability store instead of in memory.
- `Judge` leaves room for every answer when a decision asks many questions and `max_tokens` is not set. Scores still default to 64 tokens.
- `harnest run AGENT_DIR MESSAGE` no longer waits for a pipe on stdin, as in CI jobs and cron. A regular file on stdin is still rejected.
- `harnest upgrade` shows the pack migration warning only for agents that still need it, and the missing session store error names `@lifecycle.storage.sessions`.
- Fixed `async def` tool lifecycle hooks around synchronous tools: `before` and `after` hooks no longer fail the call, and `on_error` hooks no longer get skipped silently, in ADK and LangGraph agents, graph nodes, and calls from compiled units.
- Fixed SSE streaming of `durable.Agent` runs that suspend on `@client_tool` or `@require_human_approval` so durable action boundaries emit `client_tool.requested` / `approval.requested` and `response.completed` cleanly instead of failing with an `AttributeError`.
- `create_fastapi_app` now inherits compiled `server.yaml` HTTP, limit, and transport defaults when arguments are omitted while preserving explicit overrides and ignoring unresolved listener-only environment variables.
- Fixed release changelog finalization and verification for restarted release lines (`0.3.1+`) so older archived version headings no longer block releases, and attached the built runtime wheel to GitHub Releases and `checksums.txt`.
- Exported `harnest.auth.active_principal()` (verified identity and claims without raw credentials) and `harnest.skills.rank_skill_descriptors()` for custom `SkillSource` implementations.
- Extended `@lifecycle.model.before`, `ModelCallRequest`, and `ModelLifecycleContext` with per-call tool visibility filtering (with defense-in-depth tool-execution blocking), model overrides (`str`, `ModelConnector`, or framework models across ADK and LangGraph), per-call system directives, and verified `claims`, `metadata`, `state`, and `server_state`.
- Added built-in sliding idle TTLs with background reaping, datastore-level hidden session filtering (`GET /sessions`), client-unwritable/hidden `server_state` (with `context.session` server helpers and store-level protected state keys), and `@lifecycle.session.before_create` / `@lifecycle.session.before_list` policy hooks across `MemoryStore`, `PostgresStore` (schema v7), and `RedisStore`.
- Added private non-model-visible `kind: "hook"` compiled units (`unit.Hook` in the Go SDK, `hooks/` and `hooks/*.unit` support) and the public `harnest.units` sidecar client (`invoke_hook`, `ainvoke_hook`, `unit_binary`, `registered_hooks`).
- Added `--lang go|ts|js` scaffolding to `harnest add tool|task|cron`, generating compiled-unit starter files and first-use `go.mod`, `package.json`, and `tsconfig.json` manifests.
- Added offline compilation support via `harnest.runtime.is_compiling()`, `harnest.model.DeferredModel` (with eager and `lazy=True` runtime resolution), and `LiteLLMModel.from_openai_environment(..., defer_on_compile=True)`.
- Added TLS/mTLS configuration (`tls` in `server.yaml` and `--ssl-*` flags), `--watch-stdin` / `HARNEST_WATCH_STDIN=1` (or `true`) parent-exit watchdogs on both `harnest.runtime serve` and `cmd/harnest-agent`, `--prune headless` on `harnest runtime build`, and `--no-studio` on `scripts/build_runtime_wheel.py`.
- Attached typed `AppRuntime` inspection handles on `app.state.harnest` and added `harnest.testing.inspect_app`, `override_model`, `replace_model`, `SmokeClient` `.app`/`.client`/`.runtime` properties, and the `runtime` pytest fixture.
- Stopped plain agents sharing a `@lifecycle.storage.sessions` / `@lifecycle.storage.durability` pool from eagerly starting background `durability.purge` workers when no durable work is declared, and removed default `@lifecycle.storage.durability` decorators from the Studio assistant, pack templates, and non-durable examples.

- Corrected CLI help and generated project guides for local queues, optional recovery and online evaluation.
- ADK now resumes durable Go and Python tools after approval and returns their output instead of marking the response complete with an empty result.
- Managed ADK client calls wait for sibling server tools before suspending the authenticated request. Cancelling a parked stream releases its credential bindings.
- SubAgent tools and credential providers now see the child's private session while retaining the caller's identity.
- Deleting a session now cancels unanswered client calls and clears pending responses even when a different replica handles deletion through PostgreSQL or Redis. The deleting replica also clears cached continuation results. Combined and separate stores revoke standalone durable tools and their signals across restarts and clear run history, checkpoints, waits and replay data. Combined stores also clear A2A tasks.

- Self-contained agent executables omit the online evaluation worker, capture driver and review API when no response or tool policy has a positive sample rate. Agents using a shared runtime also skip loading those modules unless enabled.

- LangGraph agents with a native checkpointer now receive a thread ID on their first request even when MCP tool discovery delays graph construction.

- **Breaking change.** Use `@durable.tool`, `@durable.task` and `@durable.cron` from `harnest.durable` instead of `durable=True`. Use `durable.Agent` or `durable.Graph` at any depth. Nested declarations recover independently without checkpointing a plain parent or sibling. Runtime SubAgents can resume from saved configuration without a module-level agent definition. Ordinary queued work stays local. The optional `@lifecycle.storage.durability` factory selects storage only. Durable work uses the same replay and scheduling logic on every store. The default memory store loses state on restart. Remove `scope` and any `spec.durability` YAML, and move run options to each durable declaration.

- Expiring records now notify cleanup independently of run recovery. In-memory stores sleep until the next expiry, and shared stores also check for missed writes once a minute. Empty cleanup passes no longer log `durability.purge`.

## [0.4.0](https://github.com/Usefused/harnest/compare/v0.3.1...v0.4.0) (2026-12-17)


### ⚠ BREAKING CHANGES

* opt into durability per declaration and recover nested runs independently

### Features

* opt into durability per declaration and recover nested runs independently ([eaaf4f5](https://github.com/Usefused/harnest/commit/eaaf4f54f79ec3167b9268032d9537396efe68e9))


### Fixes

* recover approved tools and revoke parked sessions across replicas ([001270d](https://github.com/Usefused/harnest/commit/001270d0c5f6f9b62a65f2ded409ac706c3b15f3))

## [0.3.1](https://github.com/Usefused/harnest/compare/3c8320e813553329c65686d78af49f84d43581de...v0.3.1) (2026-12-16)

- Restart the development release line at 0.3.1. This release includes the work previously numbered through 2.9.0. Reinstall the CLI and managed runtime together. On Windows, uninstall an MSI with a higher version first. Check custom pack and extension requirements before upgrading.
- Console logging follows the active error stream when a temporary capture stream closes.
- **Breaking change** — Offline evaluation sets and criteria now live in `tests/evals/`. Run `harnest upgrade AGENT_DIR` to preview the move from `evals/`, then add `--apply` to back up and move the directory.
- Local tasks, timers, feedback deliveries and response streams now wake on internal notifications. Idle workers check storage less often and still recover missed or remote writes. Empty polls no longer log committed `durability.claim` events.
- **Breaking change** — Move evaluation APIs to `harnest.evals`. Run `harnest upgrade` to convert older evaluation imports and lifecycle hooks. Decorate functions anywhere under `lifecycle/` with `@evals.online` or `@evals.on_tool_call`. Return `evals.evaluate(...)`, `evals.defer(...)`, `evals.capture(...)` or `None` to skip.
- The serving worker queues a compact snapshot for each selected response or tool call. A separate process builds the evaluation event and runs admission, capture, scoring and storage. Policies can select managed MCP calls using a live registry, retain approved references in a named custom store and defer work for leased processing in SQLite or PostgreSQL. Bounded queues can drop observations under overload.

### ⚠ BREAKING CHANGES

* **evals:** use harnest.evals and tests/evals/. Run harnest upgrade to migrate existing agents.

### Features

* **evals:** unify evaluation APIs and wake workers on committed events ([854595f](https://github.com/Usefused/harnest/commit/854595f1dc5a1a66fb7f7e44bde1122d69db3769))
* restart Harnest development releases at 0.3.1 ([8e20ae7](https://github.com/Usefused/harnest/commit/8e20ae7aeb922bcdc5f23535a7be796904231606))


### Fixes

* **studio:** align bundled and example pack compatibility with Harnest 0.3.1 ([3a16bae](https://github.com/Usefused/harnest/commit/3a16bae0a736f1fb41185992030d184eca0ebe15))

## [2.9.0](https://github.com/Usefused/harnest/compare/v2.8.0...v2.9.0) (2026-12-15)

- Add agent frameworks from your own package. Register a `FrameworkAdapter` through the `harnest.frameworks` entry point, ship its `framework.json`, and select it in `config.yaml` with `spec.framework.name` and `spec.framework.package`. The CLI installs the package in the agent environment and pins the framework in `harnest.lock`. ADK and LangGraph now register the same way. Harnest warns and skips plugins that fail discovery or loading during shared runtime checks. Selecting a broken plugin still reports the cause. Harnest rejects an adapter that is missing required hooks or the hooks for a capability it declares, naming the hooks. Plugin authors can run the same checks with `harnest.testing.assert_framework_adapter`. `harnest init --framework NAME --framework-package REQUIREMENT` installs a plugin and writes its starter files, and `harnest add` and `harnest doctor` use the capabilities and modules `harnest env sync` records in `harnest.lock`.
- Fixed `harnest test` rejecting compiled tools and generated `.unit` files. The read-only `tools` fixture now exposes the loaded agent's local Python and compiled tools together.

### Features

* **frameworks:** support third-party adapters across the CLI and runtime ([0b3fe62](https://github.com/Usefused/harnest/commit/0b3fe625b76f68206c35e644524ebb2155b7755a))


### Fixes

* **testing:** reuse loaded Python and compiled tools in agent tests ([bf5eebd](https://github.com/Usefused/harnest/commit/bf5eebd3cde93bc2c131e630e86d733fce06088c))

## [2.8.0](https://github.com/Usefused/harnest/compare/v2.7.0...v2.8.0) (2026-12-14)

- Define a judge once with a Python rule, service, LLM rubric or typed decision. Reuse it in routing, live scoring, retained turns and offline suites. Rubrics use the configured OpenAI-compatible endpoint and allow an explicit model ID.
- Configure judges, evaluation runners and result exporters independently in projects and packs. Select declared implementations and destinations per CLI invocation or disable export with `--no-eval-export`. Delivery is opt-in and excludes prompts, replies and native reports.
- Select production responses with `@lifecycle.evals.online`. Score them live or use `EvaluationDecision.defer()` to save pending, versioned metric assignments for your own evaluator. Selection uses the original request context even on timeout. Review assignments and scores in Playground, store them in SQLite or PostgreSQL and evaluate retained turns without replaying the agent.
- Use consistent typography across Playground chat, tools, inspectors, forms and review screens. Keep Markdown text steady during streaming and clarify score targets and mobile filters.
- Copy user messages and original Markdown replies from icon buttons in Playground.
- Rate completed answers in the local Playground or through the Responses feedback API. Configure reasons, comments and corrections in Python. Use SQLite or PostgreSQL, review votes in the permission-scoped inbox and draft regression cases from reviewed feedback. Lifecycle hooks support validation, error reporting and durable notifications after commit.

### Features

* add reusable judges, online evaluation and response feedback ([3c2877a](https://github.com/Usefused/harnest/commit/3c2877a7e5318c5dfa1de95183c246760af694aa))

## [2.7.0](https://github.com/Usefused/harnest/compare/v2.6.1...v2.7.0) (2026-12-14)

- Polling a durable response now returns `in_progress` while an accepted approval or client tool result is being replayed.

- **Beta.** Use a team-built or prebuilt protocol program for tools, tasks and scheduled jobs. Configure its artifact and launch command per agent or in `pack.yaml` or `ProjectPack(units=...)`. Compiled agents run the packaged program without invoking the build.

- Docker, Hatchet and RAG are now source examples. Their wheels and bundled editor stubs leave the official release process. Existing installed copies keep working. Use Harnest durability for native workflows.

- **Breaking change.** Removed the `harnest-fused` agent package, its channel adapters and Slack worker. Use `MCPClient.from_openapi()` for one local OpenAPI spec per client or `MCPClient.streamable_http()` for existing MCP servers. Generic channels and Studio and Playground workspace management remain available.
- **Breaking change.** Replace `harnest-threadify` with the opt-in `threadify` extension and import from `harnest.extensions.threadify`. It uses SDK 0.6.x and requires `THREADIFY_ENGINE_URL` and `THREADIFY_API_KEY`.

- Managed agents can draft skills from repeated tool workflows with `spec.learning.skills: true` or defaults in `pack.yaml` or `ProjectPack(learning=...)`. Review evidence, compare offline scenarios, approve, roll back and retire versions through `application.skill_learning`. Published skills appear in the scoped `learned` source without rebuilding.

- **Breaking change.** Finish in-flight runs, waits and queued tasks before running `harnest upgrade`. It rewrites checkpoint, task and cron storage factories to one `@lifecycle.storage.durability` factory and flags ambiguous providers for review. Legacy execution records are not migrated. Session storage remains separate.
- Runs, framework checkpoints, continuations and workers now use JSON records through `harnest.durability`. Custom stores can implement conditional writes (tier 1) and add listing, leases and expiry (tier 2). Use `harnest.testing.DurabilityStoreConformanceMixin` to verify a provider and `@lifecycle.storage.durability_codec` to encrypt values.
- Choose memory (default), SQLite, PostgreSQL or Redis via `spec.durability.store` in `config.yaml`. A Python durability factory takes priority. The `url`, `path` and `prefix` fields accept exact `${NAME}` references. SQLite uses WAL, supports `synchronous` and defaults to `$HARNEST_DATA_DIR/durability/<agent>.db` or `~/.local/share/harnest/durability/<agent>.db`. Built-in session stores can also serve durability when explicitly selected.
- With tier 2 storage, replicas recover abandoned ADK and LangGraph runs from their saved request and native checkpoint after the owner lease expires. Configure `spec.durability.recovery.leaseSeconds` and `maxAttempts` (defaults 30 seconds and 3 attempts). Runs without a replayable request or checkpoint fail and release the session. Waiting runs stay suspended.
- Added `context.tool_call_id` and `context.idempotency_key` for ADK and LangGraph. Use the stable key to deduplicate external side effects during retries and recovery.
- Tools record successful results by default. Use `@tool(journal=False)` for fresh reads. Configure `tools`, `models` (off by default) and `retention` (default `7d`) under `spec.durability`. Playground and Studio show completed step names and times.
- Tools, tasks and SubAgents can replay `durable.step`, sleep without holding a worker, and wait for signals from `harnest.signal` or `POST /responses/{responseId}/signals/{name}`. Persistent runs can resume approvals and client tools after restart.
- Tasks accept `timeout`. Tier 3 stores also support `concurrency_key`, `concurrency_limit`, `rate_limit` and `priority`. Task, cron and channel work now use leased records. Custom providers replace the `TaskStore` and `CronStore` interfaces with `LeasedDurabilityStore`.
- Harnest discovers Go, JavaScript and TypeScript tools, tasks and schedules without configuration. Standalone Go units can omit `go.mod`. Packs can supply individual process defaults in `pack.yaml` under `units`. Artifacts include only active unit programs for the target platform. New executable runtimes keep SDK sources separate from deployed files. Opt into recording unit responses and approval boundaries with Go `.Durable()` or JavaScript and TypeScript `durable: true`.
- Reconnect to streamed responses with `GET /responses/{responseId}/events?sessionId=...&after=<sequence>`. Tier 2 stores retain frames for the configured retention period. Text and thinking deltas are batched for up to one second or 64 frames. Resumed approval continuations are excluded.

### Features

* **context:** expose tool_call_id and idempotency_key to tools ([2aadf7d](https://github.com/Usefused/harnest/commit/2aadf7de6ae2068a63cdd5b7582c9e98bbd34e13))
* **durability:** add JSON record store contract, memory and SQLite stores ([7f70792](https://github.com/Usefused/harnest/commit/7f70792d7e3e83d97bcb608319c07d55e5cf3736))
* **durability:** add PostgreSQL and Redis durability stores ([1c7fba8](https://github.com/Usefused/harnest/commit/1c7fba81a3aaeebc5687ef01e3bd560861330ae1))
* **durability:** built-in stores also serve durable records ([bc63f3b](https://github.com/Usefused/harnest/commit/bc63f3b949302b93d4c7a4ec029305cf13d65903))
* **durability:** run owner leases and recovery of abandoned runs ([cecc06d](https://github.com/Usefused/harnest/commit/cecc06db9414e3b01726512017dd28fb2dfba0fe))
* **durability:** wire durability storage into lifecycle and config.yaml ([6e3b3f8](https://github.com/Usefused/harnest/commit/6e3b3f8a5c38d7fe74e42858baeec3e0285fc215))
* extend durable execution and support compiled agent units ([15d745c](https://github.com/Usefused/harnest/commit/15d745c0492bedf1ece209f4d69bcb41ec47a62e))
* **extensions:** consolidate the official catalog around Threadify ([7b03c57](https://github.com/Usefused/harnest/commit/7b03c575bedc55e186fb75d5eee10911c1366604))
* learn and review skills from successful agent runs ([aebb3c4](https://github.com/Usefused/harnest/commit/aebb3c48dfda2e68f5ee7935f6f7b59accea3fe4))
* **runtime:** reconnect to a response's event stream ([448e6df](https://github.com/Usefused/harnest/commit/448e6dff181c3144e9c3f546efa67758c594654d))
* **units:** support user-defined builds and prebuilt protocol programs ([027afd9](https://github.com/Usefused/harnest/commit/027afd95332450779d9e1a6b1ec29604e35aae1c))


### Fixes

* **durability:** keep responses pollable while replaying accepted actions ([05c783d](https://github.com/Usefused/harnest/commit/05c783dfd747e89fde54d811076307c3528d1adf))

## [2.6.1](https://github.com/Usefused/harnest/compare/v2.6.0...v2.6.1) (2026-12-05)

- Removed the `hostlier-harnest` adapter (`cmd/hostlier-harnest/`) and its release artifacts from `.goreleaser.yaml`.
- Fixed Windows MSI and `harnest runtime install` Python discovery and managed bootstrap: walk all `PATH` and persisted Windows Registry `PATH` entries past Microsoft Store `WindowsApps` alias stubs, query `py.exe -0p`, PEP 514 Windows Registry keys, and standard Windows install roots (`Programs\Python`, Python Install Manager, `pyenv-win`, `uv`, Conda, Scoop), resolve `WindowsApps` aliases to their real `sys.executable`, merge Windows environment variables case-insensitively while preserving `=X:` drive entries, enable Windows native TLS certificates (`UV_SYSTEM_CERTS=true`) by default for `uv`, retry bundled embedded `uv` / stdlib `venv` / `uv` `only-system` discovery on bootstrap failures, and persist Windows runtime install diagnostics to `~/.harnest/runtime-install.log` on failure.

### Fixes

* add CAS retry logic for concurrent cron status transitions and updates ([7daccf4](https://github.com/Usefused/harnest/commit/7daccf46c165c3e224386f1a8cc0867c3d87e482))
* **cron:** reduce complexity of status transition retry and restore authored library cleanup in pack binary test ([045b964](https://github.com/Usefused/harnest/commit/045b964fa2810caea86be98e154811b6463c004e))
* improve Windows Python discovery and runtime bootstrap, remove hostlier-harnest ([58ab413](https://github.com/Usefused/harnest/commit/58ab4139882fc355d3536d443d0dff35ed96eca5))

## [2.6.0](https://github.com/Usefused/harnest/compare/v2.5.0...v2.6.0) (2026-11-26)

- Prefer an already-installed system `uv` on `PATH` (or `HARNEST_UV` override) before falling back to embedded `uv` across `runtime install`, `env sync`, `studio`, `pack build`, and `runtime build`. Switched `harnest runtime install` to use `uv` with the host Python when available, removed `UV_NO_CONFIG=1` so user/system `uv.toml` and `UV_INDEX_URL`/`UV_DEFAULT_INDEX` are respected everywhere, and bridged legacy `PIP_INDEX_URL` to `UV_DEFAULT_INDEX` when no `UV_*` index is set.
- Added `context.files.from_folder(path, *, source=None, policy=WritePolicy.IF_MISSING)` (returning a `ChangePlan` that flattens inside `ChangePlan(...)`) so project packs can recursively copy template folders such as `lib/`, `models/`, or `agent-plugins/<name>/` with tracked ownership in one call.

### Features

* add context.files.from_folder for recursive pack template copying ([e1a8fdf](https://github.com/Usefused/harnest/commit/e1a8fdfad5f40d35583884db4848b95161f8d521))
* prefer system uv before embedded uv and respect uv config everywhere ([9715c7f](https://github.com/Usefused/harnest/commit/9715c7f8bbb71a3531cc51ece590bcf2c3f924f5))

## [2.5.0](https://github.com/Usefused/harnest/compare/v2.4.0...v2.5.0) (2026-11-26)

- Added an optional `framework` parameter (accepting a framework name or collection of names such as `["adk", "langgraph"]`) and optional `FrameworkExtensionContext` injection (`framework`, `mode`, `agent_name`, `project_root`) to `@lifecycle.framework_extension`, so multi-framework packs and extensions can scope factories per framework or branch dynamically inside one factory.

### Features

* add framework filter and FrameworkExtensionContext to [@lifecycle](https://github.com/lifecycle).framework_extension ([24d1eee](https://github.com/Usefused/harnest/commit/24d1eee463b08d9ce93793317a3b7b729266f7a2))

## [2.4.0](https://github.com/Usefused/harnest/compare/v2.3.1...v2.4.0) (2026-11-26)

- Bound extension-contributed Python modules (`lifecycle/`, `tools/`, `mcp/`, `subagents/`) into their active `harnest.extensions.<name>` package namespace so standard relative imports (such as `from ..lib.<module> import ...`) resolve against the extension's own `lib/` folder in both packs and agents without colliding with the agent's `lib/`. Included the missing module name (and a relative-import hint when `lib` fails inside an extension) in `ModuleNotFoundError` import diagnostics.
- Extended `harnest env sync [PROJECT_DIR]` to support pack folders (`pack.yaml`) and standalone extension folders (`extension.yaml`), creating a cached `.harnest/environments/authoring` environment with `harnest`, framework extras (`--framework all|adk|langgraph`), pack `packages:`, and extension `pyproject.toml` dependencies, while wiring `.venv` and `.vscode/settings.json`. Excluded `.harnest`, `.venv`, and `.vscode` from `harnest pack build` and `harnest extensions install`.
- Made `runtime` / `runtime.entrypoint` optional in `extension.yaml` (defaulting to `extension:extension`), omitted it from `harnest extensions init` scaffolds, and included the sorted list of allowed root entries (plus a `contributes:` hint) in unexpected extension entry errors.
- **Breaking:** Renamed the Agent Plugins directory from `plugins/` to `agent-plugins/` and the CLI subcommand from `harnest plugins` to `harnest agent-plugins` so portable Agent Plugins 1.0 packages are clearly distinct from Harnest-specific extensions. Existing agents with a `plugins/` folder are rejected at compile and bundle validation time with upgrade guidance; run `harnest upgrade AGENT_DIR --apply` (project schema 8) to back up and relocate `plugins/` to `agent-plugins/` (or remove an emptied `plugins/` directory after migrating legacy RuntimePlugin packages).

### Features

* extend env sync for packs and extensions, optional extension runtime entrypoint, and actionable layout errors ([84e3f9c](https://github.com/Usefused/harnest/commit/84e3f9cc0b046b9ddfff83f0ede163ae7ec4c192))


### Fixes

* pin runtime command working directory to avoid unlinked shell CWD failures ([3237979](https://github.com/Usefused/harnest/commit/323797995eed827125330e5b0f11974fd7e60567))
* support relative lib imports in extension modules and surface missing module names on ModuleNotFoundError ([9488eb4](https://github.com/Usefused/harnest/commit/9488eb4d4778831d8f1fbb3eebcfb375a90906a5))


### Refactoring

* keep Python and Go functions within max complexity 10 and format Go files ([c8e9aab](https://github.com/Usefused/harnest/commit/c8e9aab6805a0c8408a8b8021d669b5a05052703))
* rename agent plugins directory to agent-plugins and update CLI subcommand ([8cc102a](https://github.com/Usefused/harnest/commit/8cc102a30834aeaeb7979ee76fd0ceccfbdfd4a1))

## [2.3.1](https://github.com/Usefused/harnest/compare/v2.3.0...v2.3.1) (2026-11-25)


### Fixes

* add scoped eval configs, crash-safe env leases, and connection error hints ([bcb57d1](https://github.com/Usefused/harnest/commit/bcb57d18c44225838e916e3480192c266029f06b))

## [2.3.0](https://github.com/Usefused/harnest/compare/v2.2.0...v2.3.0) (2026-11-24)

- Added `--scoped` to `harnest add eval` so evaluation sets can write isolated `<set>.test_config.json` sidecar criteria instead of merging into the shared `evals/test_config.json`.
- Made managed agent environment leases and `.harnest/environment.lock` crash-safe by recording the owning PID and automatically reaping stale leases/locks left behind by exited processes, preventing false `agent environment ... is in use` errors.
- Reclassified LiteLLM's mislabeled `InternalServerError` wrapping client-side connection failures (common on LangGraph `ChatLiteLLM`) into `APIConnectionError` with a payload-free `OPENAI_BASE_URL` origin hint, and extended `harnest-agent run` connection hints to walk wrapped exception causes.

## [2.3.0](https://github.com/Usefused/harnest/compare/v2.2.0...v2.3.0) (2026-11-24)

- Raised Harnest's default and managed fallback Python version to **3.14** (while continuing to support Python **3.11–3.14**). Managed agent, Studio, and pack CLI environments now prefer any compatible system Python (`--python-preference system`, matching `>=3.11,<3.15` for Studio and pack CLI runtimes or the agent's declared `spec.runtime.version`) before falling back to a `uv`-managed Python 3.14 download, and `PATH` discovery checks `python3.14` down to `python3.11` ahead of generic `python3` (relocatable standalone agent executables built by `harnest runtime build` / `harnest compile --format executable` continue to bundle `uv`'s relocatable CPython). Fixed PEP 649 `__annotate__` propagation across `@client_input`, `@tool`, `@client_tool`, durable LangGraph tools, approval wrappers, and tool lifecycle wrappers on Python 3.14.
- `harnest pack build` now defaults to building a standalone branded native CLI binary (`--format binary`, with `--format wheel` kept as opt-in and `--base-binary` for stamping target binaries). Downstream teams can run the branded executable without installing Harnest separately. Packs can declare coding-IDE `skills` (merged into `<command> skills install|show`, with optional replacement of same-named built-in skills), protected `packages` (a unified list of PEP 508 requirements, local Python package folders built into wheels, or prebuilt `.whl` files injected into environments and agent binaries and blocked from `pyproject.toml` overrides), and pack-owned `extensions` auto-loaded into compiled artifacts without copying editable source into agent repositories.

## [2.2.0](https://github.com/Usefused/harnest/compare/v2.1.1...v2.2.0) (2026-11-24)

- Runtime `SubAgent` tools can request human approval and execute client tools through the calling run's continuation channel on ADK and LangGraph, including nested SubAgents. Conversations remain private, and cancelling or timing out a child clears its pending requests without cancelling the parent. These waits still require a caller that can service them; durable waits remain unsupported.

### Features

* support client tools and approvals in runtime SubAgents ([b26e2f1](https://github.com/Usefused/harnest/commit/b26e2f121886cce41b4653160bb2c2d824859804))

## [2.1.1](https://github.com/Usefused/harnest/compare/v2.1.0...v2.1.1) (2026-11-23)

- Update the pinned LiteLLM runtime dependency to `1.110.2` (lifting the `filelock<4` cap for CVE-2026 `filelock` fixes) and refresh Python, Go, and example lock-file dependencies (`fastmcp`, `opentelemetry-*`, `nltk`, `pytest`, and Go modules).

### Fixes

* **deps:** update LiteLLM to 1.110.2 and refresh runtime dependencies ([e30a951](https://github.com/Usefused/harnest/commit/e30a95174bdce455f69e80cfd0f9c20cba7d09cf))

## [2.1.0](https://github.com/Usefused/harnest/compare/v2.0.0...v2.1.0) (2026-11-18)

- Add `SubAgent` to `harnest.agent`. A tool, task, cron job, or lifecycle hook can create an `Agent` while it runs, talk to it over several turns, and close it, or let it close automatically when the tool call, task run, or agent invocation that started it finishes. SubAgents work on ADK and LangGraph. Each runs on a private runtime with in-memory sessions, so its conversation never reaches the agent's session store. It inherits the caller's user, Agent Runtime Principal, credentials, and the root's model and tool lifecycle hooks, and uses only the model, tools, and MCP clients in its definition. Advanced mode, structured input or output, sandboxes, human approval, client tools, and durable waits inside a SubAgent are not supported yet.

- Fix `install.sh` failing on macOS and Linux with "absent from checksums.txt". The Windows MSI job rewrote the release checksum manifest with Windows line endings; it now keeps LF endings, and `install.sh` also accepts manifests that have CRLF endings, such as the one published with 2.0.0.

- Fix live WebSocket responses going silent when a client tool's `timeout_seconds` ran out before the client answered. The socket now gets the run's outcome as soon as the tool times out, such as an `error` naming the timed-out client tool, instead of `Response timed out` at the request deadline, and the response status no longer stays `requires_action` meanwhile.

### Features

* add runtime SubAgent API for managed ADK and LangGraph apps ([c3ddc85](https://github.com/Usefused/harnest/commit/c3ddc85d4f10fef67fd928112f7641bc7924fe2f))


### Fixes

* accept CRLF checksum manifests in install.sh ([9d343e7](https://github.com/Usefused/harnest/commit/9d343e7184c4d95a1742ef77eff4f0be9169f4b3))
* stop waiting on live socket once a pending client tool ends ([84b0492](https://github.com/Usefused/harnest/commit/84b04926351b051f4935d6343578e89ffeb2936a))

## [2.0.0](https://github.com/Usefused/harnest/compare/v1.8.1...v2.0.0) (2026-11-16)

- Allow Studio's default pack compatibility range and the company-support example pack to accept Harnest 2.x, fixing Studio startup and pack loading in 2.0 releases.

- `MCPClient.connection_options()` and `MCPResourceClient(configured)` now use the framework Harnest is compiling or invoking. MCP lifecycle hooks under ADK see `framework="adk"` where they previously saw `"langgraph"`. Like the other framework calls, `MCPResourceClient(configured)` without `framework=` raises outside compilation or an invocation, and so does `connection_options()` on a client with lifecycle hooks.

- Fix Redis continuation persistence to preserve the v1 resume identity format after the framework API rename, allowing durable waits to be suspended, resumed, and deleted.

- The official Docker (0.4.3), Hatchet (0.2.3) and RAG (0.1.4) extensions, `harnest-fused` and `harnest-threadify` accept Harnest 2.x as well as 1.x. Hatchet works with both durable-call names.

- Artifact compilation warns and ignores `Agent(generate_content_config=...)` for frameworks without generation-config support, including LangGraph, instead of failing the build. ADK continues to apply it.

- **Breaking:** ADK and LangGraph now use framework adapters with shared Python/Go metadata and capability checks. Harnest selects the framework during compilation and invocation: `Agent.build()`, `Graph.build()`, `ModelConnector.build()`, `resolve_model(model)`, `bundle_agent(anchor, agent)`, `MCPClient.connect()`, and `store.framework_checkpointer()` take no framework argument. Model `build_langgraph()` / `build_for()` and `resolve_model_for()` are removed. These calls now raise outside Harnest compilation or an invocation, so code that built framework objects on its own (for example in plain pytest code) must run through `harnest test` or an agent.
- `harnest upgrade` now previews and applies the schema 7 framework API migration across authored Python and extension manifests, composing edits into the existing digest-checked backup plan. It preserves aliases, comments and persisted continuation records, removes framework arguments only when they match project selection, and reports ambiguous calls or removed integration APIs for manual repair. Retired names it cannot trace to Harnest, such as calls on untyped parameters, `getattr` lookups, and old serving keywords, are listed under "Review manually" without blocking the upgrade. Generated environments are pruned before discovery. Graphs and agents with inline instructions can upgrade without an `instructions.md` file.
- **Framework API migration:** use `@lifecycle.framework_extension` and the `framework.extension` manifest capability instead of `adk_plugin` / `langgraph_middleware` and `native.adk` / `native.langgraph`. Use `MCPClient.connection_options()` instead of `to_langgraph_connection()`; explicit MCP toolset and sandbox conversion methods are removed. Use `store.framework_checkpointer()` instead of `as_langgraph_checkpointer()`. Framework-owned storage wrappers move to `harnest.frameworks.adk` (`ADKStore`, `ADKSessionStorage`) and `harnest.frameworks.langgraph` (`LangGraphStore`), with the shared `FrameworkStorage` base in `harnest.checkpoint`. Serving uses `framework_session_storage=` / `session_store=` instead of `adk_session_storage=` / `langgraph_session_store=`, and `load_framework_app()` replaces `load_compiled_app()`. Durable framework contracts use `FrameworkDurableCall`, `FrameworkDurableSuspended`, `FrameworkResumeInput`, `framework_durable_call()`, and `current_framework_durable_call()` instead of their `Native` / `native_` names. Framework-specific evaluation and durable lowering helpers move into adapters.

- **Breaking, no compatibility:** project packs, company CLIs and Studio Packs are now one thing, a Harnest pack. A pack is a folder with `pack.yaml` (name, version, branded `command`, `requires`, and an optional `studio:` sub-pack holding what used to be `studio-pack.yaml`) and an optional `pack.py` defining `pack = ProjectPack(schema_version=...)` with `@pack.initialize`, `@pack.migration` and the new `@pack.command`. Use it with `harnest init|upgrade|studio --pack DIR` and typed `--option key=value` values, or run `harnest pack build DIR` to get a `harnest-pack-<name>` wheel that installs the branded command (`acme init|upgrade|studio`, company commands, everything else passed to Harnest). New `harnest pack validate|build|run|types` commands. Removed: `ProjectCLI`, `StudioLauncher`, `ProjectPack(name, ...)`, `studio-pack.yaml`, `harnest studio pack validate|package|types` and `harnest-studio pack package`. `harnest upgrade` warns agents that recorded packs. Each agent now has one pack lock: `harnest-packs.lock` version 2 records project-pack versions, ownership claims and Studio install receipts (`resources`). `harnest upgrade` rewrites version 1 locks, moves `studio-packs.lock` receipts in and deletes that file; Studio refuses installs until it has run. Pack versions are kept, so rebuilt packs that keep their names continue from the recorded versions. `harnest studio --safe-ui` was removed; relaunch without the failing `--pack`, or use the browser's "Restore default UI" link (`?safe-ui=1`).

- Configure installed evaluation runners in `spec.evaluation.runners` for `harnest test --evals`. Run a company evaluator alone or alongside ADK with evaluation-only package dependencies, independent verdicts, and native report files.

- The Playground now detects agent reloads and replaces a lost in-memory session before the next send, preserving the draft and any session that survived the restart. Background recovery and delayed view responses preserve newer session and credential choices.

- Add native Windows MSI installation for x64, with per-user PATH registration, runtime bootstrap, repair, upgrade, and uninstall. The optional PowerShell bootstrap verifies and launches the MSI when available, with ZIP support for ARM64 and older releases.

- Respect the device execution policy in documented Windows installer commands. Document checksum-verified ZIP installation for devices that block PowerShell scripts.

- Hostlier planning now verifies the Harnest base image against the target Linux architecture. A single `baseImage` pin can identify a multi-platform index. Packaging uses the exact manifest selected by the plan.

### ⚠ BREAKING CHANGES

* authoring APIs infer the selected framework, framework extensions use one decorator and capability, and packs use pack.yaml with the unified ProjectPack authoring contract.

### Features

* add native Windows MSI installation ([c670e97](https://github.com/Usefused/harnest/commit/c670e973f96a226febae0192ed60771665d0fe6d))
* unify framework adapters and project packs ([a686c0f](https://github.com/Usefused/harnest/commit/a686c0f819cecfb3d8f38826897314af907662e8))


### Fixes

* address PR [#55](https://github.com/Usefused/harnest/issues/55) review findings ([743022b](https://github.com/Usefused/harnest/commit/743022b7adead507e873d051c041f1d05c754111))
* include redistribution license notices in Windows MSI ([d14248f](https://github.com/Usefused/harnest/commit/d14248f3d4906f208bce00777fbd6f90b80a7885))
* preserve install locations and replace rebuilt MSI packages ([875b232](https://github.com/Usefused/harnest/commit/875b23214cec2e3223fd960d90577405921bac7f))
* preserve the v1 resume format in Redis continuation records ([0e87ad8](https://github.com/Usefused/harnest/commit/0e87ad8b296582ff9dfe595e113dd9da192d932a))
* provide stable MSI component identity and install progress text ([c19a9cd](https://github.com/Usefused/harnest/commit/c19a9cdf728b52771b72f08ee943b57fad007bc1))
* support Harnest 2.x in Studio packs ([82242e2](https://github.com/Usefused/harnest/commit/82242e25b57a42fa1e649f0c9168ba8871cfca5c))


### Refactoring

* keep framework-specific code in adapters and framework scaffold folders ([3ec8723](https://github.com/Usefused/harnest/commit/3ec872350fb475b57c7237e1b06fc135c92d1580))
* move generated Python out of Go strings into internal/pysource ([a18c131](https://github.com/Usefused/harnest/commit/a18c1310d33149dde017e414b31c2e1063d37ffc))
* run evaluations through engines chosen by each framework adapter ([63d4e13](https://github.com/Usefused/harnest/commit/63d4e1316a72f55e227d4c46bd0e82de1d1913a2))

## [1.8.1](https://github.com/Usefused/harnest/compare/v1.8.0...v1.8.1) (2026-11-03)

- Package existing Harnest agents as Hostlier container workloads with the optional `hostlier-harnest` executable and its settings under `packages.harnest` in `.hostlier`. Use `harnest_redis.cache.RedisCache` for user-scoped cache entries with TTL and Redis ACL prefix support.

- Add a checksum-verified PowerShell installer for Windows x64 and ARM64. Find the managed Python under `Scripts`, prefer `python.exe` on PATH, read project files as UTF-8, and use portable paths for upgrade moves.
- Keep capture projection failures off the response path, preserve LangGraph tool errors, and keep unmatched tool results separate from pending calls. Playground errors now appear above the Evals and Work views.
- **Security:** `server.agentPrincipal: required` now refuses new invocations through `/responses`, live, AG-UI, and A2A unless `@lifecycle.http.agent_principal` grants permissions. Add the hook before upgrading deployments that require grants and use these routes. Advanced ADK’s native invocation endpoints stay available outside this grant policy.
- Score a single eval set with `evals/<set>.test_config.json`. CLI and Playground use its criteria in place of the shared config for that set.
- Allow dependency edits during local serving by preparing a replacement environment while the running interpreter is leased.
- Local commands now use exported model settings when a scaffold still has its example URL or model ID. Calling the example endpoint reports how to configure a provider.

- Playground’s **Save as eval** writes reviewed chat cases directly to the agent’s `evals/` folder with plain local `harnest serve`. Local serving loads evaluation dependencies when the agent has active suites. Restart to run the updated suite, or use `--reload` for automatic updates.

- Repair managed agent environments from their existing lock when an external package operation removes the Harnest CLI.
- Fix model calls with ordinary function tools after the last MCP connection is removed. Harnest now keeps framework-owned tools out of LiteLLM’s remote MCP gateway.
- Pin LiteLLM 1.106.6 across serving, compilation, and evaluations for upstream security fixes. Use the Vertex 2.7 SDK for hosted scoring without installing Google’s optional LiteLLM adapter. Hosted Vertex metrics require Google ADK 2.13 or newer. Its informational metrics appear in evaluation results without failing Playground runs.

### Fixes

* complete Windows installation and protect eval capture ([c6cef0c](https://github.com/Usefused/harnest/commit/c6cef0cbf84e76c884d6369ea93defa7a3f9e3f9))
* enforce runtime grants on built-in Harnest routes ([cdfc232](https://github.com/Usefused/harnest/commit/cdfc2324bdc107587e4ae4654237173b825ad602))
* isolate eval criteria and handle live dependency and model setup changes ([8ef5375](https://github.com/Usefused/harnest/commit/8ef5375e418162fadf4aa89857cbab92a4b4a2f3))
* load evaluation dependencies for served suites ([3345808](https://github.com/Usefused/harnest/commit/33458087ac377b3f6ee51e8e044f2b409fe08d98))
* repair managed environments, tool calls, and Playground eval saves ([53f5c78](https://github.com/Usefused/harnest/commit/53f5c781dd9e8b9a0cef1a07fcf1fa295d7c9119))

## [1.8.0](https://github.com/Usefused/harnest/compare/v1.7.1...v1.8.0) (2026-11-02)

- Add production eval capture through `@lifecycle.evals.capture` in `lifecycle/evals_improvement.py`, with sampling, an environment off switch, and custom stores including day-retained `LocalCaptureStore`. Captures omit input, output, tool arguments, and tool results by default (`content="omitted"`). Only an authored `@lifecycle.evals.redact` policy enables content retention (`content="redacted"`); invalid returns drop the capture. Harnest performs no personal-data detection. The existing `default_redactor` and `redact_text` helpers now omit content, and schema version 1 uses `content` instead of the experimental `redacted` boolean. Capture runs in the background on Harnest routes, excludes user/session identifiers and metadata, and never changes the response.

- Fix `http.maxConcurrentRequests` returning HTTP 503 for Playground scripts and stylesheets, which left the Playground and Evals views unresponsive. The cap is now enforced in-app on in-flight requests across neutral and native ADK routes instead of by uvicorn's open-connection count, so idle keep-alive connections no longer consume slots. Playground page and asset reads are exempt; agent requests and Playground writes such as eval runs still count. `--max-concurrency` help now describes in-flight requests.

### Features

* **runtime:** add production eval capture and fix request concurrency ([f2b1006](https://github.com/Usefused/harnest/commit/f2b1006650241b3cc50b4a4708c963552a32d4ee))

## [1.7.1](https://github.com/Usefused/harnest/compare/v1.7.0...v1.7.1) (2026-10-07)

- Reuse at most two agent environments: one for runtime/compile and one for tests/evaluations. Retire old fingerprinted caches during synchronization, keep the IDE path stable, and prevent dependency changes from replacing an interpreter in use. Run and serve now use the runtime profile without test dependencies. Explicit `env sync` refreshes VS Code's `python.defaultInterpreterPath` to the selected environment, including when a user-owned `.venv` prevents creating the convenience link.

### Fixes

* reuse agent environments and refresh VS Code interpreter ([aa3ce87](https://github.com/Usefused/harnest/commit/aa3ce879d9610bb11bf1722153f9ad06cf7ac03b))

## [1.7.0](https://github.com/Usefused/harnest/compare/v1.6.0...v1.7.0) (2026-10-03)

- Fix ADK evaluation cancellation leaving invocation capabilities active when
  native completion callbacks are skipped. Close evaluation streams in their
  owning task to prevent deferred cleanup errors across Python contexts.

- Add versioned TypeScript definitions for Studio UI pack activation, commands,
  state, slots, requests, and appearance, exported with `harnest studio pack types`.
  Studio now ships Python typing metadata and checked embedding signatures.
  Company CLI `add_studio(command=...)` typing accepts argv lists or tuples and
  rejects bare strings, matching the supported runtime contract.

- Move the task persistence implementation to private `_task_storage`; import provider contracts from `harnest.task`. `harnest upgrade` rewrites supported `harnest.task_storage` imports, and the old module path is removed.

- Let dynamic `cron.create` schedules stop after an optional number of queued runs or consecutive failed occurrences, with the failure count reset by a successful occurrence. Expose limits and counts on cron jobs and in Playground schedule controls.

- Make the Playground session picker scroll through long session lists while keeping its search field visible.

- Remove the implementation import path `harnest.context_agent`; use `harnest.context` for agent invocation contracts and `context.agent` for task-scoped operations. The implementation now lives in the private `_context_agent` module.

- Improve IDE completion and type inference for lazy public Harnest domains and invocation context, including session, agent, MCP, storage, skills, and memory access. Typed resource and extension lookups retain the caller's expected type without changing runtime loading or context isolation. Extend signature annotations across the core package, preserve authored types through task and lifecycle decorators, and add package-wide static consumer checks for public classes, inherited methods, and properties.

- Company CLIs can register `ProjectCLI.add_studio` to launch bundled Studio packs and route Studio jobs through their own executable. Agent creation applies company initialization hooks, accepts Studio's mode and scaffold choices, and displays the configured CLI in command previews and output. Studio remains an optional dependency for ordinary company CLI use.

- Studio now loads its bundled Fused interface through Studio Packs, with workspace theme and layout preferences, explicit view replacement, isolated custom panels, trusted shell modules, and default-UI recovery. On smaller screens, the assistant and inspector collapse into an expandable side panel instead of stacking below the workspace.
  A reproducible Tailwind example replaces only the welcome section with locally compiled, isolated styles through the ordinary pack contract.
  Framed welcome views fill the available workspace instead of sitting in a short centered box.
  Compact workspace controls, an expandable Steps menu, and a Focus view give the canvas and editor more vertical room while keeping view and side-panel navigation available.
  Deployment is a replaceable `fused-studio/deployment` service contribution. Trusted packs can own the modal, options, and actions behind `studio.deployment.open`; the bundled flow and team example use shared shell commands while backend deployment gates remain enforced.
  Bundled `harnest-studio` and `harnest-studio-ui` coding-agent skills cover launch settings, company packs, builder configuration, themes, layouts, and section replacements; install them with `harnest skills install`.

- Let queued tasks reopen an existing owner-scoped agent session with `context.agent.open_session(session_id)` and invoke a later turn in that conversation.

### Features

* add cron limits and queued session continuation ([c43fb9e](https://github.com/Usefused/harnest/commit/c43fb9ebae8baf35526623b5effe579379589084))
* improve Python IDE support and consolidate runtime helpers ([c391e01](https://github.com/Usefused/harnest/commit/c391e0157c82d128275bd327a56422ffb726e2a5))
* **studio:** add UI packs and company CLI integration ([9496545](https://github.com/Usefused/harnest/commit/94965455a300fb5570be5ec0f82989f49a90976c))
* **studio:** ship typed UI and Python embedding contracts ([e660377](https://github.com/Usefused/harnest/commit/e66037756c97940b6a4e0bb99e86536cfca71271))


### Fixes

* close ADK evaluation scopes on cancellation ([e9b8904](https://github.com/Usefused/harnest/commit/e9b89042b68304197397347cf935e5a769e06604))


### Refactoring

* make task storage implementation private ([21b3c05](https://github.com/Usefused/harnest/commit/21b3c052b4ed6a49b1ec1064d353e1b37f640edc))

## [1.6.0](https://github.com/Usefused/harnest/compare/v1.5.0...v1.6.0) (2026-10-01)

- Fix Studio returning HTTP 500 when loading its homepage on Windows systems with a non-UTF-8 default encoding.

- Move the RAG and MCP sample agents into `examples/rag-agent` and `examples/mcp-agent`; update the MCP example to the current project schema. Rename the Studio source directory from `agent-builder/` to `studio/` and update build, release, and CI paths. Move the unreleased orchestration driver from `cmd/harnest-runtime` to internal development tooling, retaining `make dry-run` validation.

- Add local Studio Packs for company components, extensions, templates, skills, services, configuration profiles, and bundles. Load packs with `harnest studio --pack`, review native source changes before applying, protect local edits during upgrades, and package embedded catalogs as company launcher wheels with `harnest studio pack package`. Company packs can supply builder model, endpoint, credential environment-variable references, budgets, and bundled CA trust, with local environment overrides and app-isolated settings. Example templates include an agent card and local session and checkpoint storage so created agents compile and run; bundled tools export their required module names. Add a retail pack with pricing, inventory, and shipping tools verified with GPT-5.5 agents. Reinstalling unchanged resources shows an up-to-date confirmation; reviews show only changed files with generated installation records collapsed.

- Studio uses a locally bundled code editor with Python syntax highlighting, indentation, undo, and live Ruff diagnostics on unsaved drafts, including inline markers and a navigable problems panel.

- Add `harnest add cron` for fixed UTC schedules and dynamic targets, with
  automatic queued tasks in both frameworks and authoring modes.
- Constrain desktop example setup and dependency installation to the ADK
  version recorded in its committed framework lock.

- Update generated cron folder guidance and `harnest init --example` to use a
  single `@cron` function that creates its own queued task.

- Studio streams builder activity over AG-UI with cancellation, supports conversational clarification, and repairs invalid code proposals once before review. Applied proposals leave a confirmation in the conversation and follow-up context; source-sharing controls collapse into one compact row. Workspace view tabs and actions occupy separate wrapping rows to keep labels readable. MCP connection setup uses a compact dialog, dropdowns share Harnest’s inset-arrow controls, and “Recently deleted” clearly exposes component recovery. A focused Checks menu replaces duplicate run, chat, and extension commands; dependency profiles are selected from Extensions. Workspace actions use aligned navigation rows, with the agent path kept in the folder picker instead of a truncated sidebar label. Files use an expandable folder tree with project-specific expansion, matching folder paths during search, and active-file highlighting.

- Guide Studio from an agent description through Fused connections to a local
  Run and Try conversation, with server readiness, inspectable results, and
  handoffs to source refinement or test authoring. Preserve builder and test
  conversations separately when switching projects.

- Add owner-scoped live task and cron management in Playground, linked from
  Studio, with bounded metadata queries, cancellation, and audited schedule
  changes. Fixed schedules remain source-controlled.
- Add AG-UI chat and batch continuation forms to Playground, plus Studio
  configuration for the new `server.agui` transport setting. Existing agents
  keep AG-UI enabled unless explicitly disabled.
- Add `harnest.ui.emit` for bounded, invocation-scoped custom UI events across
  ADK and LangGraph, a Studio authoring scaffold, and inert Playground rendering.
- Make Studio AI model timeouts and output-token limits configurable per request
  and through host defaults, with matching compiled-agent and HTTP deadlines.

- Bring Studio authoring up to date with fixed and dynamic cron functions, shared
  task/cron storage, private client input, AG-UI smoke tests, and CLI-owned
  evaluation presets for ADK and LangGraph. Refresh the bundled AI guidance and
  standalone runtime dependency; clear submitted private input in Playground.
- Expose evaluation authoring presets as JSON with `harnest add eval --list-metrics`.
- Add Studio controls for evaluation trajectory matching and dependency profiles;
  prevent hidden fields from blocking another form mode and recognize PostgreSQL
  task storage during deployment discovery.
- Make `harnest upgrade` identify existing `Cron(...)` declarations and show
  optional decorator migration guidance without rewriting working schedules
  or changing their persisted task identities.

- Add an opt-in Threadify shared-workflow API for contract-gated agent actions,
  update its SDK requirement for permission waits, and include a refund example
  that combines Harnest human approval with a Threadify grant before payment.

### Features

* add cron scaffolding and Threadify workflows ([b751b22](https://github.com/Usefused/harnest/commit/b751b22cc8d0a0a79fa2394e1e59381d396da801))
* **studio:** add AG-UI authoring and live work management ([fda08b5](https://github.com/Usefused/harnest/commit/fda08b5a25dd7f6252d65f0e98fd45ebb122ddcd))
* **studio:** add company builder defaults and CA trust ([12f0b9d](https://github.com/Usefused/harnest/commit/12f0b9d6193fe35a11bdcf74eae70beb9a0051e8))
* **studio:** add company packs and improve agent building experience ([708c007](https://github.com/Usefused/harnest/commit/708c00765f700ff631dc159a8c7ed20cb4f49221))
* **upgrade:** explain optional Cron decorator migrations ([1b923b1](https://github.com/Usefused/harnest/commit/1b923b19a18731383f912a7759ca1a36560d8f6c))


### Fixes

* **studio:** decode homepage as UTF-8 on Windows ([9700767](https://github.com/Usefused/harnest/commit/970076736a365178c95ace7d3a0d45ec6b9d404d))

## [1.5.0](https://github.com/Usefused/harnest/compare/v1.4.1...v1.5.0) (2026-09-29)

- Add `@cron(...)` for fixed and dynamic schedules in `cron/`, automatically
  registering queued tasks with configurable queue and retry policy. Dynamic
  schedules can select deployed cron functions by name without importing them.

### Features

* **cron:** declare scheduled functions with automatic tasks ([8595377](https://github.com/Usefused/harnest/commit/8595377cdff28a278be818413e0dc42e30ac892e))

## [1.4.1](https://github.com/Usefused/harnest/compare/v1.4.0...v1.4.1) (2026-09-25)

- Reclaim old, unleased agent environments before short CLI commands exit, and
  add the managed `.venv` interpreter to VS Code-compatible workspace settings
  on `env sync` for VS Code, Antigravity IDE, Windsurf, and Codex's IDE extension
  while preserving existing editor preferences.
- Keep desktop-example browser routing aware of the agent's last reply so Jev
  recognizes short confirmations after idle periods, and avoid presenting direct
  answers as a temporary desktop outage.

### Fixes

* prune stale agent environments and configure VS Code Python ([616d2a6](https://github.com/Usefused/harnest/commit/616d2a604fa3cd5518a32a26642aa6d851cfdab7))
* retain desktop routing context across idle turns ([2543b80](https://github.com/Usefused/harnest/commit/2543b80e0254fedc56cc10d5c4255f1c18b7ed15))

## [1.4.0](https://github.com/Usefused/harnest/compare/v1.3.0...v1.4.0) (2026-09-25)

- Add `@client_input` for one-time private client payloads consumed only by
  application code, with a separately authored model response and explicit
  AG-UI interrupts that keep input out of transcript tool results. Discard
  private payloads when cancellation races with result delivery.
- Allow official extension publishing to skip wheels already on PyPI when a
  release is retried or tagged after manual publication.
- Align internal Fused and Threadify package dependencies with Harnest `>=1.0.0,<2`.

### Features

* add private one-time client input ([b13ccd3](https://github.com/Usefused/harnest/commit/b13ccd380875951083431012b21be910cdc4371a))


### Fixes

* align internal package dependencies with Harnest 1.x ([ce2fb20](https://github.com/Usefused/harnest/commit/ce2fb20452afaf8f08f6fec0ef5399bb0864f3a2))
* skip published official extension wheels on release retries ([900e7d2](https://github.com/Usefused/harnest/commit/900e7d2c6bbf1eba17f4334306ca8958771b7404))

## [1.3.0](https://github.com/Usefused/harnest/compare/v1.2.0...v1.3.0) (2026-09-24)

- Support client-created AG-UI threads, unique message IDs across turns, approval
  interrupts and client-tool resumes through the shared runtime. Forward client
  state and context, stream authored ADK graph state, and preserve structured
  results and external-wait status. Resume live interactions without reacquiring
  their held session lease. Include a runnable CopilotKit compatibility demo.
- Avoid duplicating the final LangGraph reply after multiple streamed messages.

- Add a provisionable headless Linux desktop agent example with persistent Chrome,
  session-aware Jev-gated desktop tools, DeepSeek environment defaults and dedicated
  key selection, unrestricted HTTP(S) browsing by default, an optional host list
  and noVNC viewer, and a Streamable HTTP MCP endpoint.
- Preserve safe task-runtime diagnostics in `harnest run` so storage and worker
  failures report their cause instead of only `TaskRuntimeError`.

- Mark cron storage implementation private while preserving public `harnest.cron`
  contracts and compatibility with existing `harnest.cron_storage` imports.

### Features

* support AG-UI interactions and add CopilotKit example ([4a7d4e7](https://github.com/Usefused/harnest/commit/4a7d4e7335bc0041f2df8d2c6c7a55e5ff920803))

## [1.2.0](https://github.com/Usefused/harnest/compare/v1.1.0...v1.2.0) (2026-09-23)


### Features

* scaffold evaluations with an interactive metric picker ([3202b78](https://github.com/Usefused/harnest/commit/3202b78f2333a1aec12fb0a083c751ffb36923c7))

## [1.1.0](https://github.com/Usefused/harnest/compare/v1.0.0...v1.1.0) (2026-09-23)

- Add `harnest add eval NAME` with an interactive `--i` picker, built-in metric
  presets, and bare custom scoring stubs; existing evaluation settings are preserved.
- Show elapsed-time activity during eval setup and execution, with flushed stage
  messages, suite progress and timings, plain-text CI heartbeats, and quiet-mode support.
- Add `harnest.evaluation.metric`, `MetricContext`, and `MetricScore` for sync
  or async custom scoring services, with per-turn or conversation scoring and
  retained evidence. Native ADK metrics continue to work in the same eval pipeline.
- Prevent release preparation from failing on empty pull-request output when
  Release Please has no proposal to return.
- Point runtime API and task-storage help links to the current documentation site.
- Require Harnest `>=1.0.0,<2` for the official Docker, Hatchet, and RAG
  extensions (versions 0.4.2, 0.2.2, and 0.1.3 respectively).
- Route AG-UI through the existing response-stream runner so request limits,
  cancellation, timeouts, and response-status tracking match `/responses`.

### Features

* share response execution across AG-UI and native transports ([3284c66](https://github.com/Usefused/harnest/commit/3284c66056b51db6c56055d8e6a4a1e5a8784390))


### Fixes

* align extension release checks and bump patch versions ([3765da5](https://github.com/Usefused/harnest/commit/3765da5eb359ce66e74c927a4d0209bb37388def))
* handle empty release-please pull request output ([a86eedd](https://github.com/Usefused/harnest/commit/a86eeddbdad7d6e20f0e6fddaade9a7b63627400))
* require Harnest 1.x in official extensions ([997f51c](https://github.com/Usefused/harnest/commit/997f51c20cf19d89a62a7212bfa94ab57095431c))
* update documentation links to usefused.com ([eb1caf0](https://github.com/Usefused/harnest/commit/eb1caf0bf2b02a2975f559743c3e504465fcf846))

## [1.0.0](https://github.com/Usefused/harnest/compare/v0.23.0...v1.0.0) (2026-09-23)

### Breaking changes

* Require Python 3.11 or newer across Harnest, Studio, bundled integrations, and
  extension scaffolds. Python 3.10 projects and bootstrap interpreters are no
  longer supported. New agents and the managed runtime continue to use Python
  3.12; remove the Python 3.10 TOML and enum compatibility fallbacks.
  `harnest upgrade --apply` migrates existing Python 3.10 runtime declarations
  and compatible project requirements to 3.11, with the normal review, backups,
  and stale-source checks. Agent commands refresh the changed environment.

### Features

* Serve agents over the [AG-UI](https://ag-ui.com) protocol at `POST /agui`,
  translating the same neutral runtime events used by `/responses` and
  `/live` into AG-UI's `RUN_STARTED`/text-message/tool-call/`STATE_DELTA`/
  `RUN_FINISHED` event stream. Disable it per app with `agui_enabled=False`
  on `create_neutral_app`/`create_neutral_router`. A mid-run human approval
  or client-tool suspension reports `RUN_ERROR`, since AG-UI's base protocol
  has no human-in-the-loop primitive; use `/responses` or `/live` for agents
  that require approvals. LangGraph applications that return an authored
  `Event.state_delta` now also stream a neutral `state_delta` event (SSE
  `response.state_delta`) that AG-UI renders as a `STATE_DELTA` JSON Patch;
  ADK does not yet emit it, since its native per-event state channel is not
  safely public.

* Add compile-only optional dependency selection in `harnest-compile.yaml`,
  maintainable through project packs. Compile runtime code, standard agent files,
  and complete skills/extensions/plugins while leaving teammate documentation and
  other project-only files out of artifacts. Preserve whole dependency packages
  and shared-runtime deduplication, and emit file/package inclusion and size reports.

* Scaffold a company project pack with `harnest pack init NAME`, generating a
  runnable Python CLI, editable `harnest-compile.yaml`, and sample team documentation.
  Copy documentation and binary assets unchanged with `context.files.from_file`,
  retaining pack ownership and managed migration checks. Let pack CLIs and planners
  initialize from a Harnest template with an optional SHA-256 pin before applying
  pack customizations, preserving staged previews and template-owned settings.

* Add opt-in project packs and an embeddable company CLI for typed init options,
  staged core/pack upgrade plans, versioned migrations, generated-file ownership,
  conflict detection, stale-plan rejection, and backed-up application with rollback.

* Build native agent executables with attached or explicitly embedded Python
  runtime packs. Resolve shared agent dependencies together and deduplicate
  identical dependency files across packs and launch caches. Verify runtime
  identity and platform before execution; launch without installed Harnest,
  Python, or startup dependency downloads. Support Linux, macOS, and Windows
  `.exe` builds, including relocatable dependency console tools, shared Windows
  hardlinks, and child-process cleanup on launcher termination.

* Add the optional `harnest-threadify` package for session-linked business
  telemetry, native Threadify access, and filtered OTLP/HTTP Protobuf export.
  Keep ADK/LangGraph plumbing, payloads, exception text, and unselected tool
  activity out of this destination. Add committed-session observers and HTTP
  request scopes that unwind after streaming or cancellation.

### Fixes

* Keep long Studio workspace paths truncated with a hover tooltip instead of
  displaying a horizontal scrollbar.

* Renew private authentication only for accepted client-tool results and approval
  decisions. Concurrent resumptions retain each active request's authority;
  failed validation and cancellation cannot revive expired credentials or expose
  them in continuation data.

* Preserve ordinary tool JSON with list- or object-valued `type` fields, including
  JSON Schema unions, when inspecting media. Prevent the asset-content callback
  from failing with `unhashable type` while retaining real attachment detection.

### ⚠ BREAKING CHANGES

* require Python 3.11 and migrate legacy projects on upgrade

### Features

* add company project packs and authoring CLI ([1f260da](https://github.com/Usefused/harnest/commit/1f260dad38d5188d526b3dafc15dda9415fd700f))
* add compile dependency selections and team pack scaffolding ([32dda66](https://github.com/Usefused/harnest/commit/32dda66a9658ca8d5f7285efd4923c148f3ea6de))
* add optional Threadify business telemetry integration ([d2bd590](https://github.com/Usefused/harnest/commit/d2bd5904f0f6b53eecfe1fa296c1363420bdda7b))
* compile native agents with deduplicated runtime packs ([bef9f73](https://github.com/Usefused/harnest/commit/bef9f7342903f41ca985f7e7820189188d6a268a))
* forward templates through project pack initialization ([8496f2a](https://github.com/Usefused/harnest/commit/8496f2a3142c0681ce5f8e095621bb1adb7b5394))
* require Python 3.11 and migrate legacy projects on upgrade ([9752172](https://github.com/Usefused/harnest/commit/9752172a54c86c1a588f1cee122c71309a05ba65))


### Fixes

* handle structured type fields in asset callbacks ([8592d20](https://github.com/Usefused/harnest/commit/8592d201e8c78290e210581ea2c9c52d4370da81))
* ignore retired agent settings and harden continuation auth ([0647369](https://github.com/Usefused/harnest/commit/0647369585c047699b935ac2e144d7f43908768e))

## [0.23.0](https://github.com/Usefused/harnest/compare/v0.22.0...v0.23.0) (2026-09-22)

### Features

* Add opt-in `Agent(skill_selection=DecisionSkillSelector(...))` for ADK and
  LangGraph. Build batched decisions from visible skill metadata, use the
  existing `SkillContext` for task/state input callbacks, and load only selected
  pinned versions. Support multiple or no selections, typed discovery/error
  fallbacks, bounded requests, and invocation-scoped reuse without sending
  conversation history or skill bodies to the decision provider by default.

* Remove the embedded Studio tab and its browser assets from Playground. Keep
  conversation testing and evaluation editing in Playground; use the standalone
  `harnest studio` for agent authoring and MCP setup. Existing Studio view URLs
  return to the conversation while preserving the selected session.

* Add provider-neutral typed decisions with custom asynchronous providers,
  versioned questions, validated choice/score/probability results, explicit
  routing and threshold policies, bounded evaluation, offline fixtures, and
  privacy-safe telemetry. Publish decision registries through lifecycle/context
  resources and evaluate them with invocation-scoped `context.decisions` in ADK
  and LangGraph. Provider integrations remain optional. Include a runnable Jev
  support-triage example with a pinned SDK/model, explicit offline fixtures,
  and manual-review outcomes for uncertain or failed decisions. Follow Jev
  classification with a configurable LLM reply while preserving the validated
  routing fields internally; offline mode replaces both provider calls with fixtures.
  Keep decision results private by default; opt in with
  `OutputPolicy(decision_results=True)` for separate decision events across
  public output and streaming transports. The Jev example exposes only its reply
  by default. Keep synthetic graph-to-model inputs out of restored conversation
  transcripts in ADK and LangGraph.

* Add reviewed MCP connections and Fused orchestration to Agent Builder Studio,
  sharing the playground's OAuth and Admin backend. Visual controls and Build
  with AI use the same discovery and provisioning plans, with browser-bound
  OAuth, explicit operation selection, revision checks, and private project
  execution credentials. Keep credentials out of model context and source;
  never replay uncertain remote mutations.

* Disable deployment by default behind `HARNEST_ENABLE_DEPLOYMENT=true`. Hide
  Studio's deployment controls and provision CLI help until explicitly enabled;
  enforce the flag for Studio APIs, provisioning, and Go deployment execution.

* Bundle Fused Admin and Fused Auth skills with Studio's compiled builder agent,
  covering real MCP provisioning APIs, service discovery, OAuth/PKCE, and separate
  management and execution credentials instead of invented server packages.

* Connect generated Fused webhook receivers to durable Harnest channel workers.
  Persist admission before acknowledging delivery, isolate agent/actor sessions,
  and queue threaded Slack replies through SDK-scoped Engine execution. Recheck
  allowlists before processing and sending; retain ambiguous execution/delivery
  failures without automatically replaying effects. Include an authenticated
  Slack acceptance agent and PostgreSQL restart/concurrency coverage.

* Bundle Harnest Studio's web server, browser assets, and compiled assistant in
  release CLI artifacts. Start it with `harnest studio`; use the current folder
  by default or select another with `--workspace`. Cache Studio's isolated,
  release-matched runtime and verify packaged launches in CI on Linux, macOS,
  and Windows. Discover nested agent projects recursively from the workspace,
  show relative folder paths in project selectors, and pick up added agents on
  refresh while excluding generated folders, environments, and symbolic links.

* Recover Studio AI proposals from transient model/connection failures with one
  bounded retry. Report specific credential-safe failure categories and a log
  reference instead of attributing every runtime failure to provider setup.
  Let the model correct unavailable tool calls instead of aborting source-reading
  requests, and discard failed private runtimes to clear retained sessions. Include
  existing deployment configuration in initial AI context and keep storage changes
  consistent with deployment dependencies.
  Recover missing skill-reference lookups with bounded corrective feedback, and
  document separate in-memory task storage in the bundled authoring guidance.
  Expose source requests as a native builder tool while retaining Studio's source
  permissions, read limits, and revision-checked proposal review.

* Stop generating resources and scaling blocks in agent config.yaml and remove
  them from the runtime configuration model. Silently ignore existing values,
  including empty, null, or invalid legacy hints, without applying them to server
  settings or Studio deployment discovery. Use harnest-deployment.yaml for
  workload limits and replicas, and server.http for explicit HTTP limits.

* Generate reviewable Studio deployment configuration from agent environment and
  service usage, with editable images, memory/CPU, services, and network settings.
  Ground Build with AI in the deployment schema and authoring guidance; support
  separate multi-document Kubernetes YAML and explain invalid manifest formats.
  Add per-workload host aliases and DNS for local and Kubernetes deployments.

* Run Studio Build with AI through a private compiled Harnest agent grounded in
  the release’s authoring and authentication skills. Production wheels include
  the compiled server; development compiles it on demand. Keep proposal review,
  source-access limits, revision checks, and provider settings intact.

* Delete capabilities from the Agent Builder inspector with a revision-checked
  preview of affected files and possible references. Keep complete source packages
  in project-local recovery storage and restore them from Deleted capabilities
  without overwriting newer files.

* Preserve command-output text selections during polling and add per-line and
  full-output copy controls in Agent Builder.

* Show highlighted line diffs in Agent Builder proposal previews, with added and
  removed lines, original/new line numbers, and expandable unchanged context.

* Clear the Agent Builder prompt when sending, preserve subsequent drafts while
  the model responds, and restore failed submissions when the composer is untouched.

* Reconnect every Agent Builder canvas edge by dragging its line or endpoints,
  with destination validation before source changes. Move tools, MCP connections,
  whole skill packages, subagent branches, and category batches between managed
  agents; reject cycles, root-only assignments, stale edits, and collisions.
  Preserve supporting assets and roll back incomplete moves.

* Group Agent Builder architecture components into expandable categories and
  package folders, with per-project expansion state and direct source access.
  Simplify canvas cards with clean disclosure chevrons and direct edge dragging,
  and provide automatic arrangement while retaining expanded branches.

* Add configurable agent and service provisioning through `harnest provision`
  and the Agent Builder Deploy menu. Run images locally with Docker Compose or
  in an existing Kubernetes/K3s namespace, connect external databases and Redis,
  override dependencies per environment, and retain persistent data during removal.
  Track numbered deployment revisions and optional release labels, pin image
  identities, and roll back successful snapshots with current credential references
  while preventing implicit persistent-service downgrades.
  Guide Studio deployment with a configuration review, readiness progress, local
  endpoint links or Kubernetes port-forward commands, and selectable rollback
  history. Distinguish planned access from running agents and show missing inputs
  before deployment.


* Add an independent local Agent Builder with a Harnest capability palette,
  drag-and-drop canvas, source-backed graph connections, revision-checked code
  editing, and reviewable LLM proposals. Project initialization, capability
  scaffolding, builds, tests, and serving run through the Harnest CLI. Browse local
  folders to open agents or choose new-project destinations, and manage installed
  extensions with catalog search, local/PyPI installation, source configuration,
  and dependency synchronization.
  Let the assistant read related project source when enabled and regenerate edits
  from actual file contents, preserving review and revision checks instead of
  failing when a requested change needs an unselected file.

### Fixes

* Release Docker 0.4.1, Hatchet 0.2.1, and RAG 0.1.2 extension packages with
  Harnest `>=0.21.3,<0.24` compatibility, including the 0.23 series.

* Pass LangGraph agent-node replies and structured results to downstream graph
  nodes instead of leaving the predecessor's input as their output.

* Clarify sensitive-data handling in authentication and incident-triage skills:
  use synthetic credentials for authoring tests, restrict runtime credential
  use to trusted destinations, and omit supplied secrets and personal details
  from triage outputs, tool calls, and specialist handoffs.

* Preserve Agent Builder browser connections across refreshes with an authenticated
  session cookie, provide in-page reconnection, and block project creation until
  the workspace loads to prevent null-path errors.

* Initialize Agent Builder creation fields before opening the dialog and retain
  submitted values independently of dialog changes while initialization runs.

* Allow flat Python subagents during runtime dependency discovery, so agents
  created with `harnest add subagent` can synchronize their environments.

* Connect Studio to Fused with temporary OAuth client credentials, browser consent,
  and PKCE. Configure the Engine URL without a per-user registration key.

### Features

* add decision-based skill selection and streamline Playground ([b76167c](https://github.com/Usefused/harnest/commit/b76167c5447a37caf081fa82c88f94c6d3992d2a))
* add Studio Fused orchestration and durable channels ([6e54093](https://github.com/Usefused/harnest/commit/6e54093e33aaff9b11d77f1680e4fa14bbc87f7c))
* add typed decisions and Jev workflows ([8a39f8e](https://github.com/Usefused/harnest/commit/8a39f8e69a1c3ab2ed3046a265b1609028ba59a3))
* **studio:** bundle visual workspace and agent provisioning ([13bc447](https://github.com/Usefused/harnest/commit/13bc447d7ce86c67a7f4bdf3180cce9735e2482a))


### Fixes

* **extensions:** release packages compatible with Harnest 0.23 ([509eb41](https://github.com/Usefused/harnest/commit/509eb414402fa70b70c86e5324a95cd4ab14adec))
* **oauth:** connect Studio with temporary client credentials ([e2a8db6](https://github.com/Usefused/harnest/commit/e2a8db6d02b1eac8721bf1ed6789f639ced0fa06))

## [0.22.0](https://github.com/Usefused/harnest/compare/v0.21.3...v0.22.0) (2026-09-18)

### Features

* Enable Anthropic prompt caching by default for agents using `LiteLLMModel`:
  Harnest now marks the system instruction and final message with ephemeral
  cache breakpoints before each Anthropic request, without changing OpenAI or
  Gemini behavior. Opt out per model with `LiteLLMModel(..., prompt_cache=False)`.

* Add `MCPClient.from_openapi(...)` to connect directly to an OpenAPI spec
  through a runtime FastMCP bridge, with environment credential references
  and no CLI generation or setup step.

* Add the optional `harnest-fused` Python package to compose multiple OpenAPI
  specifications into one Fused MCP server. Select all operations by default
  or restrict each specification explicitly, provision through `fused-cli`
  during setup, and use a standard MCP client at runtime.

* Add agent-focused Studio inside the playground with graph navigation, subagent
  and capability relationships, source inspection, and local configuration and
  workflow editing through `harnest serve --reload`. Move MCP discovery into
  Studio with connection creation, removal, tool search, and tool selection.
* Add eval suite and case authoring, duplication, metric configuration, and
  reviewable Playground conversation capture. Save native eval files to the
  source workspace and activate them through validated development reload.

* Rework Studio's MCP connections tab to authenticate into Fused with OAuth
  instead of requiring a local `fused-cli` install. Connect a Fused workspace
  by dynamically registering an ephemeral public (PKCE) OAuth client from a
  per-user registration key, then list deployed MCP servers, deploy a new one
  from a pasted `kind: mcp` config, and mint a one-time execution token shown
  once in the Studio. The redirect URI is derived from the served origin;
  configure only the Engine URL and registration key through the
  `HARNEST_FUSED_ENGINE_URL` and `HARNEST_FUSED_OAUTH_REGISTRATION_KEY`
  environment variables.

* Add `harnest init --template` to download a universal `harnest-template-*`
  wheel (by PyPI project, slug, or HTTPS URL) and materialize its inert
  `template/` agent tree. The wheel is never installed, imported, or executed;
  `config.yaml` supplies the framework and mode, and `{{ .Name }}`-style
  placeholders are filled from the target directory.
* Add `harnest template package` to turn an existing agent directory into a
  universal `harnest-template-*` wheel, excluding build, cache, and environment
  state without executing the agent code.
* Let templates declare backing services under a `services:` list in
  `harnest-template.yaml`. `harnest init --template` renders them into a
  localhost-only, digest-pinned `docker-compose.yml` and injects each service's
  `provides` URLs into the scaffolded `config.yaml`; Harnest never starts the
  services or runs template code.

### Fixes

* Align Studio and Evals with the playground theme. Distinguish primary actions,
  secondary controls, navigation, and row utilities; add titled form sections,
  dividers, and separate suite setup, cases, settings, and run results. Keep all
  three workspace tabs in one compact mobile row and reduce unused header space.
* Standardize selects across Playground, Studio, Evals, and forms with shared
  themed option menus, selected checkmarks, keyboard navigation, and viewport-aware
  positioning. Apply the same option styling to the searchable session picker,
  keep its menu inside phone screens, and preserve a readable mobile trigger.
* Record the active Playground workspace and Studio view in the URL so browser
  back and forward follow tab changes, and restore the workspace from the URL
  when the playground loads.

### Changed

* Widen the official Harnest Extensions' supported Harnest range to
  `>=0.21.3,<0.24`, so the Docker, Hatchet, and RAG extensions accept the
  current release and the next minor without claiming support for pre-0.21.3
  hosts.
* Apply the same `>=0.21.3,<0.24` Harnest range to the optional `harnest-fused`
  package.

### Features

* add agent Studio and eval authoring to the playground ([4983ced](https://github.com/Usefused/harnest/commit/4983cedab88f7aad7f406c5a71888bd4e9de672c))
* **mcp:** add runtime OpenAPI clients and Fused integration ([3cdf066](https://github.com/Usefused/harnest/commit/3cdf066f89bfa8459144bde84cc31dd24e3e411d))
* **studio:** Fused OAuth-backed MCP connections ([3871638](https://github.com/Usefused/harnest/commit/38716382c05b8c79ea28cd779afcabaf173c7fe2))
* **studio:** return to MCP view after connect and offer fused-cli token command ([e9e0ff2](https://github.com/Usefused/harnest/commit/e9e0ff205d638ed4cdf94a8ece0d74d1bc218684))
* **studio:** structured MCP creation with per-operation selection ([68cc479](https://github.com/Usefused/harnest/commit/68cc4794d0a2fb16916bf1980bec4dc7d9dd5a56))

## [0.21.3](https://github.com/Usefused/harnest/compare/v0.21.2...v0.21.3) (2026-09-15)

### Fixes

* Fix the checked-in MCP agent example to use explicit OpenAI-compatible model
  configuration. Declare AnyIO directly for MCP transport and subscription deadlines.

### Fixes

* update MCP example model and declare AnyIO dependency ([1af838e](https://github.com/Usefused/harnest/commit/1af838e022412581add32715b71b474887fb3e65))

## [0.21.2](https://github.com/Usefused/harnest/compare/v0.21.1...v0.21.2) (2026-09-15)

### Fixes

* Expose MCP resource and prompt tools to models only when the server advertises
  that capability and the client allows it. Keep inspection and all governed
  developer operations available through `context.mcp` without extra model tools,
  with structured results in both ADK and LangGraph.
  Keep ADK helper schema names aligned with their registered namespaced names.

### Fixes

* **mcp:** expose only advertised model capabilities ([faea73b](https://github.com/Usefused/harnest/commit/faea73bcc6ebf5fe866299890d5623e8ffc4fcac))

## [0.21.1](https://github.com/Usefused/harnest/compare/v0.21.0...v0.21.1) (2026-09-15)

### Fixes

* Prevent MCP subscription shutdown from hanging on Python 3.10 when a
  notification or handler completes concurrently with cancellation. Preserve
  startup, idle-probe, and handler deadlines.

### Fixes

* **mcp:** preserve subscription shutdown cancellation on Python 3.10 ([d780a2e](https://github.com/Usefused/harnest/commit/d780a2eb8528016d31c9fcb22380c9a312a7a359))

## [0.21.0](https://github.com/Usefused/harnest/compare/v0.20.0...v0.21.0) (2026-09-15)

### Features

* Discover MCP resources, URI templates, and prompts through `context.mcp`,
  model-accessible retrieval tools, `harnest mcp inspect/read/prompt`, and the
  local development playground. Apply client permissions, explicit allowlists,
  pagination, and content limits without promoting remote prompts to instructions.
* Add opt-in MCP resource subscriptions with async handlers, latest-value reads
  on startup/reconnect, bounded retry, and runtime-owned shutdown. Support SDK 1.x
  resource subscriptions and explicit HTTP `subscriptions/listen` streams.

### Fixes

* Avoid A2A cancellation errors when task recovery cancels the same durable wait
  first; verify committed cancellation and handle concurrent checkpoint arming.
* Restore MCP HTTP discovery, resource reads, and subscription startup on Python
  3.10 while preserving total request deadlines and stream cleanup.
* Prefer MCP `2026-07-28` HTTP discovery for CLI inspection, agent tools,
  resources, and prompts instead of hiding capabilities behind the SDK 1.x
  compatibility handshake. Preserve initialized-server fallback without replaying tool calls.
* Allow `harnest.mcp` to be imported before `harnest.agent` in standalone code.
* Let verified PyPI Harnest Extensions synchronize successfully when their wheel
  metadata repeats Harnest or compiler-owned runtime dependencies. Materialized
  projects now retain only extension-owned requirements, and the published RAG
  package is classified as an official Fused extension.

### Features

* **mcp:** add protocol-aware discovery, resources, and subscriptions ([4e9922c](https://github.com/Usefused/harnest/commit/4e9922c58ba576bcb34bc1341e30524480adef1c))


### Fixes

* **a2a:** converge concurrent durable task cancellation ([98016bf](https://github.com/Usefused/harnest/commit/98016bf2c780d5fa835f5e6cb42780e468e54426))
* **mcp:** preserve HTTP timeout support on Python 3.10 ([1cd5ce6](https://github.com/Usefused/harnest/commit/1cd5ce6543a60f99af8678c88c20de2ecb6d3d4e))
* support published extension runtime dependencies ([d6acfc7](https://github.com/Usefused/harnest/commit/d6acfc7e44d0623ddcd60a6886ddaf436b29070c))

## [0.20.0](https://github.com/Usefused/harnest/compare/v0.19.0...v0.20.0) (2026-09-15)

### Features

* Add `harnest add mcp` for safe Streamable HTTP and SSE connection scaffolding.
  Users choose the token environment variable, destination HTTP header, and
  value prefix without passing or persisting the secret itself. Reject embedded
  URL credentials and MCP files that advanced-mode projects would ignore.

### Fixes

* Make `harnest doctor [AGENT_DIR]` detect the agent's framework and inspect its
  synchronized environment instead of assuming ADK in the shared runtime.
  Outside an agent, check core dependencies unless `--framework` is specified.
  Add discoverable response examples and schemas to OpenAPI and a curl quickstart
  to the API docs, including session reuse and streaming.
  Expose equivalent JSON/YAML OpenAPI resources through `/agent` and startup
  URLs. Let `server.openapi: false` disable both specs, documentation pages,
  and their playground/discovery links without disabling the agent API.

### Changed

* Default the agent HTTP port to `1907` in the CLI, runtime, new agent cards,
  and examples. Explicit configured ports and `--port` overrides are unchanged.

### Features

* improve agent setup and serving ([eefab47](https://github.com/Usefused/harnest/commit/eefab47d5a0f7f5e1553eb534b2d7ff423d4bb46))

## [0.19.0](https://github.com/Usefused/harnest/compare/v0.18.3...v0.19.0) (2026-09-15)

### Features

* Add the official PostgreSQL RAG Harnest Extension with typed chunk, query,
  hit, embedder, chunker, and backend contracts; atomic document replacement;
  audited mutations; tenant-scoped keyword, vector, and hybrid retrieval; and
  bounded in-memory development support. Additional datastore extensions can
  implement the same lifecycle-owned `RAGBackend` contract.

* Add explicit, async long-term memory under `harnest.memory`, `context.memory`,
  and `lifecycle.storage.memory`. Support PostgreSQL, Redis, and custom providers
  with application/user isolation, namespaces, literal text search, bounded
  pagination, revision-fenced writes, expiry, deletion, and provenance. Memory
  is opt-in: no automatic extraction, model calls, or prompt injection. Ship
  provider conformance tests and connection-configuration documentation.
  Preserve lossless Redis metadata, report uncertain write acknowledgements
  without automatic replay, and provide trusted-provider-only namespace/user
  erasure and bounded expiry cleanup. No cleanup HTTP routes or generated tools
  are exposed. Verify model-selected tools and real database crash recovery.

* Let Agent Desktop attach immutable Agent Plugin ZIP snapshots when it creates
  a managed-agent session. Restore the bounded snapshots from session storage,
  expose plugin skills and remote HTTP/SSE MCP servers in ADK and LangGraph,
  and reject URL sources, unsafe archives, mutable session changes, and dynamic
  stdio execution without a sandbox boundary.

### Fixes

* Render playground agent replies as safe Markdown, including streamed responses
  and restored sessions. Keep playground assets and the parser in the local CLI,
  outside production runtime wheels and compiled agents; deployed launchers no
  longer expose the playground by default. Local `harnest serve` retains the UI
  and honors `server.playground.enabled: false`.

* Remove the Procrastinate task/cron backend, implicit PostgreSQL fallback, and
  queue-library dependency injection. Queued tasks require an explicit
  `lifecycle.storage.tasks` provider; recurring work also requires the same
  provider under `lifecycle.storage.cron`. Report actionable setup errors and
  document shared connection configuration. Existing deployments must drain
  old work before switching storage and recompiling; old queue data is not migrated.

* Keep external continuations attached to an active WebSocket so later live
  cancellation reaches durable provider ownership. Resume attached ADK tool
  frames before returning to the model loop, and await restart-safe provider
  verification before cross-replica ADK fallback.

* Harden release publishing by requiring reviewed `main` ancestry and immutable
  action revisions, sanitize authentication-provider failures before logging,
  and keep response and session polling identifiers out of exported HTTP spans.

### Changed

* Align the independently versioned official extensions with the current
  Harnest Extension structure. Prepare Docker extension `0.4.0` and Hatchet
  extension `0.2.0` for Harnest `>=0.18,<0.23`, publish provider-specific
  documentation metadata, and remove stale Runtime Plugin terminology. Prepare
  RAG extension `0.1.1` for the same Harnest range, with its expanded PyPI guide
  and an explicit distinction
  between retrieval knowledge and Harnest long-term memory. The Harnest core
  version is unchanged.

* Rename same-process executable Runtime Plugins to Harnest Extensions across
  source layout, Python APIs, CLI discovery, runtime ownership, and compiled
  manifests. `plugins/` now unambiguously contains declarative Agent Plugins;
  executable packages use `extensions/<name>/extension.yaml`, `extension.py`,
  and `harnest.extensions`. Project schema 6 lets `harnest upgrade` preview and
  apply the directory, manifest, singleton, distribution-name, dependency, and
  authored-import migration while leaving `plugin.json` packages untouched.
  Remove the manifestless `plugins/<name>/{mcp,skills}` compatibility loader so
  every package under `plugins/` must now follow the Agent Plugins standard.
  Harnest Extensions now project tools, MCP, skills, subagents, and lifecycle
  content only from validated package-relative paths declared by
  `extension.yaml` `contributes`; installation still copies the package intact,
  and upgrade makes formerly inferred Runtime Plugin folders explicit.

* Move the human-approval API from `harnest.approval` to
  `harnest.agent.approval`, alongside the agent tools it protects. Remove the
  old root module and teach `harnest upgrade` to rewrite authored imports and
  qualified access to the new namespace.

### Features

* add dynamic agent plugins and extension packages ([0959a0b](https://github.com/Usefused/harnest/commit/0959a0bb2e104445be01e32c6bfeac149581bbb3))
* add explicit durable memory with scoped provider cleanup ([a4304cc](https://github.com/Usefused/harnest/commit/a4304cc6343c1a87cc0768f2a0c31f1812a8133d))
* add PostgreSQL RAG extension ([aff613c](https://github.com/Usefused/harnest/commit/aff613c53e101fb8e6f750e2ba48f08a30427017))


### Fixes

* harden live continuations and release safety ([f41e6cf](https://github.com/Usefused/harnest/commit/f41e6cf99a2ea90b63826f2b71f74c50a81efd9a))
* render playground Markdown and exclude UI from deployments ([2be254f](https://github.com/Usefused/harnest/commit/2be254f980e593c2ef0a4861c3d189ff08988c05))
* support PostgreSQL memory locks on Python 3.10 ([7eaee7d](https://github.com/Usefused/harnest/commit/7eaee7d338321e6ad96c749ff09dfeda4961e3c8))
* widen official extension Harnest compatibility ([4239e05](https://github.com/Usefused/harnest/commit/4239e052e61b385d34cca9b9933d33124a508972))

## [0.18.3](https://github.com/Usefused/harnest/compare/v0.18.2...v0.18.3) (2026-09-11)

### Fixes

* **Models:** Fix provider-specific defaults by using `LiteLLMModel.from_openai_environment()` and a generic OpenAI-compatible API contract. Configure `OPENAI_MODEL` and `OPENAI_BASE_URL` explicitly; Harnest no longer selects a vendor endpoint or GPT model. New agents, examples, judges, and simulators share this configuration, with optional `OPENAI_API_KEY` authentication. Remove `OllamaModel`; existing agents must migrate their imports and endpoint settings.

### Fixes

* use generic OpenAI-compatible model configuration ([a2a8be0](https://github.com/Usefused/harnest/commit/a2a8be04fdbe21071a21d29f1a1f3044c000892a))

## [0.18.2](https://github.com/Usefused/harnest/compare/v0.18.1...v0.18.2) (2026-09-09)

### Fixes

* Exclude provider reasoning and intermediate response chunks from ADK judge
  verdict parsing, including rubric evaluations for ADK and LangGraph agents.
  Preserve the final answer, provider configuration, and authored model output.

### Fixes

* parse only final judge responses in evaluations ([10205eb](https://github.com/Usefused/harnest/commit/10205eb69b3b1500f0247e14e69aa49d1c7eb8fb))

## [0.18.1](https://github.com/Usefused/harnest/compare/v0.18.0...v0.18.1) (2026-09-09)

### Fixes

* Make model context and token budgets controllable through opt-in per-agent
  policies for managed ADK and LangGraph agents. Support observation, explicit
  limits, configurable history and tool-text reductions, custom strategies,
  and trusted invocation overrides while preserving stored transcripts.

### Fixes

* make token utilisation configurable and opt-in ([c839c54](https://github.com/Usefused/harnest/commit/c839c543f64882f7731958babee8e46e309dbc3f))

## [0.18.0](https://github.com/Usefused/harnest/compare/v0.17.0...v0.18.0) (2026-09-09)

### Features

* Default newly scaffolded agents, SubAgents, the helpdesk example, and implicit
  evaluation judges/simulators to Ollama instead of OpenAI. Add
  `OllamaModel.from_environment()` with `OLLAMA_MODEL`, `OLLAMA_BASE_URL`, and
  optional `OLLAMA_API_KEY`; retain explicit OpenAI configurations. The default
  `qwen3.5:cloud` uses Ollama's cloud service through its local daemon. Preserve
  configured Ollama transports across framework and evaluation adapters.

* Add database-neutral durable Task and cron storage contracts, selected through
  `lifecycle.storage.tasks` and `lifecycle.storage.cron`. Harnest owns execution,
  retries, lease renewal and continuation recovery; providers atomically claim
  work and commit scheduled occurrences. Bundle the `harnest_postgres` and
  `harnest_redis` import packages in Harnest's matching runtime wheel, with no
  separate provider installation or PyPI dependency. Keep database drivers in
  optional/framework extras. Include an in-memory test provider and reusable
  conformance tests for custom databases. Explicit providers do not load
  Procrastinate; existing applications retain the legacy backend until they
  explicitly switch after draining their existing work.

### Fixes

* Create owner-scoped cron occurrence sessions before task execution acquires
  their leases, so scheduled tasks run with PostgreSQL, Redis, or custom session
  stores after restart without resetting session state on retries.

* With explicit Task storage, reconcile removed and retargeted static schedules,
  preserve cancellation across recovery, and isolate worker startup from the
  caller's invocation permissions.

### Features

* add portable durable task and cron storage ([69af6b9](https://github.com/Usefused/harnest/commit/69af6b9daa40be9eea2e17d36a95cfa0d4eeb0dd))
* bundle database providers with the Harnest runtime ([397334c](https://github.com/Usefused/harnest/commit/397334ccd3bc38a100ca8ae3b4c5407391a23168))
* default agents and evaluations to Ollama ([22367ac](https://github.com/Usefused/harnest/commit/22367ac0023a746da9a82b7f595f05deb16ac284))

## [0.17.0](https://github.com/Usefused/harnest/compare/v0.16.0...v0.17.0) (2026-09-08)

### Features

* Add durable, user-owned recurring Task schedules through `harnest.cron`.
  Managed runtime code can create, get, list, update, pause, resume, cancel, and
  delete schedules that target compiled Tasks. Schedule access is scoped to the
  active user, uses idempotent caller keys, and runs on the existing UTC Task
  backend in long-lived serving processes.

### Features

* add user-owned dynamic cron jobs ([72a5cd2](https://github.com/Usefused/harnest/commit/72a5cd21c641ea2ec1c38a5c124d086e74532191))
* organize authoring APIs by namespace ([fd77242](https://github.com/Usefused/harnest/commit/fd77242d93a03b91131013f5b21aff77a7a76158))

## [0.16.0](https://github.com/Usefused/harnest/compare/v0.15.0...v0.16.0) (2026-09-07)

### Fixes

* Keep direct `harnest compile` independent from pytest so the command runs in
  the intentionally lean production dependency profile.

### Changed

* Add an explicit `harnest init --minimal` profile that emits only runnable core
  files. Build it up safely with `harnest add tool`, `subagent`, `task`,
  `lifecycle`, or `context`; additive scaffolds recreate optional folders,
  validate framework ownership, and never overwrite existing resources.
  `harnest test` now treats an absent optional test folder like an empty suite.

* Make Harnest features explicit public namespaces instead of flattening their
  classes, decorators, and functions onto `harnest`. Agent and tool contracts
  now live together under `harnest.agent`; there is no `harnest.tool` public
  module. Make `harnest.lifecycle` and `harnest.context` first-class module
  namespaces. Lifecycle hooks now use grouped paths such as
  `lifecycle.storage.sessions` and `lifecycle.agent.before`, while context
  providers use `@context.provider(...)`. Remove the same-named facade objects
  and flat lifecycle aliases; `harnest upgrade --apply` splits existing root
  imports across their owning domains, moves old tool imports to
  `harnest.agent`, and rewrites decorator paths with a backup.

* Make every generated folder `_README.md` state whether the folder is
  optional, explain when it can be deleted, and include a minimal example of
  the code or configuration the folder owns. Advanced-mode guides also call
  out folders that Harnest does not discover.

* Prepare Docker extension `0.3.0` with bounded multi-container topologies,
  extension-owned bridge networks, internal DNS aliases, service readiness,
  per-container budgets, reverse-order cleanup, and privacy-safe lifecycle logs
  and traces carrying `harnest.extension.name=docker`. Replace raw
  retention-scope strings with `DockerScope`. Prepare Hatchet extension `0.1.1`;
  both packages target Harnest `>=0.15,<0.16`.

### Features

* add Docker service topologies ([2e01dae](https://github.com/Usefused/harnest/commit/2e01dae63bde133cd5e2470167ba69b42da016bd))


### Fixes

* keep compile independent from pytest ([ab521ac](https://github.com/Usefused/harnest/commit/ab521ac702d4a8018cee8fd222d9ac4c2950b04b))

## [0.15.0](https://github.com/Usefused/harnest/compare/v0.14.0...v0.15.0) (2026-09-07)

### Features

* Cache validated `harnest serve` artifacts by authored bundle and managed
  compiler identity. Reuse unchanged generations without importing the agent
  graph again, and remove superseded compiled generations asynchronously only
  after a replacement is published successfully. Lease managed environments
  across `compile`, `test`, `run`, and `serve`, and asynchronously reclaim old
  unleased dependency fingerprints instead of accumulating them indefinitely.
  Keep the managed Python compiler warm during `harnest serve --reload` so
  source changes reuse imported Harnest and framework dependencies while still
  producing and validating a fresh immutable generation. Split the lean
  production runtime, shared development, and eval dependency profiles into
  independent environments and locks; reserve the runtime profile for
  `compile`, let `serve`, `run`, and ordinary tests share development tooling,
  omit Google ADK's Kubernetes-backed extension bundle, and install MCP
  adapters only for authored MCP clients.

* Let `OutputPolicy` independently suppress public tool activity, provider
  thinking, and model/provider metadata across every neutral transport.
  Thinking remains private by default; tool activity and normalized metadata
  remain visible unless explicitly suppressed. `OutputPolicy` is now
  keyword-only and requires booleans for binary disclosure controls plus
  `AgentMetadataMode` for normalized-versus-raw metadata; the former string
  policy values are no longer accepted. `harnest upgrade --apply` migrates
  released string and positional forms to the strict contract.

* Add `server.agentPrincipal: required` so security-sensitive deployments can
  reject custom `AgentInvoker` routes that omit a principal before any session
  or invocation state is created.

* Add Hatchet `run_and_wait(...)`, which verifies durable continuation support
  before submitting an external run. Persist versioned private permission-name
  snapshots for external continuations in memory, PostgreSQL, and Redis, then
  reconstruct fresh Agent Runtime Principals when another replica resumes the
  wait without persisting opaque principal identity or credentials.

### Fixes

* Accept only universal `py3-none-any` PyPI wheels for Harnest Extensions so a
  platform- or ABI-specific artifact cannot be selected for the wrong host.

### Features

* harden runtime and development workflows ([0e1ddd1](https://github.com/Usefused/harnest/commit/0e1ddd1e6e58050a066bc09bfd6608c2af2a9c05))
* migrate output policies on project upgrade ([bfa1da2](https://github.com/Usefused/harnest/commit/bfa1da253cfb0ab5247d788cbccc1180baff6fd8))


### Fixes

* install extension build backend in CI ([c06ea06](https://github.com/Usefused/harnest/commit/c06ea06d7240173ee9e2f4fb39685ec1fd314ba9))
* isolate production compile dependencies ([fa9e815](https://github.com/Usefused/harnest/commit/fa9e815032d4fc38e5f76ff3a7ea50397946e65f))


### Refactoring

* remove stale test profile compatibility ([36ed82e](https://github.com/Usefused/harnest/commit/36ed82e5dc7e944d75c5a3a9b720bbd7b33dea3e))

## [0.14.0](https://github.com/Usefused/harnest/compare/v0.13.0...v0.14.0) (2026-09-05)

### Features

* Emit provider-exposed ADK reasoning and LangGraph reasoning blocks as
  portable `thinking` events, and normalize agent or graph-node lifecycle into
  `agent_activity` events. Centralize provider-reported model, provider, finish
  reason, and exact input/output/total token counts in typed `agent_metadata`
  events, aggregate usage on completed responses, and allow an explicit
  `OutputPolicy(agent_metadata="raw")` opt-in for JSON-safe native metadata.
  Carry these events and optional agent attribution through local responses,
  JSON, SSE, WebSocket, streaming A2A tasks, privacy-safe traces, and the
  playground without treating reasoning as final answer text. Raw metadata is
  excluded from traces and remains disabled by default. Persist a bounded,
  versioned public completion snapshot before a durable run becomes terminal so
  any replica can return the same per-call metadata, aggregate usage, caller
  metadata, and structured result. Raw provider metadata remains ephemeral
  unless `persist_raw_agent_metadata=True` is also explicitly selected.

* Add invocation-scoped, default-deny `AgentRuntimePrincipal` grants for server,
  client-hosted, and MCP tools. When a principal is active, capabilities without
  a permission tag are unavailable. Custom HTTP routes and local agent sessions
  can pass `agent_principal=` after application authentication; nested calls
  inherit or narrow grants, queued tasks reconstruct them from private durable
  state, and cron-originated agent calls without explicit authority start with
  no capabilities. ADK and LangGraph omit unavailable capabilities where Harnest
  owns the model boundary and recheck Harnest-owned capabilities before
  execution. Managed topologies fail before startup when Harnest cannot
  guarantee complete projection; advanced-mode enforcement is best effort and
  does not rewrite user-owned graph or tool wiring.

* Make every neutral HTTP, SSE, and WebSocket response pollable through
  `GET /responses/{id}` within its exact user and session scope. Live clients
  can now submit `approval.decision` on the active WebSocket and receive an
  `approval.resolved` acknowledgement before execution resumes; the existing
  HTTP approval endpoint remains available as a fallback. Managed runtimes
  retain completed response envelopes durably when backed by `HarnestStore`,
  while advanced custom runtimes provide best-effort process-local recovery.

* Add provider-enforced sandbox network policies for no-network,
  unrestricted, and exact-host allowlist modes, with optional destination-port
  and private-network controls. Require portable providers to declare typed
  enforcement capabilities and fail closed before execution when a requested
  guarantee is unavailable. Add `sandbox.provider` authority for Harnest
  Extensions that implement these providers.

* Add `harnest plugins install SOURCE --project AGENT_DIR` for safely installing
  reviewed local Agent Plugins 1.0 packages. Validate manifests without running
  package code, reject links and special files, stage copies atomically, and
  require `--force` for explicit replacement. Keep Harnest Extension discovery
  under the separate `harnest extensions` namespace.

* Add `harnest extensions init NAME` and `harnest extensions install SOURCE
  --project AGENT_DIR` workflows for local source trees or verified public PyPI
  wheels. Validate and materialize packages without importing their code, pin
  downloaded releases through extension-owned dependency metadata, preserve
  packaged root READMEs, and install through staged replacement. Collect the
  Fused-maintained Docker and Hatchet packages under `official-extensions/`,
  with substantive PyPI descriptions, isolated tests, buildable wheels,
  explicit official-project detection, and token-free PyPI Trusted Publishing.

* Resolve the embedded Harnest wheel, framework, project, Harnest Extension,
  task, and transitive dependencies into one committed, hash-verified
  `harnest-runtime.lock`. Install only from that resolution and make frozen sync
  reject missing or source-stale locks before dependency installation.

### Changed

* Make `harnest env sync` maintain an IDE-discoverable `.venv` link to the
  current managed environment. Retarget the link atomically after dependency
  changes, recreate it on cached syncs, and preserve user-owned `.venv` paths
  with the exact managed interpreter as a fallback.

* Declare the complete Python runtime as a PEP 561 typed distribution and add
  IDE-visible documentation and annotations to every reviewed public callable.
  Ship editor stubs for the official Docker and Hatchet extension namespaces.
  The release gate now verifies the typed marker, metadata, signatures, hover
  documentation, and extension stubs in the embedded wheel's public API.

* Remove the built-in `Sandbox.container()` API and Docker SDK dependency from
  Harnest core. Install `harnest-extension-docker` and use
  `harnest.extensions.docker.docker.sandbox(...)` instead. Docker extension
  `0.2.0` now owns container startup, identity-scoped reuse, budgets, network
  modes, deadlines, bounded output, and cleanup behind the provider-neutral
  `Sandbox.provider(...)` contract.

### Fixes

* Serialize concurrent framework-state and application-data writes on each
  PostgreSQL session lease so asyncpg never receives overlapping commands on
  one connection. Add optional `lease_pool_options` to isolate long-lived
  session lease connections from checkpoint and other short store operations.

* Harden both official extensions and their release path. Bound Docker daemon
  calls by the all-in sandbox deadline, preserve phase-specific startup failures,
  use a separate bounded cleanup window, disable image-defined health checks,
  and label managed containers. Bound Hatchet JSON payloads, disable implicit
  dotenv discovery, cap recovery-client concurrency, and retain durable waits
  with backoff across transient provider outages. Pin publishing actions to
  reviewed commits and reject extension release tags outside `main` history.

* Support operator-configured SOCKS proxies in Harnest-owned MCP HTTP clients
  while preserving standard environment proxy inheritance. Keep proxy URLs and
  credentials out of client-construction diagnostics.

### Features

* add agent runtime principals ([c88822d](https://github.com/Usefused/harnest/commit/c88822d8628af0245f63dd229a72af0c2cc1a69c))
* complete Python SDK typing ([8cdd1f9](https://github.com/Usefused/harnest/commit/8cdd1f9ccfdea25abe8c1eaf7406753ad95d8066))
* **extensions:** add official Hatchet extension ([3677e87](https://github.com/Usefused/harnest/commit/3677e87ff9c8535d8f8553701a46eb8972f095c4))
* extract official sandbox extensions ([ecaf74f](https://github.com/Usefused/harnest/commit/ecaf74f8d33b6c6ff9e801a3b0e5fd6b1d6a173f))


### Fixes

* **extensions:** keep Hatchet install layout valid ([4174d1c](https://github.com/Usefused/harnest/commit/4174d1c6acce4522cd23c03dbcb7d189cef1250f))
* harden agent principal projection ([c886212](https://github.com/Usefused/harnest/commit/c886212ac49c797855b45a77272af8c395235820))
* isolate and serialize postgres session leases ([a65e8b4](https://github.com/Usefused/harnest/commit/a65e8b4458d8e72eb35f42fdc4429ca88d7ab3ec))
* persist task grants and clarify extension limits ([382cd81](https://github.com/Usefused/harnest/commit/382cd81d17105132e68ff3b16690c2387b23e9f9))
* propagate agent principal authority ([a728583](https://github.com/Usefused/harnest/commit/a7285836c447714958aaf0956eb9699530a974e2))

## [0.13.0](https://github.com/Usefused/harnest/compare/v0.12.1...v0.13.0) (2026-09-04)

### Fixes

* Group public Python imports under their domains: authentication, HTTP, server
  configuration, tools, MCP, models, lifecycle, context, runtime, assets, and
  storage. Preserve existing imports and type identity; add `lifecycle.coverage`
  and update authoring examples to avoid implementation-module imports.

* Expose sandbox scopes through `from harnest.sandbox import control`, with
  `control.execute(...)`, `control.cleanup(...)`, and `control.current()`.
  Add `control.cleanup(timeout_seconds=5)` for provider resource release after
  cancellation or invocation revocation. Require a finite cleanup deadline, block
  new sandbox execution inside cleanup, and use its remaining budget for built-in
  Docker removal requests.

* Isolate recoverable nested sandbox helper failures and local timeouts to the
  failed scope and its descendants, so callers can catch them without cancelling
  healthy outer or sibling work. Explicit cancellation and managed-context
  revocation remain call-wide.

* Add a hardened Chrome browsing sandbox example with an explicit host allowlist,
  pinned Playwright image, fresh-container scope, and bounded resources.

### Features

* expose stable public APIs and scoped sandbox cleanup ([c85daed](https://github.com/Usefused/harnest/commit/c85daed65ea7ec6490391870462744d4e734aafe))

## [0.12.1](https://github.com/Usefused/harnest/compare/v0.12.0...v0.12.1) (2026-09-04)

### Fixes

* Keep nested sandbox helper timeouts local to their scope instead of permanently
  shortening the outer operation's deadline. Preserve absolute ancestor limits,
  worker deadlines, shared cancellation, and managed-context revocation.

### Fixes

* scope nested sandbox deadlines without shortening outer operations ([e39cc92](https://github.com/Usefused/harnest/commit/e39cc922f5742a377e9868cf7a1b07141d2a7c42))

## [0.12.0](https://github.com/Usefused/harnest/compare/v0.11.1...v0.12.0) (2026-09-04)

### Changed

* Load Agent Plugins 1.0 packages from `plugin.json`, with independently optional
  skills and declarative `mcp.json`. Map portable MCP servers into ADK and
  LangGraph with bounded validation, isolated component failures, safe path and
  origin handling, and persistent per-installation `PLUGIN_DATA` across reloads.

* Separate reusable Harnest Extensions in `extensions/<name>/` from application
  hooks and factories in `lifecycle/`; Agent Plugins remain in `plugins/`.
  Add `extension.yaml`, `extension.py`, `Extension`, `ExtensionContext`, and
  `context.extensions`, with backed-up, collision-checked `harnest upgrade`
  migration and legacy runtime-plugin compatibility. Update generated projects,
  dependency discovery, and extension search without changing runtime ownership.

- Lock the resolved framework version in `harnest.lock` after environment sync, enforce it during installation and compilation, and preserve it through schema upgrades.
- Remove `Agent(sandbox=...)`; use named `sandboxes=[...]` grants and authored tools on both frameworks.
- Run container sandboxes through a framework-independent Docker provider with explicit execution/invocation/session scopes, bounded container reuse, CPU/memory/process/scratch budgets, non-root read-only execution, and typed execution status. Scratch is cleared after every call.
- Continuously test pinned, minimum, and latest-compatible ADK/LangGraph dependencies, including shared evaluations and real Docker isolation.

### Features

* Opt into WebSocket serving with `server.live: true` in `config.yaml`. New
  projects default to HTTP/SSE only; legacy server files retain live access
  unless disabled. Disabled live transport rejects native and custom WebSocket
  handshakes and is unavailable in playground transport selection.

* Configure standalone serving through an optional `server` section in
  `config.yaml`, with defaults for omitted settings. New projects and upgrades
  no longer create `server.yaml`; existing files remain supported, while
  conflicting inline and legacy settings fail before agent code loads.

### Fixes

* Accept composed FastAPI HTTP routers on versions that retain included-router
  wrappers. Validate fully prefixed paths at every include depth while retaining
  reserved-path, duplicate-endpoint, and unsupported-route protections.

### Features

* support portable agent plugins and harden application runtime ([6041858](https://github.com/Usefused/harnest/commit/6041858e9eb018468c690778f8e3acfb5f17b6ce))

## [0.11.1](https://github.com/Usefused/harnest/compare/v0.11.0...v0.11.1) (2026-09-04)

### Fixes

* Establish managed invocation context for native ADK CLI and playground
  evaluations so skill tools and session-aware callbacks can run. Keep eval
  sessions separate from live sessions, preserve runtime capability ownership,
  and explain unscored execution errors separately from task-quality failures.
  Revoke context on cancellation and early stream closure; reject unsafe native
  legacy-workflow `before_run_callback` replacement responses with repair guidance.

## [0.11.0](https://github.com/Usefused/harnest/compare/v0.10.1...v0.11.0) (2026-09-03)

### Features

* Support framework-neutral sandbox providers on managed ADK and LangGraph,
  with multiple named `sandbox/<name>.py` declarations explicitly assigned through
  each agent's `sandboxes` allowlist and called from authored tools through
  `context.sandboxes`, with provider request/result metadata and lazy Docker
  execution. Assignments do not expose automatic model tools. Folder discovery never grants access;
  subagents declare their own permissions. Preserve explicit legacy
  `Agent(sandbox=...)` and native ADK provider compatibility;
  isolation and CPU/memory limits remain provider-owned.
* Fill guide-only managed project folders with opt-in code samples when using
  `harnest init --example` on ADK or LangGraph. Samples remain ignored until
  renamed, including native-format skill, plugin, and eval examples; preserve
  the default agent and storage code without adding redundant examples.
* Return a complete structured JSON eval result from `harnest test --evals` by
  default, and add `--eval-output FILE` for atomically writing the same result
  to a selected file, including full case, invocation, metric, rubric, and
  session details. Continue through independent scored suite failures, retain
  partial results and redacted error details for infrastructure failures, and publish a
  versioned result schema.
* Standardize generated agents and implicit eval judge/simulator models on
  `OPENAI_MODEL`, `OPENAI_API_KEY`, and `OPENAI_BASE_URL`, including custom
  OpenAI-compatible endpoints. Add `LiteLLMModel.from_openai_environment()`;
  explicit eval model overrides and native-provider connectors remain supported.
* Reuse an agent's explicit LiteLLM transport, custom authentication, and
  lifecycle hooks for compatible eval judges and text user simulators in CLI
  and playground runs. Preserve eval model overrides, reject ambiguous client
  choices, and keep borrowed clients under their original runtime ownership.

### Fixes

* Explain feature-folder authoring errors in plain language, including the
  expected layout, missing Python declarations, and concrete steps to repair
  misplaced files or keep unused examples out of discovery.
* Harden container sandbox execution with host-side deadlines, bounded streaming
  stdout/stderr (1 MiB by default, configurable with `max_output_bytes`),
  cancellation-aware admission, and failed-start cleanup. Reject revoked
  invocation contexts instead of falling back to anonymous execution; discard
  aborted containers before reuse. Stop detached processes between successful
  calls while preserving files, without adding session isolation or CPU/memory limits.
* Continue ADK sandbox model turns after successful code execution when the
  provider returns `STOP`, preserving genuine empty-response failures and
  native retry behavior instead of ending without a final answer.
* Preserve explicitly supplied provider SDK clients and nested `model_kwargs`
  credentials in LangGraph model calls and evaluation transport discovery.
* Keep long tool identifiers and payloads inside the playground layout, reveal
  complete identifiers on expansion, and wrap large tool results on desktop
  and mobile.

### Features

* add tool-invoked sandbox capabilities and authoring examples ([508f55b](https://github.com/Usefused/harnest/commit/508f55bd69d198bb64a231837ef7c8ef6118d672))
* improve evaluation results and model transport configuration ([117471a](https://github.com/Usefused/harnest/commit/117471a3428790ffdd7979ff799cc3596c68d9e1))

## [0.10.1](https://github.com/Usefused/harnest/compare/v0.10.0...v0.10.1) (2026-09-01)

### Fixes

* Route A2A cancellation through durable task ownership after the originating
  process-local A2A producer has finished.

### Fixes

* **a2a:** route durable task cancellation ([108f86e](https://github.com/Usefused/harnest/commit/108f86e986127cda5aedf35f5cefffabc5400ee9))

## [0.10.0](https://github.com/Usefused/harnest/compare/v0.9.0...v0.10.0) (2026-09-01)

### Features

* Add bidirectional A2A 1.0 support: authored HTTP+JSON and JSON-RPC bindings
  now expose direct messages, streamed and asynchronous tasks, scoped task
  lookup/listing, cancellation, subscriptions, and approval continuations. Add
  a lazy outbound client plus `RemoteAgent` graph/tool adapters with explicit
  streaming, polling, credential, timeout, and network-authority policy. A2A
  task snapshots now use the configured Harnest Memory, PostgreSQL, or Redis
  store. With a durable store, `@task` waits recover, reconcile, subscribe, and
  cancel through the same owner-scoped run, continuation, and Procrastinate
  task state across process restarts and replicas, and cancellation responses
  retain their terminal state after the A2A event queue has drained.
* Preserve A2A Agent Card icons, extensions, security schemes and requirements,
  and JWS signatures through strict bundle loading and compilation.

### Fixes

* Include the task runtime in the `all` development extra so the documented
  full quality gate can exercise compiled tasks against PostgreSQL.

### Features

* **a2a:** add durable task support ([626e044](https://github.com/Usefused/harnest/commit/626e044b44c4ad96e3d1058da72692b3121bc7e6))


### Fixes

* **ci:** install compiled task runtime ([645429f](https://github.com/Usefused/harnest/commit/645429f768733627a4a7e1cbc63a97c7e480dd57))

## [0.9.0](https://github.com/Usefused/harnest/compare/v0.8.0...v0.9.0) (2026-09-01)


### Features

* **cli:** add PyPI plugin search ([afb7ca8](https://github.com/Usefused/harnest/commit/afb7ca8123413a9398f0fb93aa0a5117eb272ea5))


### Fixes

* **playground:** restore addressable sessions ([cb4d511](https://github.com/Usefused/harnest/commit/cb4d5116010092e6ae08d268d35f0624d0dd2974))

## [0.8.0](https://github.com/Usefused/harnest/compare/v0.7.0...v0.8.0) (2026-09-01)

### Features

* Add `harnest plugins search` for cached public-PyPI discovery without a
  Harnest-operated registry. Results are restricted to digest-verified wheels
  with the Harnest entry-point and runtime-plugin bundle contract, package code
  is never imported, and only explicitly approved Fused package names receive
  an official label.
* Add folder-discovered UTC cron schedules for queued tasks, task-scoped
  `context.agent` sessions, and explicitly enabled local root-agent invocation
  through `harnest run` or the generated launcher without an HTTP endpoint.
  Generated launchers use explicit `serve` and `run` commands, and task workers
  now stop cleanly when their enclosing server cannot bind.
* Run validated ADK EvalSet suites against LangGraph through the neutral runtime,
  including multi-turn state, tool trajectories, every installed ADK metric,
  judge and user-simulator criteria, and authored `customMetrics` functions;
  discover, run, and inspect those local suites in the playground; CLI evals
  print detailed metric results by default and support `--no-output` across
  unit, smoke, and eval test lanes.

### Fixes

* Restore Playground transcripts from shareable `?session=` URLs, keep session
  selection addressable, and add bounded session-ID search with exact lookup.
* Let live WebSocket clients cancel the active response by ID, await framework
  cleanup, receive a terminal `cancelled` response, and reuse the same socket.

### Features

* expand agent runtime workflows ([801c755](https://github.com/Usefused/harnest/commit/801c7553848b001259c5b93825a5f73583c5ebdd))

## [0.7.0](https://github.com/Usefused/harnest/compare/v0.6.0...v0.7.0) (2026-09-01)

### Fixes

* Clear conversation-owned messages and tool state when the playground creates
  or switches sessions, while preserving the first turn during implicit session
  creation.
* Preserve the playground's streamed chronology by rendering each assistant
  segment around its tool calls, collapse tool details by default, mark
  unfinished calls as failed when a request errors, and shorten the visible
  heading to `Playground`.
* Reject undeclared managed-tool arguments before ADK or LangGraph can silently
  discard them, returning value-free repair guidance to the model.
* Rank filesystem skills with deterministic fuzzy name and description matching,
  preserve ranked dynamic-source candidates, and use one bounded catalog
  fallback when a model query returns no skills.

### Performance

* Reduce the framework-neutral invocation overhead by indexing lifecycle hooks,
  reusing immutable tool pipelines, and bypassing empty plugin-context work
  without changing result canonicalization.

### Features

* add development agent reload ([02e327c](https://github.com/Usefused/harnest/commit/02e327c02a1bed2645fde17b64f18cb68c2efe33))
* harden skill and tool execution ([42ac7f9](https://github.com/Usefused/harnest/commit/42ac7f9189a434f3a7e0a079a2c9554994a1582e))

## [0.6.0](https://github.com/Usefused/harnest/compare/v0.5.0...v0.6.0) (2026-08-31)


### Features

* add runtime skill sources ([10bf8ad](https://github.com/Usefused/harnest/commit/10bf8ad85ded8353f0b99b5ff6c9f1577d3a1405))


### Fixes

* expose skill descriptions to LangGraph agents ([058965d](https://github.com/Usefused/harnest/commit/058965df3d1d743c8cd6294e587dcb7952e2c56c))
* preserve managed framework execution options ([5dfa41a](https://github.com/Usefused/harnest/commit/5dfa41a9ce667348e08dd294ba5eb40ddd25d905))


### Refactoring

* remove obsolete skill loader code ([ca0e65c](https://github.com/Usefused/harnest/commit/ca0e65c42f637108794e73cad195659cd6d5ad67))

## [0.5.0](https://github.com/Usefused/harnest/compare/v0.4.1...v0.5.0) (2026-08-30)


### Features

* add runtime plugins and durable execution ([276df43](https://github.com/Usefused/harnest/commit/276df43c60104076184809ed9dc90468bf3108a2))
* add typed multimodal media contracts ([cb00755](https://github.com/Usefused/harnest/commit/cb007557d3f79b04c4d615b6a08e4285975c8995))


### Fixes

* finalize authored changelog notes before tagging ([c51b696](https://github.com/Usefused/harnest/commit/c51b696c47b61eca50a1454f9e6e870175218d2d))
* preserve Python 3.10 runtime compatibility ([055d9dc](https://github.com/Usefused/harnest/commit/055d9dcc95ec8ea47474e7cf9379bc5ddf9e00ec))
* scope checkpoints and subagent model hooks ([ecdce19](https://github.com/Usefused/harnest/commit/ecdce19148f7a4a23487b626e4c1dbf5d645993a))

## [0.4.1](https://github.com/Usefused/harnest/compare/v0.4.0...v0.4.1) (2026-08-29)

### Harnest agent runtime integrations

This release makes Harnest a more complete framework-neutral runtime for ADK
and LangGraph agents, while preserving access to framework-native capabilities
when applications need them.

### Runtime architecture

* Consolidated session resolution, input validation, limits, and non-streaming
  execution in one `InvocationCoordinator` shared by neutral responses and
  custom HTTP routes without changing their public contracts.
* Added a validated `RuntimeCapabilities` boundary and one explicit runtime
  wrapper pipeline while preserving existing `CompiledApplication` attributes.
* Split response continuations, SSE, WebSocket, session wire handling, and
  driver contracts out of the neutral router to reduce cross-feature coupling.

### Portable lifecycle and contexts

* Added one framework-neutral lifecycle kernel for agent, model, tool, MCP, and
  HTTP execution. Hooks explicitly return `Next(...)` to continue or
  `Finish(...)` to stop, and implicit `None` returns fail closed.
* Every lifecycle phase supports integer `order` values. Lower values execute
  first, with plugin dependency/source order and source location providing a
  deterministic tie-break. The structural ordering between lifecycle stages
  remains runtime-owned.
* Added managed ADK and LangGraph adapters so native model, tool, MCP, and
  subagent activity crosses the same portable lifecycle boundaries exactly
  once.
* Expanded invocation context into typed, revocable views for agent identity,
  resources, credentials, sessions, storage, assets, MCP clients, and runtime
  plugins. Credential authority remains a separate context so secrets do not
  enter general resources, logs, traces, or public errors.
* Session context can read and update durable state without sending that state
  through the model. Asset and custom-storage views retain named routing while
  default asset selection remains explicit and modality-aware.

### Storage registry

* Added distributed lifecycle declarations for session stores, checkpoint
  authorities, named asset stores, and named custom stores. Definitions may
  live in separate extension files and are compiled into one typed
  `StorageRegistry` without requiring a central connection file.
* A shared factory may fulfil several storage roles, allowing one connection or
  pool to be reused without duplicate startup, shutdown, or hidden resources.
* Added portable session/checkpoint adapters for ADK and LangGraph while keeping
  framework-native advanced-mode ownership explicit.
* Storage starts before plugin and extension resources and stops after them.
  Partial startup unwinds only resources that entered their lifecycle, in
  reverse order, without masking the original failure.

### Runtime plugins

* Added application-owned `RuntimePlugin` compilation under
  `plugins/<name>/plugin.yaml`, distinct from manifestless MCP-and-skill
  agent-plugins. Runtime plugins use the agent's interpreter, dependency lock,
  process, event loop, and compiled artifact rather than a sidecar runtime.
* Runtime plugins may declare static PEP 621 dependencies in their own
  `pyproject.toml`. Environment synchronization resolves those constraints
  together with the root application before compiler imports, while preserving
  one shared interpreter instead of installing a plugin-private environment.
* Plugins are exposed through `harnest.plugins.<name>`, declare a singleton
  `plugin`, and may provide typed per-invocation contexts, tools, MCP clients,
  skills, subagents, lifecycle extensions, and application-scoped resources.
* Plugin dependencies determine namespace import and startup order; shutdown is
  reversed. Concurrent runtimes cannot independently start or prematurely stop
  the same process-global plugin singleton.
* Plugin manifests declare a closed capability set. The compiler validates
  contributions before import, and the Go engine binds dependency-ordered
  plugin provenance into the verified artifact digest.
* Managed ADK and LangGraph compose declared plugin content automatically.
  Advanced mode retains Harnest-owned lifecycle and context boundaries but
  rejects content that would silently alter a native application.
* Added privacy-safe `plugin_mutation(...)` OTEL auditing and live compiled-agent
  coverage for LangGraph with a local FastMCP subprocess and ADK with its native
  runner.
* Added the `context.continuations` plugin capability for external durable
  runtimes. Provider-bound startup and invocation ports persist opaque waits
  with framework resume identity and deterministic schema validators. Once the
  native checkpoint and provider outcome are both durable, any replica sharing
  the stores may atomically claim and resume the run.
* Added principal/session-scoped `GET /responses/{responseId}` polling for
  `in_progress`, completed, and payload-free failed responses. Continuations
  use Memory, PostgreSQL, or Redis Harnest stores with indexed provider lookup,
  compare-and-swap transitions, bounded reconciliation, and privacy-safe OTEL
  mutation auditing.
* Response polling now reconstructs opaque waiting and terminal boundaries from
  shared run/session state, so requests handled by a different replica converge
  without a process-local future. Terminal responses are retained as bounded
  tombstones and never drift to a later session turn.
* Added a no-tool Hatchet runtime-plugin example, an independently authored ADK
  consumer agent, and a Docker Hatchet Lite/PostgreSQL worker fixture. Stopping
  the Harnest plugin cancels local monitors but never owns or cancels Hatchet
  jobs; a new replica keyset-pages pending continuations and restores their
  provider monitors with application recovery authority.
* Added a gated live journey that calls a real LiteLLM provider, executes the
  consumer-owned Hatchet tool exactly once, and uses one PostgreSQL-backed
  Harnest store for sessions, checkpoints, and external continuations. Replica
  A stops while the job is pending; replica B reconciles it, resumes the exact
  ADK tool call, and restores the completed transcript from that database.

### Durable tools and queued tasks

* Added the `@tool(durable=True)` compiler/runtime foundation for asynchronous
  managed tools. Harnest lowers these tools to ADK's long-running tool type or
  LangGraph's checkpointed interrupt identity and supplies replay-stable native
  correlation to plugin adapters. ADK resumes its model loop with the exact
  persisted `FunctionResponse`; LangGraph re-enters the checkpointed tool node,
  so external submission keys are deterministic and replay-safe.
* Added strict `tasks/<name>.py` discovery and the framework-neutral `@task`
  authoring API for queued, scheduled, retryable service work. Direct calls
  remain ordinary Python calls; `.defer(...)` returns an opaque handle for
  status, cancellation, and JSON-safe persisted results. Awaiting an unfinished
  handle from `@tool(durable=True)` uses the same cross-replica continuation
  protocol as runtime plugins.
* Procrastinate is compiler-owned and conditionally installed only when a
  public task export exists. Its PostgreSQL queue lifecycle, worker ownership,
  retries, and user/agent mutation audits remain separate from framework
  checkpoint resumability.

### Live verification

* Live-verified the official Hatchet SDK against a Docker Hatchet Lite worker,
  including compiled ADK suspension, external completion, and transcript
  persistence.
* Live-verified cross-replica recovery with a real OpenAI model and PostgreSQL:
  replica A stopped while Hatchet work was pending, replica B reconciled the
  continuation, resumed the exact ADK function response, made the second model
  call, and completed the original session.
* Live-verified the pinned Procrastinate worker against PostgreSQL, including
  delayed scheduling, retry, persisted task results, and payload-redacted logs.

### Sessions and transcripts

* Session records now consistently expose `id`, `userId`, `state`, `createdAt`,
  `updatedAt`, and `metadata`.
* Added `GET /sessions/{id}/messages` for reading an ordered, portable
  transcript without discarding ADK events or LangGraph message metadata.
* Framework-specific values remain available under namespaced `adk` or
  `langgraph` metadata instead of leaking into the neutral response shape.
* Session and transcript listings are bounded to 100 records by default and at
  most. Both support `limit` and opaque `cursor` pagination and always return
  `nextCursor`, including `null` on the final page.
* Pagination cursors are scoped to the authenticated user and resource.
  Transcript cursors tolerate appended messages but reject malformed,
  cross-session, cross-user, or stale cursors.

### Structured agent contracts

* Agents now support explicit Pydantic input and output schemas, and portable
  graphs support an output schema. Contracts can live in the authored
  `models/` package instead of being repeated across agents and transports.
* Tools and client tools can validate structured, serializable results through
  return annotations or an explicit `output_schema`.
* ADK now leaves portable request validation with Harnest so multipart input is
  not flattened and rejected at the native node boundary. Validated Pydantic
  tool results are serialized without ADK's additional `result` envelope.
* Added `FrameworkMetadata[T]` so an application can deliberately request
  native turn metadata in its output model. Harnest does not inject that
  metadata when the schema has not opted in.
* Added a complete runtime-metadata example covering structured graph output,
  session records, and transcript retrieval.

### Multimodal content

* Added strict portable `Text`, `Image`, `Audio`, `Video`, `File`, `AssetRef`,
  and typed `Data[T]` Pydantic parts. Users configure accepted MIME types,
  byte size, dimensions, pixels, duration, animation, pages, and related limits
  with reusable `Annotated` constraints rather than `server.yaml`.
* Inline base64 is now the default transient media policy. For media consumed
  as model input, Harnest validates and leases decoded bytes before framework
  persistence, injects them only into the immediate model call, and excludes
  them and private lease identifiers from checkpoints, history, logs, traces,
  audits, intermediate public events, and session messages.
* Applied transient media handling to top-level structured input, typed local
  tool output, and mid-turn client-tool results, including retry-safe subagent
  model calls in ADK and LangGraph. Native framework history persists only
  content-free attachment placeholders, never private lease identifiers.
* Final inline media output is returned once on its authenticated response
  transport. Durable or replayable output requires an explicit `Stored(...)`
  policy.
* Added explicit `Stored(...)` field metadata for durable media, named
  `@lifecycle.asset_store(name=...)` factories, model-call-time signed URLs,
  and scoped `context.assets` access. Retention, path, and URL expiry are
  authored in the Pydantic contract rather than `server.yaml`.
* Ordinary tools using `Stored(...)` output are explicitly asynchronous so
  storage can be awaited without changing synchronous direct-call behavior.
* Retained authenticated session asset upload, range download, metadata,
  deletion, inspection, and lifecycle-owned storage contracts. JSON, SSE,
  WebSocket, structured output, and session messages share the same portable
  shapes while public transcript projections remain content-free.

### Telemetry export

* Added the public `TelemetryExporter` contract and repeatable
  `@lifecycle.telemetry_exporter` factories.
* A single agent can export traces and logs to multiple independent OTLP
  destinations, with per-destination signal selection.
* Exporters are created lazily at runtime, shared by the root application and
  its subagents, and flushed and closed with the application lifecycle.
* Standard OpenTelemetry environment configuration remains supported and can
  be used alongside authored exporters.
* Added a live multi-collector test that verifies trace and log fan-out for both
  ADK and LangGraph.

### Authentication and credentials

* Added authentication lifecycle extensions and a dedicated Harnest
  authentication authoring skill.
* Added a root-owned credential-provider lifecycle for resolving downstream
  credentials during an active invocation.
* Credential resolution is scoped to the current identity and session, with
  native ADK credential integration and lifecycle cleanup.

### Custom HTTP endpoints

* Added `@lifecycle.http_routes` for mounting application-owned FastAPI routes
  from the root agent's `extensions/` directory.
* Route factories receive an `AgentInvoker` that invokes the compiled root
  agent through Harnest's authentication, sessions, lifecycle, credentials,
  limits, tracing, approvals, and client-tool continuation flow.
* Custom routes work across managed ADK and LangGraph applications and advanced
  runtimes, appear in OpenAPI, and are rejected at compilation when they
  conflict with Harnest-owned or other custom routes.

### MCP, tools, and approvals

* MCP clients now participate in the compiled application lifecycle, including
  lazy connection setup and deterministic cleanup.
* Added `request_human_approval(...)` for async tools and native callables that
  need to evaluate risk before protecting only a specific operation. Approval
  resumes the same task without replaying the evaluation.
* Added a standalone live HTTP probe covering compilation, server startup,
  suspension, approval, and completion of a dynamically protected operation.
* MCP approval policies can target selected tools instead of requiring approval
  for every operation exposed by a server.
* Approval decisions remain bound to the exact identity, session, tool, and
  arguments and work across JSON, SSE, and WebSocket invocations.

### Custom libraries and RAG-ready integrations

* Authored `lib/`, `models/`, tools, and lifecycle extensions can be composed
  into custom retrieval and generation workflows without a Harnest-specific RAG
  implementation.
* Resource, credential, MCP, and telemetry factories are discovered during
  compilation but invoked lazily by the runtime, so compilation does not require
  a live database or network connection.
* Structured tool boundaries reject unsupported output shapes early, making
  custom retrieval results portable across ADK, LangGraph, and Harnest
  transports.

### Fixes

* target current repository for releases ([a3da0a6](https://github.com/Usefused/harnest/commit/a3da0a6af2b5777ae231aff7b25eefca996ba3dd))

## [0.4.0](https://github.com/Usefused/harnest/compare/v0.3.0...v0.4.0) (2026-08-28)


### Features

* expand and stabilize portable runtime ([f94f613](https://github.com/Usefused/harnest/commit/f94f613813fc258b12bbaccc302e5480c18e6f07))
* support dynamic human approval ([b30f96d](https://github.com/Usefused/harnest/commit/b30f96da24144d1630a451348a034d4d4ed3a83b))

## [0.3.0](https://github.com/Usefused/harnest/compare/v0.2.0...v0.3.0) (2026-08-28)


### Features

* expand agent runtime integrations ([221a7b8](https://github.com/Usefused/harnest/commit/221a7b842806f1d83538a3331696d00bc707ed48))


### Fixes

* package published releases independently ([f37f6b5](https://github.com/Usefused/harnest/commit/f37f6b59572abc80cda7d1794d63aa1cb5e20543))

## [0.2.0](https://github.com/Usefused/harnest/compare/v0.1.21...v0.2.0) (2026-08-28)


### Features

* add configurable agent output policy ([b2cf2ca](https://github.com/Usefused/harnest/commit/b2cf2ca836157646469d6ff7d629e7f50e79c50a))
* refine playground appearance controls ([239f974](https://github.com/Usefused/harnest/commit/239f974e47787b89ad2c1118fe573e4b137c34c5))


### Fixes

* preserve shared stores across smoke tests ([03dede0](https://github.com/Usefused/harnest/commit/03dede0e82b7a6072bbd1989c398428db265b180))

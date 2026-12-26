# Harnest compiled-unit protocol, version 1

This is the contract between Harnest and a program supplied by a built-in
SDK or [custom language configuration](https://usefused.com/docs/harnest/build/unit-protocol). The language
libraries under `sdk/` implement it so unit authors never write it by hand.
Every library must pass the shared fixtures in `conformance/cases.json`.

## Messages

All messages are single JSON objects encoded as UTF-8. Every message carries
`"v": 1`. Harnest rejects responses with any other version.

### Request

| Field | Type | Notes |
| --- | --- | --- |
| `v` | integer | Always `1` |
| `id` | string | Echoed in the response. Unique per in-flight request |
| `op` | string | `describe`, `describe.app`, `invoke`, or `resume` |
| `unit` | string | Unit name from `describe`. Absent for `describe` and `describe.app` |
| `input` | object | Unit input, valid against the unit's `input_schema`. `invoke` only |
| `state` | any JSON | The `state` the unit returned when it suspended. `resume` only |
| `decision` | object | `{"approved": true|false, "reason"?: "..."}`. `resume` only |
| `ctx` | object | Invocation context, below |

`ctx` fields: `invocation_id` (string, the Harnest agent run the call belongs
to; every call in one run shares it), `call_id` (string, unique to this call),
`principal` (string or null), and `deadline_ms` (integer milliseconds the unit
may run, or null). Extended optional `ctx` fields: `session_id` (string),
`framework` (string), `agent_name` (string), `parent_agent_name` (string),
`depth` (integer, 0 for root), `is_root` (boolean), `idempotency_key` (string),
and `metadata` (object).

### Response

Exactly one of `done`, `suspend`, `failed`, or `describe`, plus `v` and `id`.

```json
{"v": 1, "id": "r-1", "done": {"status": "refunded"}, "effects": []}
{"v": 1, "id": "r-1", "suspend": {"reason": "approval", "message": "Refund £250?", "state": {"order_id": "A1"}}}
{"v": 1, "id": "r-1", "failed": {"message": "provider timeout", "retryable": true}}
{"v": 1, "id": "d-1", "describe": {"units": []}}
{"v": 1, "id": "a-1", "describe": {"units": [], "app": null}}
```

- `done` holds the unit's JSON result. `effects` is optional (default `[]`).
- `suspend.reason` is `approval` in version 1. `message` is shown to the
  approver. `state` is opaque JSON that Harnest stores and returns on `resume`.
- `failed.retryable` is advisory in version 1: queued tasks retry up to their
  `max_retries` either way.
- `failed.kind` is an optional stable machine-readable error class:
  `unsupported_op`, `unsupported_version`, or `app_description_failed`.

### Effects

Effects ask Harnest to act after a successful `done`. Harnest ignores the
effects of failed or suspended calls.

| Effect | Shape |
| --- | --- |
| `defer_task` | `{"defer_task": {"task": "<task unit or Python task name>", "input": {…}}}` |

Harnest applies each effect with the idempotency key `<call_id>:<index>`, so
applying the effects of one call twice never queues the same work twice.

### Unit descriptor

`describe` returns `{"units": [descriptor, …]}`. Each descriptor:

| Field | Type | Notes |
| --- | --- | --- |
| `name` | string | Unique snake_case name registered by the program |
| `kind` | string | `tool`, `task`, `cron`, or `hook` |
| `description` | string | Required and non-empty |
| `input_schema` | object | JSON Schema (`type: object`) for `input`. Cron units take no input |
| `output_schema` | object | Optional JSON Schema for the tool result |
| `resumable` | boolean | True when the unit can handle `resume` |
| `options` | object | Below |

Options by kind:

- tool: `approval` (string message, optional; Harnest asks a human before
  every call), `on_deny` (`tell_model` or `end_run`, default `tell_model`; what
  happens after the human denies `approval`), `timeout_seconds` (integer,
  optional), `client_tool` (boolean, optional; executed by the client/browser
  session), `permission` (string, optional; Agent Runtime Principal permission
  required to expose and run the tool), `private_input` (boolean, optional;
  one-shot private input excluded from durable history), `private_input_response` (optional replacement text),
  `approval_timeout_seconds` (integer, optional; TTL for approval waits),
  `client_tool_timeout_seconds` (integer, optional; TTL for client-tool waits).
- task: `queue` (string, default `default`), `max_retries` (integer 0–100,
  default 3), `timeout_seconds`.
- Cron jobs accept either a five-column UTC `schedule` or explicit `dynamic: true`.
  Dynamic targets may opt into `agent_managed`. Both accept `queue`, `max_retries`
  and `timeout_seconds`. Zero retries disables retries. A workerless scheduled
  task or future agent turn belongs in the app's `crons` map.
- hook: `timeout_seconds` (integer, optional). Private host-invoked lifecycle
  or sidecar callback (declared in `lifecycle/`). Hooks are never exposed to the
  LLM as model-callable tools, never queued as tasks or scheduled as cron jobs,
  and never suspend for approval (`resumable` is false). They receive the same
  JSON `input`, `ctx` (`invocation_id`, `call_id`, `principal`, `deadline_ms`),
  logging, host-service callbacks, and deadline semantics as tools.

All four kinds accept the optional boolean `durable`. When true, the host
records each successful `invoke` and `resume` response before applying its
effects. An approval suspension reuses the recorded message and state. The
two operations share the same logical `call_id` across replay. Units must
deduplicate external effects by that ID if a worker dies before recording
the response. A failed call remains retryable.

## Calls back into Harnest

While handling `invoke` or `resume`, a unit may ask Harnest for something and
wait for the answer. It writes a `call` message with the request's `id`:

```json
{"v": 1, "id": "<request id>", "call": {"seq": 1, "op": "tool.call", "args": {"name": "lookup_ticket", "input": {"ticket_id": "T-1"}}}}
```

Harnest answers with a `reply` carrying the same `id` and `seq`, either
`{"seq": 1, "ok": <JSON result>}` or
`{"seq": 1, "error": {"message": "...", "kind": "..."}}`. `seq` is chosen by
the unit and only has to be unique among its outstanding calls. A unit may
have several calls outstanding; replies may arrive in any order. Calls are
only valid until the unit sends its final response.

| `op` | `args` | Result |
| --- | --- | --- |
| `tool.call` | `name`, `input` (object) | The tool's result. Any of the agent's root tools, in any language; approvals apply |
| `sandbox.run` | `name`, `code`, `files` (list of `{name, content_base64, mime_type}`) | `{status, exit_code, stdout, stderr, files}` from one of the agent's sandboxes |
| `storage.call` | `name`, `method`, `args` (object) | The result of calling the public method on one of the agent's custom stores, with `args` as keyword arguments |
| `session.lease` | `action` and a `data` object for writes | Current owner’s detached `{id, state, server_state}`. Actions are `snapshot`, `patch_state`, `replace_state`, `replace_application_data`, `patch_server_state` and `replace_server_state`. |
| `subagent.call` | `action`, `name` and optional `timeout_seconds` on start, then `handle` | `start` returns a turn-local handle for a declared child. `run` takes `input` and optional `state`, `resume` takes `payload` and optional `state`, and `close` releases the handle. |
| `state.get` | `{}` | Public session state snapshot map |
| `state.set` | `key`, `value` | `{"saved": true}` after writing one public session state key |
| `state.update` | `updates` (object) | `{"saved": true}` after merging multiple public session state entries |
| `state.delete` | `key` | `{"deleted": true}` after deleting one public session state key |
| `state.server_get` | `key` | `{"found": boolean, "value": any}` from server-private session state |
| `state.server_set` | `key`, `value` | `{"saved": true}` after writing one server-private session state key |
| `state.server_delete` | `key` | `{"deleted": true}` after deleting one server-private session state key |
| `state.server_snapshot` | `{}` | Server-private session state snapshot map |
| `journal.get` | `key` | `{"found": boolean, "value": any}` from the durable session journal |
| `journal.put` | `key`, `value` | `{"saved": true}` after persisting a durable journal entry |
| `asset.put` | `filename`, `mime_type`, `data_base64` (or `data`), optional `id` | Stored asset metadata object |
| `asset.get` | `asset_id` (or `id`) | Asset metadata plus `data_base64` payload |
| `asset.stat` | `asset_id` (or `id`) | Asset metadata without raw bytes |
| `asset.delete` | `asset_id` (or `id`) | `{"deleted": true}` |
| `asset.url` | `asset_id` (or `id`), `ttl_seconds` | `{"url": "<signed url>"}` |
| `credential.get` | `name` (or `key`), optional `scopes` (string array) | `{"name": "...", "value": "..."}` (hosts implementing scoped credentials honor `scopes`) |
| `task.create` | `name`, `target` (registered task ID) or `callback_id`, optional `arguments`, `durable`, `max_retries`, `idempotency_key` | `{task_id, name, durable}` without executing the task |
| `task.run` | `task_id` from a previous `task.create` in this session | `{output}` after one explicit invocation |
| `cron.create` | `name`, `target` (deployed task ID or declared alias) or `task_id` (bound task), `schedule` (five numeric UTC fields), optional `arguments`, `prompt`, `max_runs`, `max_consecutive_failures` | Session-scoped job metadata including `id`, `status` |
| `task.defer` | `task`, `input` (object), optional `queue`, `delay_ms` / `delay_seconds` | `{"task_id": "..."}` |
| `ui.emit` | `event` (object, max 64 KiB JSON) | `{"emitted": true}` |
| `approval.request` | `message`, optional `tool_name`, `input`, `state` | `{"approved": boolean, "reason": "..."}` (or error `kind: "suspend"`) |
| `client_tool.request` | `name`, `input` (object) | Client tool output (or error `kind: "suspend"`) |
| `memory.search` | `scope`, `prefix`, `limit` | Matching scoped long-term memory map |
| `memory.store` | `scope`, `key`, `value` | `{"stored": true}` |
| `skill.list` | `{}` | Array of available skill descriptors |
| `skill.load` | `id`, optional `version` | Skill descriptor and markdown content |
| `skill.load_resource` | `id`, `path` | Skill resource content string (or `{"content": "..."}`) |
| `skill.record_outcome` | `successful` (boolean) | `{"recorded": true}` |
| `skill.propose` | `name`, optional `reason` | `{"proposed": boolean}` or `{"accepted": boolean}` |
| `decision.evaluate` | `input` (any), `questions` (list of `kind` (`predicate`, `choice` or `score`), `name`, `prompt`, and `choices` or `min_score` and `max_score`) | `{"answers": {"<name>": {"kind", "predicate" or "choice" or "score", "confidence"?}}}` from the project's decision model, in one call. Fails with kind `error` when that model is not connected |
| `model.delta` | `text` and `type` (`text.delta` or `reasoning.delta`) | Emits one chunk for the active model provider only |
| `step.run` | `step` (such as `memory.extract`), `input` (object), optional `builtin` (string, for a step with several Harnest versions) and `with` (object) | The result of Harnest's own version of the step. See [Lifecycle steps](#lifecycle-steps) |
| `mcp.call` | `server`, `tool`, `args` (object) | MCP tool result |
| `mcp.read_resource` | `server`, `uri` | MCP resource contents |
| `mcp.get_prompt` | `server`, `name`, `args` (object) | MCP prompt messages/result |
| `resource.get` | `name` (or `uri`) | Invocation-scoped dependency or resource |

A bound task owns its arguments. A cron referencing `task_id` cannot replace
those arguments or supply a second target. The host checks the session,
principal and session creation time before reuse. Multiple schedules can use
one handle. A manual invocation does not advance any schedule's run count.

Durable task creation requires persistent session and work storage and a
registered handler. The host records each admitted execution ID before
dispatch. An interrupted execution can replay with that ID, so handlers
should deduplicate external effects. The optional creation idempotency key
deduplicates binding requests within the session. Each explicit run has
its own invocation ID.

For an inline function a persistent worker retains the closure locally and
sends `callback_id` (16 random bytes in hex) in place of `target`. The host
acknowledges with `ephemeral: true` and omits this job from snapshots. At each
tick it invokes the private unit `__harnest_cron_callback__` on that worker
with `{callback_id, arguments}`, the session and principal, and a fresh
`cron_task_` invocation ID. The worker returns true on success, false for a
missing or foreign handle, or a normal failure. For an explicit run,
`return_output: true` requests `{output}` on success. A `{callback_id, release: true}`
invocation drops the handle without executing it. The dispatcher keeps this
unit out of `describe`. No executable source crosses the protocol.

Error `kind` is `not_found`, `denied` (a human denied a nested approval),
`error`, `unavailable`, or `cancelled`.

A call back may wait on a human, for example a tool that needs approval. The
unit's call stays open meanwhile and continues when the reply arrives. Time
spent waiting on calls back does not count against the unit's deadline, on
either side: Harnest pauses its timeout and libraries pause the deadline they
enforce from `deadline_ms`. In serve mode a waiting call does not hold one of
the `maxConcurrency` slots. Only framework control flow that unwinds the
outer tool (a durable framework interrupt) abandons the call: Harnest replies
`cancelled`, and the framework runs the tool again when it resumes.

### Embedded entry points

An embedding host can supply live units or load a trusted compiled directory with `embedded.StartBundle`, `Runtime.from_bundle` or `Runtime.fromBundle`. The bundle keeps its own registrations and governance. Standalone Python tasks use `units=[task]`. Node uses `{units: {task}}`. The Go registry owns its tasks directly.

`loop.serve` starts a listener for the same runtime until `loop.close`. The default is `127.0.0.1` on an ephemeral port. Remote binds require explicit permission. An explicit `workspace` enables local authoring and connector routes, with writes requiring `editable`. A host must keep its event loop available for reverse calls while waiting for HTTP responses.

## Lifecycle steps

Features such as memory run in named steps. The IR names one function for each
step: a Harnest builtin, or a private hook unit that replaces it. Harnest has no
builtin for `memory.save` and `memory.load`, because it stores no memory itself.
Those two are always the project's own units, and either may be missing.

```json
"runtime": {
  "features": {
    "memory": {
      "settings": { "capture": { "decisions": "Choices the user made" } },
      "steps": {
        "when": { "builtin": "every_turns", "with": { "turns": 10 } },
        "save": { "unit": "memory_save" }
      }
    }
  }
}
```

A step that is left out uses the builtin, if there is one. A feature that is left out is off.
Libraries name a step's unit after the feature and the step, so two files can
both define a function called `save`.

Harnest calls the unit with an ordinary `invoke`. `done` holds the step's own
result, not a hook response. A step cannot suspend, because nobody waits for
it. [lifecycle-steps.schema.json](../../schemas/lifecycle-steps.schema.json)
defines the input and result of every step. Ignore input fields you do not
know. `memory.save` and `skills_improvement.on_proposal` can run again after a
failure with the same `id`, so write by that `id`.

`step.run` lets a unit wrap Harnest's version of a step. It always runs the
builtin, so a unit never calls itself. The user and session come from the call
in progress, never from `input`. `with` sets the builtin's options. Without it,
Harnest uses the options in the IR when the step is a builtin there, and the
defaults otherwise. The call fails with kind `error` when the feature is off or
its model is not set.

## Process modes

The library reads `HARNEST_UNIT_MODE` to pick a mode. The same binary must
support both, and both use newline-delimited JSON on stdin and stdout.
The compiler can end a `describe` request with EOF instead of a newline.
Flush the response even when the host keeps stdin open.

**exec** (default): Harnest starts the binary for each call, writes one
request line, answers any calls back, and closes stdin after the final
response. The process exits when stdin closes. An exit without a final
response is a crash.

**serve**: Harnest starts the binary once with `HARNEST_UNIT_MODE=serve` and
writes requests as lines. Responses and calls back may arrive in any order
and are matched by `id`. Harnest keeps at most the configured number of
requests in flight. The process exits when stdin closes.

In both modes stdout carries only protocol messages. Unit logs go to stderr.

## Process rules Harnest applies

- The binary is run directly from an argument list, never through a shell.
  Model input only ever arrives on stdin.
- The process environment holds `PATH`, `HOME`, `TMPDIR`/`TEMP`, locale and
  time-zone variables, the agent's `spec.environment` values and resolved
  `spec.secrets`, and the `HARNEST_UNIT_*` variables. Units read configuration
  and secrets from their environment like Python tools do.
- Harnest stops a call at its timeout, killing the process in exec mode.
- Responses larger than 4 MiB and stderr beyond 1 MiB per call are rejected or
  truncated.

## App-level description (`describe.app`)

`describe.app` extends protocol version 1 additively so an app binary or
language worker can describe both its units and its full application graph in
one message.

### Request and response

```json
{"v": 1, "id": "a-1", "op": "describe.app"}
{"v": 1, "id": "a-1", "describe": {"units": [...], "app": <AppDescription> | null}}
```

- Unit-only workers (no app description provider registered) return
  `"app": null` alongside their sorted `units` list.
- Plain `describe` omits `app` and remains unchanged.
- Unit declaration errors fail `describe.app` exactly as they fail `describe`.
- If a registered app description provider throws, panics, or returns
  non-JSON-serialisable data, the worker returns `failed` with
  `"kind": "app_description_failed"` and `"retryable": false` rather than
  advertising a unit-only worker.

### `AppDescription` shape

The normative JSON Schema is published at
`schemas/app-describe.schema.json`. It combines the canonical
`harnest.dev/ir/v1` document fields with runtime `capabilities`:

| Field | Type | Notes |
| --- | --- | --- |
| `apiVersion` | string | Required. Always `"harnest.dev/ir/v1"` |
| `digest` | string | Optional. `"sha256:<hex>"` over the canonical IR JSON |
| `metadata` | object | Optional for nil-root apps. `{name, displayName?, description?}` |
| `entrypoint` | object | Optional for nil-root apps. `{kind: "agent"|"graph", id}` |
| `models` | map | Model specs keyed by ID (`provider`, `model`, `apiStyle`, `*Env` refs) |
| `agents` | map | Agent specs keyed by ID, including subagents referenced via `agents.<id>.subagents` |
| `graphs` | map | Graph specs with typed `nodes` and `edges` |
| `tools`, `tasks`, `crons`, `hooks` | map | Declared callable units and hook units with runtime descriptors |
| `mcpServers` | map | MCP server transport and policy metadata |
| `skills` | map | Skill metadata and paths |
| `extensions` | map | Extension manifests, capabilities, and contributed symbols |
| `sandboxes` | map | Sandbox provider declarations and budgets |
| `remoteAgents` | map | Remote A2A agent endpoints (`url`, `agentCardUrl`, `headersEnv`) |
| `dataModels` | map | Structured schema definitions |
| `runtime` | object | Server, storage, telemetry, permissions, secrets, auth, learning config |
| `capabilities` | object | Required. Runtime hooks, stores, and providers hosted by the worker |

`capabilities` fields: `phases`, `modelLifecycles`, `sessionStore`,
`protectedStateKeys`, `assetStore`, `memoryStore`, `durabilityStore`,
`durabilityCodec` (optional boolean), `customStores`, `credentialProvider`,
`skillSources`, `httpRoutes`, `outputPolicy` (`{thinking}` or `null`),
`feedbackConfig` (`{enabled, ttl_seconds?, form?}` or `null`),
`telemetryExporter`, `resources`, and `sandboxProviders`.

### Application providers

`runtime.bindings` maps private hook unit IDs to `{kind, name}`. These units take
`{operation, name, input}` and return JSON directly. They cannot suspend or
enqueue effects. The registry validates the kind, name, target and executor before
opening resources. The same contract applies to embedded callbacks. Each application
owns its registrations. Compiled private callbacks from one Python module or
one serve-mode program share a worker within a runtime when their execution
settings match. This lets a resource initialize state for other providers.
Public tools, exec-mode processes and workers with distinct settings are isolated.
Use external storage for state that must survive a worker restart or cross processes.

| Kind | Name | Operations and results |
| --- | --- | --- |
| `modelProvider` | Provider package or provider | `model.stream` takes model settings, messages, instructions, tool schemas and output schema. Return `{text, reasoning?, tool_calls?, usage?}`. Stream deltas separately. |
| `modelLifecycle` | Model ID | `model.before` and `model.after` may return a replacement request or result. `model.error` and `model.close` are notifications. |
| `tokenCounter`, `tokenObserver` | Agent ID | `token.count` returns `{tokens, estimated?}`. `token.observe` receives an accounting report. |
| `toolSelector`, `requestTransform` | Agent ID | `token.select` returns a list of tool schemas. `token.transform` returns `{messages?, tools?}`. |
| `tokenScope` | Agent ID | `token.scope` receives `run_id`, `session_id` and `user_id`. Return per-call token policy fields in snake case, such as `max_model_calls`. |
| `interaction` | `default` | `approval.request` returns `{approved, reason?}`. `client_tool.request` returns `{output}` or `{is_error, error}`. |
| `onlineEvaluator` | `default` | `eval.score` receives a leased, redacted evaluation assignment and returns a map of scores. Failed attempts are retried up to twice. |
| `evalExporter` | `default` | `eval.export` receives a committed evaluation event with a redacted payload. |
| `sessionStore` | `default` | `store.session.get`, `put`, `list`, `delete`, `get_journal`, `put_journal`. Reads must see a completed write immediately. |
| `assetStore`, `memoryStore` | `default` | `store.asset.*` and `store.memory.*` provide get, put and delete. Memory also supports search. |
| `durabilityStore`, `durabilityCodec` | `default` | `store.durability.*` handles run statuses, waits, leases and A2A tasks. Built-in stores call `encode` and `decode` with `{value}` and `{data}` respectively. Binary data uses base64. |
| `customStore` | Store name | `store.custom` takes `{store, method, args}` and returns `{result}`. |
| `credentialProvider` | `default` | `credential.resolve` returns `{credential}`. Keep credentials out of IR, traces and errors. |
| `skillSource` | Source name | `skill.list`, `skill.load` and `skill.resource` return a page, a document and a resource respectively. |
| `sandboxProvider` | Sandbox name | `sandbox.run` returns status, exit code, output and files. |
| `spanExporter` | `default` | `telemetry.export` receives `{spans}` and `telemetry.shutdown` flushes the exporter. |
| `httpRoute` | HTTP pattern | `http.request` takes `{method, url, headers, body}` and returns `{status, headers?, body?}`. Bodies are base64. Header values are arrays of strings. |
| `resource` | Resource name | `resource.start` and `resource.close` follow runtime ownership. `resource.get` returns the provider’s explicit JSON projection. |

The [store adapters](../../cmd/harnest-agent/goappbridge/stores.go) and
[service adapters](../../cmd/harnest-agent/goappbridge/proxies.go) define the
individual request and response fields. The [SDK fixtures](../../cmd/harnest/testdata/parity/)
show each registration and a local model that emits a delta before returning its final answer.

### Mapping to `agent-ir.json`

`agent-ir.json` is a cached, deterministic projection of `describe.app` rather
than a separate authoring format:

- Every field of `AppDescription` except `capabilities` and `digest` forms the
  IR document (`apiVersion`, `metadata`, `entrypoint`, `models`, `agents`,
  `graphs`, `tools`, `tasks`, `crons`, `hooks`, `sandboxes`, `remoteAgents`,
  `extensions`, `mcpServers`, `skills`, `dataModels`, `runtime`).
- `digest` is `"sha256:"` followed by the lowercase hex SHA-256 of that IR
  document encoded as compact UTF-8 JSON with sorted object keys and no HTML
  escaping.
- In `sdk/go/harnest`, `AppManifest.Description()` derives `AppDescription`
  directly from the same `BuildManifest` call that powers `--emit-ir`, so both
  surfaces share a single source of truth.

### Version and capability negotiation

- Every message remains `"v": 1`. Workers receiving any other version respond
  with `failed.kind = "unsupported_version"` and `retryable: false`.
- Workers receiving an unknown `op` respond with
  `failed.kind = "unsupported_op"` and `retryable: false`.
- Hosts negotiate by sending `describe.app` first. If an older worker replies
  with `failed.kind == "unsupported_op"`, the host treats it as a unit-only
  worker and falls back to `describe`.
- Capability flags in `capabilities` inform the host which lifecycle phases,
  model transports, stores, routes, and sandbox providers are served by the
  worker process.

### Deadlines and cancellation

- `describe` and `describe.app` are pure metadata queries with no model,
  network, or tool side effects; they must return promptly and never issue
  reverse `call` frames.
- For `invoke` and `resume`, hosts pass `ctx.deadline_ms` and enforce the same
  budget externally. Time spent waiting on reverse `call` replies pauses the
  deadline on both sides.
- When stdin closes or the host cancels a call, in-flight reverse calls fail
  with `kind: "cancelled"` and the worker drains active responses before
  exiting.

### No secrets in descriptions

`AppDescription` and unit descriptors are logged, cached as `agent-ir.json`,
and inspected by tooling and UIs. They **must never contain literal secret
values** (API keys, bearer tokens, private keys, database passwords, or raw
credential contents). Reference secrets exclusively by environment variable name
(`apiKeyEnv`, `baseUrlEnv`, `modelEnv`, `headersEnv`, `tokenEnv`, `urlEnv`,
`jwksUrlEnv`, `endpointEnv`) or `secretRef` bindings.

### Governance: host-mediated ops vs direct egress

- **Host-mediated operations** (every reverse `call` such as `tool.call`,
  `sandbox.run`, `storage.call`, `asset.*`, `credential.get`, `task.defer`, `task.create`, `task.run`, `cron.create`,
  `ui.emit`, and `approval.request`) traverse the Harnest host boundary. The
  host enforces pack policy, allow/deny rules, redaction, human approvals,
  principal scoping, and audit logging before executing them.
- **Direct egress** from a unit process (arbitrary sockets, HTTP clients, or
  filesystem access performed directly inside unit code) bypasses host
  mediation. Under governed packs, direct egress must be restricted by an
  isolation boundary (container network policy or WASM capability sandbox),
  and the runtime reports the enforcement level it actually achieved.
- Packs that require governance coverage must refuse to deploy on an engine or
  worker configuration that cannot satisfy the declared boundary.

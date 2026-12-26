# SidecarProtocol v1 (stdio NDJSON)

`SidecarProtocol v1` is the bidirectional newline-delimited JSON (NDJSON) wire
protocol spoken between a host SDK process (Python `harnest`, Node/TypeScript
`@harnest/unit` / `@harnest/sdk`) and the pure-Go Harnest sidecar launched via
`harnest sidecar [--cwd DIR]`, or by the same command of a company CLI.

It powers two workflows over one multiplexed stdin/stdout stream pair:

1. **A company's pack in ADK and LangGraph apps** (`policy.*`, `pack.*`). Only
   a company CLI answers these operations.
2. **Embedded native Harnest Loop runtimes**, in standard `harnest`, (`loop.init`, `loop.run`,
   `loop.resume`, `loop.cancel`, `loop.host_call`, `loop.close`) with live streaming events
   and outbound reverse `unit.invoke`/`unit.resume` calls back into host-owned
   closures.

> **Source of truth:** `internal/sidecar/protocol.go`, `internal/sidecar/mux.go`,
> `internal/sidecar/pack.go`, and `internal/sidecar/embedded_loop.go`.
> `harnest sidecar` is a hidden internal command — host SDKs installed via
> `harnest sdk install python|node` stamp the binary path automatically.

## Framing & transport

- **Transport:** UTF-8 NDJSON over `stdin` (host → sidecar) and `stdout`
  (sidecar → host). Diagnostics belong on `stderr`.
- **Protocol version:** `1` (`"v": 1`).
- **Frame limit:** Each NDJSON line is bounded at `16 MiB` (`maxFrameBytes = 16 * 1024 * 1024`).
- **Concurrency:** The Go multiplexer (`Mux.Serve`) reads frames on one reader
  goroutine. Reverse-call replies (`"reply" != null`) resolve pending futures
  synchronously on the reader goroutine so active request handlers never
  deadlock; inbound `"op"` requests run concurrently on tracked goroutines.
- **Shutdown:** EOF on `stdin`, context cancellation, or `sidecar.shutdown`
  unblocks all pending reverse calls with an error reply and closes active
  runtimes and temporary staging directories.

### Envelope shape

Every frame in either direction is a JSON object matching `Envelope`:

```json
{
  "v": 1,
  "id": "req_1",
  "op": "sidecar.hello",
  "params": {},
  "result": {},
  "error": { "code": "sidecar_error", "message": "..." },
  "event": { "type": "text.delta", "data": {} },
  "call": { "op": "unit.invoke", "unit": "lookup_order", "kind": "tool", "input": {}, "context": {} },
  "reply": { "ok": true, "output": {}, "effects": {}, "suspended": {}, "error": {} }
}
```

| Frame kind | Direction | Fields set |
| --- | --- | --- |
| Request | Host → Sidecar | `v`, `id`, `op`, optional `params` |
| Result response | Sidecar → Host | `v`, `id`, `result` |
| Error response | Sidecar → Host | `v`, `id`, `error` (`{code, message}`) |
| Stream event | Sidecar → Host | `v`, `id` (matches request `id`), `event` (`{type, data}`) |
| Reverse call | Sidecar → Host | `v`, `id` (`cb_<seq>`), `call` |
| Reverse reply | Host → Sidecar | `v`, `id` (matches `call` `id`), `reply` |

Malformed JSON lines emit an error envelope with `id: ""` and
`code: "invalid_json"` without closing the stream.

## Control operations

### `sidecar.hello`

Reports versions. A company CLI also starts the original agent of its pack and
describes it. If that fails, the reply is a `sidecar_error`, and every later
`sidecar.hello`, `policy.*` and `pack.*` request tries again.

- **Params:** omitted or `{}`.
- **Result (`HelloResult`):**

```json
{
  "version": 1,
  "cli_version": "0.6.0",
  "pack": {
    "name": "support-agent",
    "version": "1.2.0",
    "command": "acme",
    "instructions": "Help customers with their orders.",
    "tools": [{ "name": "lookup_order", "description": "Find an order.", "input_schema": { "type": "object" } }],
    "holds_answers": true,
    "python_project": "[project]\ndependencies = [\"httpx\"]\n"
  }
}
```

Standard `harnest` sends no `pack`. A host that expects one must stop then.
`tools` contains subagents and skills, and leaves out tools that a user
interface answers. With `holds_answers`, hooks check the finished answer, so the
host must not show parts of it earlier.

### `sidecar.ping`

Health check returning `{"ok": true}`.

### `sidecar.shutdown`

Returns `{"ok": true}` and stops the multiplexer loop, tearing down active
embedded loop turns, runtimes, and temporary staging directories.

## Pack operations

### `policy.*`

The host reports each step of its turn, and gets the decision of the pack's
rules and hooks. All steps share one request and one reply. The payload that a
hook sees is the same as in a Harnest agent.

Every request (`PolicyRequest`) can have `framework`, `agent_name`, `run_id`,
`session_id`, `call_id` and `principal`. The other fields depend on the step:

| Step | Fields | What `output` means in the reply |
| --- | --- | --- |
| `policy.before_invoke` | `input` | Answer the user with it, without the agent |
| `policy.before_model` | `provider`, `model`, `tools`, `messages` | Use it as the model's answer |
| `policy.after_model` | `provider`, `model`, `text`, `input_tokens`, `output_tokens`, `tool_calls` | Replaces the model's answer |
| `policy.before_tool` | `tool`, `args` | Use it as the result, without running the tool |
| `policy.after_tool` | `tool`, `args`, `result` | Replaces the result |
| `policy.on_tool_error` | `tool`, `error` | |
| `policy.after_invoke` | `text` | Replaces the final answer |
| `policy.on_error` | `error` | |

The reply (`PolicyReply`) contains:

- `decision`: `"allow"`, `"deny"` or, for a tool, `"require_approval"`.
- `reason`, and `on_deny` for tools: `"end_run"` stops the run, while
  `"tell_model"`, the default, gives the reason to the model.
- `approval_prompt`: the question for a person.
- `input`: replaces the user's message or the tool's arguments. It can come with
  `require_approval`, so ask about the new arguments.
- `model_override`, `hide_tools`, `allowed_tools` (`null` means all) and
  `system_directives` for the next model call.

### `pack.tool_call`

Runs one tool of the pack. Send `policy.before_tool` first and
`policy.after_tool` afterwards, as for the host's own tools.

- **Params (`PackToolCall`):** `name`, `args`, `run_id`, `session_id`,
  `call_id`, `principal`.
- **Result:** `{"output": ...}`, or `{"error": "..."}` when the tool failed in a
  way that the model can correct. Unknown tools and tools that pause for a
  person are a `sidecar_error`.

### `pack.end_run`

Forgets the token count of the run in `run_id`. Send it when a run ends in any
way.

## Embedded loop operations

### `loop.init`

Compiles a host-supplied `describe.app` IR manifest and unit descriptors into a
live `goruntime.WiredRuntime`, applying any configured Packs non-relaxably ahead
of host-supplied units and hooks. Replaces any previous embedded loop runtime.

- **Params (`LoopInitRequest`):**
  - `app`: JSON `agentir.Document` manifest (defaults `apiVersion`,
    `metadata.name: "embedded-app"`, and `runtime.python.packaging: "none"` if
    omitted; placeholder `tools`, `tasks`, `crons`, and `hooks` maps are
    replaced with descriptor-bound reverse executors).
  - `units`: array of `procunit.UnitDescriptor` entries (`name`, `kind`:
    `tool` | `task` | `cron` | `hook`, `description`, `input_schema`,
    `options`: `approval`, `on_deny`, `permission`, `client_tool`,
    `private_input`, `durable`, `timeout_seconds`, `queue`, `schedule`).
  - `base_dir` is the optional runtime directory.
  - `bundle` selects a trusted compiled directory instead of `app` and `units`.
  - `workspace` optionally supplies a project `directory` for local development
    routes. Source writes require `editable: true` and a local caller.
- **Result:** `HelloResult`.

### `loop.serve`

Starts the initialized runtime’s HTTP server. Returns its base URL. The default
is an ephemeral loopback listener. A non-loopback `host` requires `allow_remote`
set to true. The optional `port` and the project’s TLS settings apply before
the server starts. Closing the runtime drains its listener.

### `loop.evaluate`

Replays `set` (an EvalSet object) with optional `config` containing `trajectory`
(`business` or `strict`), `criteria` and `customMetrics`. The host’s `user_id`
overrides any identity in the suite. Each replay has isolated sessions and
skips live background learning. Real model and tool calls can still have side
effects. Returns an `EvalRunResult` document including the project judge scores.

### `loop.run`

Executes one embedded Harnest Loop turn.

- **Params (`LoopRunRequest`):** `run_id` (generated as `run_<unixnano>` if
  omitted), `session_id`, `input`, optional `state` and `metadata`, `stream` (boolean), `principal`.
- The optional `format` field selects `text`, `json` or `ndjson`. Formatted calls
  emit `output.line` events with the complete newline-terminated `data.line`.
  NDJSON includes incremental stream events before the final JSON result.
- **Streaming:** when `stream: true`, zero or more `event` envelopes
  (`{type, data}`) sharing the request `id` precede the terminal response.
- **Result:** `contract.RunResult` (`status`, `text`, `output`, `state_delta`,
  `suspend`, `error_code`, `error_message`, `metadata`).

### `loop.resume`

Resumes a previously suspended embedded turn.

- **Params (`LoopResumeRequest`):** `run_id`, `session_id`, `continuation_id`
  (required), `reason`, `approved` (optional boolean merged into
  `payload.approved`), `state`, `payload`, `stream`, `principal`.
- **Streaming:** identical to `loop.run` when `stream: true`.
- **Result:** `contract.RunResult`.

### `loop.cancel`

Cancels the active embedded turn matching `run_id`.

- **Params (`LoopCancelRequest`):** `run_id`.
- **Result:** `{"ok": true}` if an active run was canceled, `{"ok": false}`
  otherwise.

### `loop.close`

Drain the loop and release model lifecycles, telemetry exporters and managed resources.
Hosts keep accepting reverse calls until they receive `{"ok":true}`, then close the sidecar.
The host supplies the verified `principal.user_id` and optional `principal.claims` on each run and resume.

### `loop.host_call`

Dispatches a unit protocol v1 host helper operation (`state.*`, `memory.*`,
`journal.*`, `credentials.*`, etc.) issued by a live host closure during an
embedded `unit.invoke` or `unit.resume` call.

- **Params (`LoopHostCallRequest`):** `run_id`, `call_id`, `session_id`, `op`,
  `args`.
- **Result (`LoopHostCallReply`):** `ok`, optional `value`, `error_kind`,
  `error_message`.

For reverse calls that supply `ctx.host_call_id`, echo that value as the host operation's
`call_id` while retaining the original `ctx.call_id` for application code. This isolates concurrent
calls to the same unit. A provider may use `model.delta` only during its active model stream.

## Reverse calls: `unit.invoke` and `unit.resume`

While executing `loop.run` or `loop.resume`, the Go runtime invokes host-owned
in-memory closures (tools, tasks, crons, and lifecycle hooks) by emitting a
`ReverseCall` frame with a generated ID (`cb_<seq>`):

- `unit.invoke` executes a tool, task, cron, or lifecycle hook handler.
- `unit.resume` resumes a suspended tool whose executor implements
  `ResumableToolExecutor`, passing `{approved, reason, state}` in `input`.

```json
{
  "v": 1,
  "id": "cb_1",
  "call": {
    "op": "unit.invoke",
    "unit": "lookup_order",
    "kind": "tool",
    "input": { "order_id": "ord_42" },
    "context": { "run_id": "run_1", "call_id": "call_1", "session_id": "s_1" }
  }
}
```

For `kind: "hook"`, `input` contains the serialized `contract.HookRequest`
(normalized with `phase`, `invocation_id`, `session_id`, `call_id`, `payload`),
and `context` includes `phase`, `run_id`, `call_id`, and `session_id`.

The host replies with a matching `id`:

```json
{
  "v": 1,
  "id": "cb_1",
  "reply": {
    "ok": true,
    "output": { "status": "shipped" }
  }
}
```

| Field | Meaning |
| --- | --- |
| `ok` | `true` on success, `false` on host error. |
| `output` | Tool/task/cron output value, or `contract.HookResponse` mutation object for `kind: "hook"`. |
| `effects` | Optional side-effect metadata map. |
| `suspended` | Optional `{message, state}` for mid-call suspension (mapped to `SuspendInfo{Reason: "approval"}` for tools/tasks/crons). |
| `error` | Optional `{message, retryable}` when `ok` is `false`. |

## Error codes

| Code | Meaning |
| --- | --- |
| `invalid_json` | Inbound line could not be decoded as a JSON `Envelope`. |
| `unsupported_op` | Unknown `op` value, or a `loop.*` request to a company CLI. |
| `sidecar_error` | Handler returned an error (invalid params, unknown pack tool, a pack that cannot start, a request for a pack to standard `harnest`, missing `loop.init`, IR validation failure, or execution error). |

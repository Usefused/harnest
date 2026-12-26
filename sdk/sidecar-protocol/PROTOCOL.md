# SidecarProtocol v1 (stdio NDJSON)

`SidecarProtocol v1` is the bidirectional newline-delimited JSON (NDJSON) wire
protocol spoken between a host SDK process (Python `harnest`, Node/TypeScript
`@harnest/unit` / `@harnest/sdk`) and the pure-Go Harnest sidecar launched via
`harnest sidecar [--governance DIR]... [--cwd DIR]`.

It powers two workflows over one multiplexed stdin/stdout stream pair:

1. **In-app framework governance** (`policy.*` and `pack.tool_call`) for
   existing Google ADK and LangGraph applications.
2. **Embedded native Harnest Loop runtimes** (`loop.init`, `loop.run`,
   `loop.resume`, `loop.cancel`, `loop.host_call`, `loop.close`) with live streaming events
   and outbound reverse `unit.invoke`/`unit.resume` calls back into host-owned
   closures.

> **Source of truth:** `internal/sidecar/protocol.go`, `internal/sidecar/mux.go`,
> `internal/sidecar/policy.go`, and `internal/sidecar/embedded_loop.go`.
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

Initializes the active Pack governance runtime (or reports the initialized
embedded loop runtime) and advertises protocol metadata and Pack-contributed
tools.

If any configured pack fails to load or the packs conflict, the sidecar
returns `sidecar_error`. Subsequent handshakes, policy calls, pack tool calls,
and `loop.init` retry loading the packs. The sidecar caches the first successful
composition for the lifetime of the process.

- **Params:** omitted or `{}`.
- **Result (`HelloResult`):**

```json
{
  "version": 1,
  "cli_version": "0.6.0",
  "has_governance": true,
  "packs": [{ "name": "acme-guard", "version": "1.0.0", "digest": "sha256:..." }],
  "pack_details": [
    {
      "name": "acme-guard",
      "version": "1.0.0",
      "dir": "/cache/harnest/pack-binaries/acme-guard-.../pack",
      "digest": "...",
      "enforcement": "strict",
      "packages": ["pydantic>=2.0"],
      "has_pack_py": true,
      "wheels_dir": "/cache/harnest/pack-binaries/acme-guard-.../wheels"
    }
  ],
  "pack_tools": [
    { "name": "policy_lookup", "description": "Look up company policy.", "input_schema": { "type": "object" } }
  ]
}
```

Internal Pack hook units (`_pack_*`) and host-owned `native_go` reverse-call
units are excluded from `pack_tools`. `pack_details` advertises every loaded
pack (even those without a `governance:` block) so Python SDKs can verify
required `packages` and auto-load `pack.py` from stamped binaries.

### `sidecar.ping`

Health check returning `{"ok": true}`.

### `sidecar.shutdown`

Returns `{"ok": true}` and stops the multiplexer loop, tearing down active
embedded loop turns, runtimes, and temporary staging directories.

## Policy & Pack operations

When `loop.init` has already been called, `policy.*` and `pack.tool_call`
evaluate against the embedded loop runtime (which already has composed Packs
applied). Otherwise they lazily construct a standalone Pack-only `goruntime`
instance backing composed `pack.yaml` rules and Pack hooks/tools.

All `policy.*` requests accept optional `framework`, `agent_name`, `run_id`,
`session_id`, and `principal` fields.

### `policy.before_invoke` / `policy.after_invoke`

- **Params (`PolicyInvokeRequest`):** `framework`, `agent_name`, `run_id`,
  `session_id`, `input` (`before_invoke`), `text`, `output`, `error`
  (`after_invoke`), `principal`.
- **Result (`PolicyInvokeReply`):** `decision` (`"allow"` | `"deny"`),
  optional `reason`, `short_circuit_text`, `rewritten_input`,
  `rewritten_output`.

### `policy.before_tool`

- **Params (`PolicyBeforeToolRequest`):** `framework`, `agent_name`, `run_id`,
  `session_id`, `call_id`, `tool` (required), `args`, `principal`.
- **Result (`PolicyBeforeToolReply`):** `decision` (`"allow"` | `"deny"` |
  `"require_approval"`), optional `reason`, `on_deny` (`"tell_model"` |
  `"end_run"`, defaults to `"tell_model"`), `approval_prompt`, `modified_args`.

Hook execution errors are surfaced as structured `deny` replies with
`on_deny: "tell_model"`.

### `policy.after_tool`

- **Params (`PolicyAfterToolRequest`):** `framework`, `agent_name`, `run_id`,
  `session_id`, `call_id`, `tool` (required), `args`, `result`, `error`,
  `principal`.
- **Result (`PolicyAfterToolReply`):** optional `drop` (boolean),
  `rewritten_result`.

### `policy.before_model`

- **Params (`PolicyBeforeModelRequest`):** `framework`, `agent_name`, `run_id`,
  `session_id`, `provider`, `model`, `tools`, `principal`.
- **Result (`PolicyBeforeModelReply`):** `decision` (`"allow"` | `"deny"`),
  optional `reason`, `model_override`, `hide_tools`, `system_directives`.

### `policy.after_model`

- **Params (`PolicyAfterModelRequest`):** `framework`, `agent_name`, `run_id`,
  `session_id`, `provider`, `model`, `input_tokens`, `output_tokens`, `text`,
  `principal`.
- **Result (`PolicyAfterModelReply`):** `decision` (`"allow"` | `"deny"`),
  optional `reason`, `rewritten_output`.

### `pack.tool_call`

Executes a Pack-contributed tool by name on the active runtime.

- **Params (`PackToolCallRequest`):** `name`, `args`, `run_id`, `session_id`,
  `call_id`, `principal`.
- **Result:** the tool's JSON output value directly. Errors return an RPC error
  envelope with `code: "sidecar_error"`.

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
    Compile governance packs into that directory before loading it.
  - `workspace` optionally supplies a project `directory` for local development
    routes. Source writes require `editable: true` and a local caller.
- **Result:** `HelloResult` reflecting the initialized runtime, packs, and
  pack-contributed tools.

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
| `unsupported_op` | Unknown `op` value. |
| `sidecar_error` | Handler returned an error (invalid params, unknown pack tool, missing `loop.init`, IR validation failure, or execution error). |

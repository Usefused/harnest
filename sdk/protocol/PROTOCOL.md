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
| `op` | string | `describe`, `invoke`, or `resume` |
| `unit` | string | Unit name from `describe`. Absent for `describe` |
| `input` | object | Unit input, valid against the unit's `input_schema`. `invoke` only |
| `state` | any JSON | The `state` the unit returned when it suspended. `resume` only |
| `decision` | object | `{"approved": true|false}`. `resume` only |
| `ctx` | object | Invocation context, below |

`ctx` fields: `invocation_id` (string, the Harnest agent run the call belongs
to; every call in one run shares it), `call_id` (string, unique to this call),
`principal` (string or null), and `deadline_ms` (integer milliseconds the unit
may run, or null).

### Response

Exactly one of `done`, `suspend`, `failed`, or `describe`, plus `v` and `id`.

```json
{"v": 1, "id": "r-1", "done": {"status": "refunded"}, "effects": []}
{"v": 1, "id": "r-1", "suspend": {"reason": "approval", "message": "Refund £250?", "state": {"order_id": "A1"}}}
{"v": 1, "id": "r-1", "failed": {"message": "provider timeout", "retryable": true}}
{"v": 1, "id": "d-1", "describe": {"units": []}}
```

- `done` holds the unit's JSON result. `effects` is optional (default `[]`).
- `suspend.reason` is `approval` in version 1. `message` is shown to the
  approver. `state` is opaque JSON that Harnest stores and returns on `resume`.
- `failed.retryable` is advisory in version 1: queued tasks retry up to their
  `max_retries` either way.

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
| `resumable` | boolean | True when the unit can handle `resume` |
| `options` | object | Below |

Options by kind:

- tool: `approval` (string message, optional; Harnest asks a human before
  every call), `on_deny` (`tell_model` or `end_run`, default `tell_model`; what
  happens after the human denies `approval`), `timeout_seconds` (integer,
  optional).
- task: `queue` (string, default `default`), `max_retries` (integer 0–100,
  default 3), `timeout_seconds`.
- cron: `schedule` (five-column UTC cron expression, required), `queue`,
  `max_retries`, `timeout_seconds`.
- hook: `timeout_seconds` (integer, optional). Private host-invoked lifecycle
  or sidecar callback (declared in `hooks/`). Hooks are never exposed to the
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

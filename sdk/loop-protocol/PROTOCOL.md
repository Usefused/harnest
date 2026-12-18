# Harnest `LoopProtocol` v1 Specification

Status: Normative contract (`v: 1`)

`LoopProtocol v1` lets any external agent loop (Google ADK, LangGraph, CrewAI, or custom Go/Python/Java/TypeScript services) plug into the Harnest Go runtime as either a root `entrypoint` or a node/subagent inside a Harnest `Graph`, without modifying the framework's internal logic.

## 1. Design Principles

1. **Framing parity with `sdk/protocol`:** Co-located sidecars reuse newline-delimited JSON (`NDJSON`) envelopes with `"v": 1`, correlation `"id"`, and reverse `"call"` / `"reply"` frames keyed by `"seq"`.
2. **Protocol neutrality:** Streaming events mirror OpenAI Responses, AG-UI, and MCP conventions so the Harnest Go server projects external-loop turns onto `/responses` SSE, A2A, and AG-UI uniformly.
3. **Human-wait safety:** Deadlines pause automatically while a reverse `approval.request` or `client_tool.request` waits for a human response.

## 2. Transports

### 2.1 `stdio` / `unix` (Co-located Sidecar)

- One UTF-8 JSON object per line (`\n`-delimited) over stdin/stdout or a Unix domain socket.
- `stdout` is strictly reserved for `LoopProtocol` frames; diagnostics MUST go to `stderr`.
- Concurrent reverse calls (`call`/`reply`) may interleave with streaming `event` lines before the terminal response (`done`, `suspend`, or `failed`).

### 2.2 `http_sse` (Remote Loop Service)

- `GET /harnest/loop/v1/describe` → returns the `initialized` payload JSON.
- `POST /harnest/loop/v1/run` → accepts a `run` request JSON body and responds with `Content-Type: text/event-stream` emitting `event: <frame-kind>\ndata: <json-frame>\n\n` where `<json-frame>` uses the identical JSON envelope shapes defined below.
- `POST /harnest/loop/v1/resume` → accepts a `resume` request JSON body and responds with `text/event-stream`.
- `POST /harnest/loop/v1/cancel` → accepts `{"v": 1, "id": "...", "op": "cancel", "run_id": "..."}` and acknowledges cancellation (`200 OK` / `202 Accepted`).
- Reverse harness callbacks on `http_sse` (when supported) use the harness callback base URL and bearer token provided in `run.ctx.callback_url` / `run.ctx.callback_token`, or an optional upgraded WebSocket channel.

## 3. Lifecycle & Control Messages

### 3.1 `initialize`

Harness → Loop:

```json
{
  "v": 1,
  "id": "init-1",
  "op": "initialize",
  "harness": {
    "version": "0.6.0",
    "capabilities": ["tools", "assets", "state", "approvals", "client_tools", "journal", "credentials"]
  }
}
```

Loop → Harness:

```json
{
  "v": 1,
  "id": "init-1",
  "initialized": {
    "name": "adk_billing",
    "framework": "adk",
    "capabilities": {
      "streaming": true,
      "resume": true,
      "cancel": true,
      "external_tools": true,
      "state_delta": true,
      "reasoning": true,
      "multimodal": false
    },
    "input_schema": null,
    "output_schema": null
  }
}
```

### 3.2 `run`

Harness → Loop:

```json
{
  "v": 1,
  "id": "run-42",
  "op": "run",
  "run": {
    "run_id": "resp_01J...",
    "session_id": "sess_01J...",
    "input": { "type": "text", "text": "Refund order #123" },
    "messages": [
      { "role": "user", "content": [{ "type": "text", "text": "Hi" }] },
      { "role": "assistant", "content": [{ "type": "text", "text": "How can I help?" }] }
    ],
    "state": { "tier": "enterprise" },
    "metadata": {},
    "tools": [
      { "name": "lookup_order", "description": "Fetch order details", "input_schema": { "type": "object" } }
    ],
    "budget": { "max_steps": 20, "max_tokens": 32000 },
    "ctx": {
      "invocation_id": "resp_01J...",
      "principal": { "user_id": "u-1", "claims": { "org": "acme" } },
      "deadline_ms": 300000
    }
  }
}
```

### 3.3 `resume`

Harness → Loop:

```json
{
  "v": 1,
  "id": "run-42-r1",
  "op": "resume",
  "resume": {
    "run_id": "resp_01J...",
    "continuation_id": "apr_01J...",
    "reason": "approval",
    "state": { "opaque_loop_checkpoint": "..." },
    "payload": { "approved": true }
  }
}
```

### 3.4 `cancel`, `health`, `shutdown`

- `cancel`: `{"v": 1, "id": "cancel-1", "op": "cancel", "run_id": "resp_01J..."}` → terminal `done` or `failed` (`code: "cancelled"`) for the target `run_id`, plus `{"v": 1, "id": "cancel-1", "ok": true}` acknowledgement.
- `health`: `{"v": 1, "id": "health-1", "op": "health"}` → `{"v": 1, "id": "health-1", "ok": true}`.
- `shutdown`: `{"v": 1, "id": "stop-1", "op": "shutdown"}` → `{"v": 1, "id": "stop-1", "ok": true}` followed by clean process exit (`0`).

## 4. Streaming Events & Terminal Envelopes

During a `run` or `resume`, the loop MAY emit zero or more `event` envelopes sharing the request `"id"`, and MUST emit exactly one terminal envelope (`done`, `suspend`, or `failed`):

```json
{"v": 1, "id": "run-42", "event": {"type": "step.started", "step": 1}}
{"v": 1, "id": "run-42", "event": {"type": "reasoning.delta", "text": "Checking order..."}}
{"v": 1, "id": "run-42", "event": {"type": "tool.call", "call_id": "tc-1", "name": "lookup_order", "input": {"order_id": "123"}}}
{"v": 1, "id": "run-42", "event": {"type": "tool.result", "call_id": "tc-1", "name": "lookup_order", "output": {"status": "paid"}}}
{"v": 1, "id": "run-42", "event": {"type": "text.delta", "text": "Your order #123 is paid."}}
{"v": 1, "id": "run-42", "event": {"type": "state.delta", "delta": {"last_order_id": "123"}}}
{"v": 1, "id": "run-42", "event": {"type": "usage", "input_tokens": 412, "output_tokens": 64, "cached_tokens": 250}}
```

Terminal envelopes:

```json
{"v": 1, "id": "run-42", "done": {"text": "Your order #123 is paid.", "result": null, "metadata": {}}}
{"v": 1, "id": "run-42", "suspend": {"reason": "approval", "continuation_id": "apr_01J...", "message": "Approve refund?", "payload": {"amount": 5000}, "state": {"checkpoint": "..."}}}
{"v": 1, "id": "run-42", "failed": {"code": "model_error", "message": "upstream 503", "retryable": true}}
```

## 5. Bidirectional Harness Callbacks (`call` / `reply`)

While executing a `run` or `resume`, the loop MAY invoke Harnest capabilities by sending a `call` frame tagged with the active `"id"` and a unique callback `"seq"`:

Loop → Harness:

```json
{"v": 1, "id": "run-42", "seq": 1, "call": {"op": "tool.call", "name": "lookup_order", "input": {"order_id": "123"}}}
```

Harness → Loop:

```json
{"v": 1, "id": "run-42", "seq": 1, "reply": {"ok": true, "output": {"status": "paid"}}}
```

On failure:

```json
{"v": 1, "id": "run-42", "seq": 1, "reply": {"ok": false, "error": {"code": "denied", "message": "approval rejected"}}}
```

### Supported Callback Operations

| `call.op` | Purpose |
| --- | --- |
| `tool.call` | Execute a Harnest-owned tool (Go, WASM, MCP, Python unit, or subagent); approvals and durability apply automatically |
| `approval.request` | Pause for human approval (returns `{approved, reason}` or requests suspend when durable) |
| `client_tool.request` | Request browser/client-side tool execution and await result |
| `asset.get` / `asset.put` | Read or write session-scoped binary/media assets |
| `state.get` | Read latest session public/server state |
| `credential.get` | Fetch principal-scoped credential handle |
| `journal.get` / `journal.put` | Opt-in durable step journaling for replay-safe side effects |

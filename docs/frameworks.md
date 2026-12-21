# Framework governance & embedded runtimes

Harnest provides two integration models alongside standalone folder agents:

1. **In-app governance** for Google ADK (`harnest.adk`), LangGraph
   (`harnest.langgraph`), and unified `harnest.govern` / `harnest.Runtime`
   Python applications — keep your own runner, event loop, checkpointer, and
   dependencies.
2. **Embedded `Runtime`** in Go (`harnest.dev/harnest/embedded`, in-process),
   Node/TypeScript (`@harnest/unit`), and Python (`harnest`) — run the native
   Harnest Loop inside your host process while keeping tools, tasks, crons, and
   hooks as live in-memory closures.

Node/TypeScript and Python integrations communicate over `SidecarProtocol v1`
(`harnest sidecar`), while Go hosts run directly in-process.

Both SDKs install 100% offline from the `harnest` binary, which stamps its own
executable path into `_sidecar_binary.py` / `_sidecar_binary.js` so users never
invoke `harnest sidecar` manually:

```bash
harnest sdk install python          # installs unit + harnest + PEP 376 dist-info
harnest sdk install node            # installs @harnest/unit + @harnest/sdk
```

To vendor pure-source copies instead of installing into a virtualenv or
`node_modules`:

```bash
harnest sdk export python --output ./vendor/harnest-sdk
harnest sdk export node --output ./vendor/harnest-unit
```

---

## Unified `govern()` and `Runtime()` in Python

Top-level `harnest.govern(target, pack=...)` and `harnest.Runtime(target, pack=...)`
share the exact same governance code path (without eagerly importing optional
framework packages until a matching target object is passed). Passing an
existing Google ADK `App`/`Runner`/`BaseAgent` or LangGraph
`StateGraph`/`CompiledStateGraph` delegates directly to `harnest.adk.govern` or
`harnest.langgraph.govern` — strictly to govern existing apps, never to author
new agents using ADK or LangGraph as the loop.

```python
from harnest import Runtime, govern

# Option 1: attach governance in place and keep calling your own Runner/graph
govern(app_or_graph, pack="./company-pack")

# Option 2: unified Runtime wrapper exposing .framework, .governed, .core, .run()
async with Runtime(app_or_graph, pack="./company-pack") as rt:
    result = await rt.run("Check order 42")
    print(result.text)
```

## Company `pack.py` plugins and required `packages`

Python platform teams can place an optional `pack.py` beside `pack.yaml`
([sdk/python/harnest/pack.py](../sdk/python/harnest/pack.py)) exporting a
`GovernancePack` (alias `Pack`) to attach in-process ADK/LangGraph governance
and verify required Python packages:

```python
from harnest import GovernancePack

pack = GovernancePack(packages=["pydantic>=2.0"])

@pack.adk_plugin
def corp_adk_plugin(ctx):
    return CorpAuditPlugin(pack_name=ctx.pack_name)

@pack.langgraph_callbacks
def corp_lg_callback(ctx):
    return CorpCallbackHandler()

@pack.langgraph_middleware
def corp_lg_middleware(ctx, graph):
    return graph
```

- **Plugin ordering:** ADK packs pin `[HarnestPlugin, *pack_adk_plugins, *user_plugins]`
  ahead of user plugins (including future `register_plugin()` calls).
- **Package verification:** `packages:` entries from `pack.yaml` and `pack.py`
  (PEP 508 requirements, local `.whl` files, or package directories) are checked
  via `importlib.metadata` — missing or incompatible packages raise
  `PolicyDeniedError` under `strict` mode (default) or log under `warn`.
- **Stamped binaries:** When `pack=` is omitted, `sidecar.hello` returns
  `pack_details` so stamped-binary packs automatically load `pack.py` and verify
  their bundled `wheels/` without double-loading explicit `pack=` paths.

---

## In-app Google ADK governance (`harnest.adk`)

Implemented in [sdk/python/harnest/adk.py](../sdk/python/harnest/adk.py). Core
`harnest` stays zero-dependency; `google-adk` and `google-genai` are imported
lazily only when `harnest.adk` is imported and called.

```python
from google.adk.apps import App
from google.adk.runners import Runner
from harnest.adk import govern

governed_app = govern(app, pack="./company-pack")
runner = Runner(app=governed_app, session_service=session_service)
```

- `govern(target, pack=...)` accepts an ADK `App`, `Runner`, or
  `BaseAgent`/`LlmAgent`.
- Pins `HarnestPlugin` at `plugins[0]` so Fused governance executes ahead of
  any user-registered ADK plugins.
- Enforces `policy.before_invoke`, `policy.after_invoke`,
  `policy.before_model`, `policy.after_model`, `policy.before_tool`, and
  `policy.after_tool` over `SidecarProtocol v1`.
- Applies `model_override`, `hide_tools` (removing `FunctionDeclaration`
  entries from `config.tools` while keeping `tools_dict` intact so hallucinated
  calls still hit `before_tool` for structured denial), and `system_directives`
  returned by `policy.before_model`.
- Recovers `ApprovalRequiredError` and `PolicyDeniedError` through ADK
  `PluginManager` `RuntimeError` cause chains (via both instance and idempotent
  class-level `Runner.run_async` unwrapping).
- Delegates `require_approval` to ADK's native `ToolContext.request_confirmation`
  pause/resume flow when no in-process `approval_handler` is configured.
- Supports optional `approval_handler` callbacks and Pack-contributed tools via
  `pack.tool_call`.

---

## In-app LangGraph governance (`harnest.langgraph`)

Implemented in
[sdk/python/harnest/langgraph.py](../sdk/python/harnest/langgraph.py). Optional
`langgraph` and `langchain-core` dependencies are imported lazily.

```python
from harnest.langgraph import govern

# Option 1: govern an uncompiled StateGraph before compiling
graph = govern(builder, pack="./company-pack").compile(checkpointer=checkpointer)

# Option 2: govern an already-compiled graph
graph = govern(compiled_graph, pack="./company-pack")
```

- Walks `ToolNode` nodes and wraps each tool's `ainvoke` idempotently (unwrapping
  `ToolCall` envelopes and returning `ToolMessage` denials) so Pack rules
  enforce allow/deny/approval, rewrite `modified_args`, and redact or replace
  outputs via `rewritten_result`.
- Instruments reachable `BaseChatModel._agenerate` instances so `model_override`,
  `hide_tools`, `system_directives`, and `after_model` text rewrites apply on
  the wire without double-firing callbacks.
- Injects a LangChain `AsyncCallbackHandler` enforcing `policy.before_model` /
  `policy.after_model` (including token usage accounting) and non-`ToolNode`
  tool calls.
- When a tool hits `require_approval` inside a checkpointed LangGraph run,
  calls `langgraph.types.interrupt({"tool", "args", "prompt", "call_id"})` so
  standard LangGraph resume flows handle approval natively. Outside a
  checkpointed runnable context, raises `ApprovalRequiredError`.
- On denial, honors `on_deny`: `"end_run"` raises `PolicyDeniedError`, while
  `"tell_model"` returns `{"error": ..., "denied_by_policy": True}` to the
  model.

---

## Embedded `Runtime` (native Go loop in Node/TS & Python)

Embedded `Runtime` executes the pure-Go `goruntime` turn loop inside
`harnest sidecar` while keeping your host app's tool, task, cron, and hook
closures live in memory via reverse `unit.invoke` RPCs. Passing `pack` is
optional.

### Node / TypeScript (`@harnest/unit`)

Implemented in [sdk/node/runtime.js](../sdk/node/runtime.js):

```ts
import { agent, model, tool, Runtime, s } from "@harnest/unit";

const lookupOrder = tool({
  name: "lookup_order",
  description: "Fetch order status by ID.",
  input: s.object({ orderId: s.string().describe("Order identifier") }),
  run: async (_ctx, { orderId }) => ({ orderId, status: "shipped" }),
});

const support = agent({
  name: "support",
  model: model.fromOpenAIEnvironment(),
  instructions: "Help customers track orders.",
  tools: [lookupOrder],
});

const rt = await Runtime.start(support, { pack: "./company-pack" });
try {
  const res = await rt.run("Where is order ord_42?");
  console.log(res.text);

  for await (const ev of rt.stream("Check ord_99 too")) {
    if (ev.type === "turn.done") console.log(ev.data.text);
  }
} finally {
  await rt.close();
}
```

Supports `Runtime.start(app, { pack })`, `rt.run(input, options)`,
`rt.stream(input, options)` (yields live events followed by `turn.done`),
`rt.resume(continuationId, options)`, `rt.close()`, and `await using` via
`Symbol.asyncDispose`.

### Python (`harnest`)

Implemented in [sdk/python/harnest/runtime.py](../sdk/python/harnest/runtime.py):

```python
from harnest import Agent, Model, Runtime, tool

@tool(description="Fetch order status by ID.")
def lookup_order(order_id: str) -> dict:
    return {"order_id": order_id, "status": "shipped"}

root = Agent(
    name="support",
    model=Model.from_openai_environment(),
    instructions="Help customers track orders.",
    tools=[lookup_order],
)

async with Runtime(root, pack="./company-pack") as rt:
    result = await rt.run("Where is order ord_42?")
    print(result.text)
```

`Runtime.run()` and `Runtime.resume()` return a `RunResult` dataclass
(`status`, `text`, `output`, `state_delta`, `suspend`, `error_code`,
`error_message`, `metadata`).

### Go in-process (`harnest.dev/harnest/embedded`)

Go hosts can embed the Harnest Loop runtime directly in-process with isolated
`harnest.Registry` instances, zero subprocesses, and zero TCP ports
([embedded/embedded.go](../embedded/embedded.go)):

```go
reg := harnest.NewRegistry()
rt, err := embedded.Start(ctx, agent, embedded.Options{
	Registry: reg,
	Name:     "support",
	Packs:    []string{"./company-pack"},
})
defer rt.Close()

res, err := rt.Run(ctx, embedded.RunRequest{SessionID: "s1", Input: "Check order 42"}, nil)
// Or mount rt.Handler() / rt.RoundTripper() directly with zero TCP sockets.
```

Supports `Options.Packs` (non-relaxable governance applied before startup),
`rt.Run`, `rt.Resume`, `rt.Handler()`, `rt.RoundTripper()`, `rt.ToolNames()`,
and idempotent `rt.Close()`.

---

## Sidecar wire contract

Both in-app governance and embedded `Runtime` share
`SidecarProtocol v1` ([../sdk/sidecar-protocol/PROTOCOL.md](../sdk/sidecar-protocol/PROTOCOL.md)):

- `sidecar.hello` initializes composed Packs and returns `pack_tools` plus
  `pack_details` (`dir`, `packages`, `has_pack_py`, `enforcement`, `wheels_dir`).
- `policy.{before_invoke,after_invoke,before_model,after_model,before_tool,after_tool}`
  evaluate declarative `pack.yaml` rules plus polyglot Pack hooks.
- `pack.tool_call` executes Pack-contributed tools.
- `loop.{init,run,resume,cancel,host_call}` drive the embedded Go turn loop with
  live stream events, host-helper calls, and bidirectional
  `unit.invoke`/`unit.resume` reverse calls.

See [codebase/packs.md](codebase/packs.md) for Pack governance schema and
non-relaxable composition rules.

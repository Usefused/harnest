# ADK and LangGraph apps, and embedded agents

Harnest works with an app that you already have in two ways:

1. **Your company's pack in an ADK or LangGraph app.** The app keeps its own
   runner, model, checkpointer and tools, and gets everything that the original
   agent of the pack contains.
2. **A Harnest agent inside your program.** `Runtime` in Python and
   Node/TypeScript, and `embedded` in Go, run the Harnest Loop in your process
   while your tools, tasks, schedules and hooks stay ordinary functions.

Install the SDKs from the `harnest` command, without network access:

```bash
harnest sdk install python          # installs unit + harnest + PEP 376 dist-info
harnest sdk install node            # installs @harnest/sdk
```

To keep a copy in your repository instead:

```bash
harnest sdk export python --output ./vendor/harnest-sdk
harnest sdk export node --output ./vendor/harnest-sdk-node
```

---

## Add your company's pack

Your company builds one agent and compiles it to a company CLI, such as `acme`
(see [codebase/packs.md](codebase/packs.md)). One line adds that agent to an ADK
or LangGraph app:

```python
from harnest.sdk import govern

govern(app, pack="acme")
```

`pack` is the CLI's name on `PATH`, or its path. The app then has the original's:

- **instructions**, placed before your own,
- **tools**, including MCP tools, subagents and skills,
- **rules**, which are `spec.rules` in the original's `config.yaml`,
- **hooks**, which are the original's `lifecycle/` files.

Nothing is copied into your code. `govern()` starts `acme sidecar`, which runs
the original's tools and hooks in its own process, and stops with an error when
that fails. It also stops when your app has a tool with the same name as one of
the pack.

The rules and hooks apply to your own tools and models as well:

- A blocked tool never runs. With `onDeny: end_run` the run stops with
  `PolicyDeniedError`. Otherwise the model reads the refusal.
- A tool that needs approval waits. Pass `approval_handler` to decide in your
  code, or let the framework ask: ADK's tool confirmation, or LangGraph's
  `interrupt()` in a graph with a checkpointer. Without either, the run raises
  `ApprovalRequiredError`.
- When a hook changes answers, nothing is streamed before the hook has seen the
  whole answer.

The machine that runs the app needs the `acme` file for its platform. The
original's Python tools use the app's Python, and `govern()` names the packages
from the original's `pyproject.toml` that are missing. Settings that the
original needs, such as API keys, come from the environment of the app.
Local databases of the original are created in `.harnest/` of the app's working
directory.

### Google ADK

```python
from google.adk.apps import App
from google.adk.runners import Runner
from harnest.sdk import govern

app = govern(App(name="sales", root_agent=sales_agent), pack="acme")
runner = Runner(app=app, session_service=session_service)
```

`govern()` accepts an `App`, a `Runner` or an agent, and returns an `App` for an
agent. The root agent must be an `LlmAgent`. It gets the instructions and tools,
while rules and hooks apply to every agent below it too.

### LangGraph

```python
from harnest.sdk import govern

graph = govern(compiled_graph, pack="acme")
# or, before you compile it
graph = govern(builder, pack="acme").compile(checkpointer=checkpointer)
```

The graph keeps its type, and every way to run it applies the pack: `invoke`,
`stream`, `batch` and their asynchronous versions. The graph needs a `ToolNode`
for the pack's tools. `ToolNode([])` is enough when the agent has no tools of
its own. A model call gets the instructions and tools when it offers a tool that
a `ToolNode` of the graph runs. Rules and hooks apply to every LangChain model
and tool that the graph uses, also inside your node functions.

### Run one turn

`Runtime` wraps the app and gives both frameworks the same `run()`:

```python
from harnest.sdk import Runtime

async with Runtime(app_or_graph, pack="acme") as runtime:
    result = await runtime.run("Check order 42", session_id="s1", user_id="ada")
    print(result.text)
```

Inside a Python tool of a Harnest agent, `run_governed(ctx, make_app, prompt,
pack="acme")` does the same with the session and user of that agent.

### Other frameworks

`GovernanceCore` is the client behind both adapters. Report each step of your
own loop to it:

```python
from harnest.sdk import GovernanceCore
from harnest.governance import Turn

core, turn = GovernanceCore("acme"), Turn(session_id="s1", user_id="ada")
result = await core.before_tool("refund_order", args, turn)
if result is None:
    result = await core.call_pack_tool("refund_order", args, turn)
```

### What the pack cannot do here

- The app is your team's own program, so a team can remove the `govern()` line.
  An agent made with `acme init` cannot lose the original.
- A pack whose root is a workflow cannot be added, because only an agent has
  instructions and tools.
- Schedules of the original do not run in the app. Tools that the Harnest user
  interface answers are left out, and a tool that pauses for a person while it
  runs fails.
- A hook that rewrites the whole conversation stops the run. Changing the user's
  message, a tool's arguments or result, or the answer works.
- Calls that bypass the framework, such as a provider's own client library, are
  not seen. ADK live sessions and LangChain text-completion models are refused.

---

## Embedded `Runtime` (native Go loop in Node/TS & Python)

Embedded `Runtime` executes the pure-Go `goruntime` turn loop inside
`harnest sidecar` while keeping your host app's tool, task, cron, and hook
closures live in memory via reverse `unit.invoke` RPCs. An agent that is made from
your company's pack is embedded as a compiled folder instead: create it with
`acme init`, compile it, and open it with `Runtime.from_bundle(...)` in Python,
`Runtime.fromBundle(...)` in Node or `embedded.StartBundle(...)` in Go.

### Node / TypeScript (`@harnest/sdk`)

Implemented in [sdk/node/runtime.js](../sdk/node/runtime.js):

```ts
import { agent, model, tool, Runtime, s } from "@harnest/sdk";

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

const rt = await Runtime.start(support);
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

Supports `Runtime.start(app)`, `rt.run(input, options)`,
`rt.stream(input, options)` (yields live events followed by `turn.done`),
`rt.resume(continuationId, options)`, `rt.close()`, and `await using` via
`Symbol.asyncDispose`.

### Python (`harnest.sdk`)

Implemented in [sdk/python/harnest/runtime.py](../sdk/python/harnest/runtime.py):

```python
from harnest.sdk import Agent, Model, Runtime, tool

@tool(description="Fetch order status by ID.")
def lookup_order(order_id: str) -> dict:
    return {"order_id": order_id, "status": "shipped"}

root = Agent(
    name="support",
    model=Model.from_openai_environment(),
    instructions="Help customers track orders.",
    tools=[lookup_order],
)

async with Runtime(root) as rt:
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
})
defer rt.Close()

res, err := rt.Run(ctx, embedded.RunRequest{SessionID: "s1", Input: "Check order 42"}, nil)
// Or mount rt.Handler() / rt.RoundTripper() directly with zero TCP sockets.
```

Supports `rt.Run`, `rt.Resume`, `rt.Handler()`, `rt.RoundTripper()`, `rt.ToolNames()`,
and idempotent `rt.Close()`.

---

## Sidecar wire contract

The SDKs talk to `harnest sidecar` or `acme sidecar` with
[SidecarProtocol v1](../sdk/sidecar-protocol/PROTOCOL.md).

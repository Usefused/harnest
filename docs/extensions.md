# Lifecycle hooks and factories

Root `lifecycle/**/*.py` files add application lifecycle behavior without
adding tools, agents, MCP clients, or skills. Files and nested directories may
have any valid public Python name. Harnest ignores ordinary helper functions and
discovers only functions decorated through `harnest.lifecycle`.

## Application-local Harnest Extensions

Create a canonical extension package without importing its code:

```bash
harnest extensions init temporal --project ./my-agent
harnest extensions init isolated_runner --project ./my-agent \
  --capability sandbox.provider
```

The scaffold writes `extension.yaml`, `extension.py`, and `pyproject.toml`
below `extensions/<name>/`. Its distribution identity is
`harnest-extension-<name>`, which lets an extension depend on a same-named
provider SDK without becoming a self-dependency. Add its SDK requirements to
that project and refresh the application lock with the command printed by the
CLI.

Install an existing local source tree atomically by manifest identity:

```bash
harnest extensions install ../harnest-extension-temporal --project ./my-agent
```

Install a published extension by its PyPI project name or short slug:

```bash
harnest extensions install harnest-extension-threadify --project ./my-agent
# Equivalent: harnest extensions install threadify --project ./my-agent
harnest env sync ./my-agent
```

Installation validates the closed manifest, required regular entrypoint,
optional project identity, and compiler-supported layout. A regular root
`README.md` is allowed as package documentation and is copied by local and PyPI
installation; other unexpected root entries, links, and special files remain
invalid. For PyPI sources, Harnest accepts only universal `py3-none-any` wheels
for this release, then downloads the selected wheel with a bounded
transfer, verifies its published digest and package identity, extracts only the
permitted extension tree, and preserves both its dependency metadata and
packaged README for the agent's runtime lock and local inspection. Installation
never executes or imports extension code and refuses replacement unless
`--force` is explicit. Use `harnest extensions search QUERY` to discover
compatible PyPI distributions.

Every agent declares one session-store factory. Stack the durability role
on it to share a compatible provider. Only declarations from `harnest.durable`
opt into replay. A durable entrypoint leaves ordinary tasks and schedules local.

```python
from harnest import lifecycle
from harnest.lib.storage import store


@lifecycle.storage.sessions
@lifecycle.storage.durability
def storage():
    return store
```

The synchronous zero-argument factory runs once when the compiled
application is created. Harnest starts a shared resource once, uses it across
JSON, SSE, WebSocket, and framework adapters, and closes it with the
application. Replace `MemoryStore` with a durable built-in or custom store for
production. The listeners may be split across files, but duplicate,
asynchronous or incorrectly typed factories fail compilation.
Session storage cannot also be injected by the host because that would create
competing authorities. See [checkpoints.md](checkpoints.md).

## Asset storage

Durable multimodal content can use named root `@lifecycle.storage.assets("name")`
factories. Each
must be synchronous, zero-argument, uniquely named, and return an
`AssetStorage` (`AssetStore` remains a compatible import):

```python
from harnest.assets import AssetStorage, MemoryAssetStore
from harnest import lifecycle
from harnest.lib.assets import MyS3AssetStorage


@lifecycle.storage.assets("default")
def default_assets() -> AssetStorage:
    return MemoryAssetStore()


@lifecycle.storage.assets(name="media")
def media_assets() -> AssetStorage:
    return MyS3AssetStorage(bucket="agent-media")
```

The unnamed decorator configures the backward-compatible `"default"` store.
Without one, the standalone runtime installs its bounded process-local default;
other named stores remain available. Inline media without `Stored(...)` is
transient and does not use any asset store. Production implementations must
preserve opaque identifiers, authenticated user-and-session isolation, atomic
streamed writes, bounded reads, retention, and deletion. A storage may also
implement `AssetURLStorage`, generating a fresh signed URL only at the
model-call boundary. Without it, Harnest sends the bytes of files up to 3 MB for
images and 20 MB for other types. Either way the model sees a file once and reopens
it with a tool; see [multimodal-content.md](multimodal-content.md). ADK and LangGraph checkpoints
retain the scoped reference, not the URL or bytes. See
[Store and retrieve media](https://usefused.com/docs/harnest/build/models-and-libraries/store-and-retrieve-media).

Agent code reads a stored reference through the scoped capability rather than
the raw backend:

```python
payload = await context.assets.get(image)
async for chunk in context.assets.open(image):
    ...
```

The reference carries its store name. `context.assets` supplies the active
authenticated user and session, so a reference cannot cross either boundary.

## Output policy

`OutputPolicy` controls which model messages, tool activity, provider-exposed
reasoning, and model metadata become public Harnest events; it does not modify
prompts, tool execution, or model responses. The default
`subagent_messages=False` hides intermediate child-agent narration when
that message accompanies a tool call. Root-agent messages and a terminal child
or canonical answer remain visible. Tool calls and results remain visible by
default and can be hidden with `tool_activity=False`. The default
`thinking=False` keeps provider-exposed reasoning text private.
Set `agent_metadata=AgentMetadataMode.SUPPRESS` to hide normalized
model/provider details and aggregate token usage as well.

A team that intentionally presents pre-tool subagent narration can opt in with
one optional root factory:

```python
# lifecycle/output.py
from harnest import lifecycle
from harnest.output import AgentMetadataMode, OutputPolicy


@lifecycle.output_policy
def output_policy():
    return OutputPolicy(
        subagent_messages=True,
        tool_activity=False,
        thinking=True,
        agent_metadata=AgentMetadataMode.SUPPRESS,
    )
```

The narration, tool-activity, and thinking settings are booleans;
`agent_metadata` uses `AgentMetadataMode`, and all `OutputPolicy` arguments are
keyword-only. An invalid value fails when the application is compiled. Run
`harnest upgrade AGENT_DIR --apply` when moving an older project to this
contract. The factory must be synchronous, accept no arguments, and return
`OutputPolicy`. It is root-only, optional, and unique; duplicate or incorrectly
typed factories fail compilation.

The policy applies to managed and advanced roots and their subagents when they
run through Harnest. Neutral JSON, SSE, WebSocket, and playground surfaces use
the same selection in ADK and LangGraph. Direct native framework endpoints stay
framework-owned. `True` may expose provisional text that the
agent later revises, so keep the safe default unless the product deliberately
presents agent progress. The policy does not alter authored `agent`, `tools`,
`client`, or `smoke` fixtures.

## Telemetry exporters

Use one repeatable runtime factory per telemetry destination. Supplying
`traces`, `logs`, or both selects the signals sent to that destination:

```python
# lifecycle/telemetry.py
import os

from harnest import lifecycle
from harnest.telemetry import TelemetryExporter
from opentelemetry.exporter.otlp.proto.http._log_exporter import OTLPLogExporter
from opentelemetry.exporter.otlp.proto.http.trace_exporter import OTLPSpanExporter


@lifecycle.telemetry_exporter
def cloud_observability():
    return TelemetryExporter(
        name="cloud-observability",
        traces=OTLPSpanExporter(endpoint=os.environ["CLOUD_TRACES_ENDPOINT"]),
        logs=OTLPLogExporter(endpoint=os.environ["CLOUD_LOGS_ENDPOINT"]),
    )
```

Factories are synchronous, zero-argument, root-only, and may be declared in
multiple extension files. Harnest imports their modules during compilation but
calls the factories only during runtime bootstrap, after deployment environment
and secrets are available. Each factory must return one uniquely named
`TelemetryExporter` containing OpenTelemetry `SpanExporter` and/or
`LogRecordExporter` instances. Harnest adds a batch processor per signal,
flushes it at the runtime boundary, and leaves signal omission explicit. The
standard environment-configured OTLP destination remains additive. Exporters
are root-owned and process-wide, so Harnest spans and logs produced while
subagents run use the same destinations; nested agents cannot declare another
exporter set.

```python
# lifecycle/history.py
from harnest import lifecycle


@lifecycle.agent.before(order=10)
async def apply_policy(context, request):
    return request


@lifecycle.agent.after(order=20)
async def persist_result(context, result):
    await save(result)
    # None observes without replacing the result.
```

A file may define multiple listeners, and multiple files may listen to the same
phase. Execution order is explicit `order`, then relative file path, source
line, and function name. Put shared implementation in root `lib/` and import it
through `harnest.lib.*`. Nested agents cannot own extensions.

## Context resources

Use `@context.provider("name")` on a zero-argument provider to publish its returned value
throughout one invocation:

```python
from harnest import context


@context.provider("request_cache")
def request_cache():
    return {}
```

The provider runs once at the start of each invocation. Any node, tool, lifecycle
listener, or subagent executing inside that invocation can retrieve it:

```python
from harnest import context


async def recall_node(state):
    memory = context.resource("memory")
    facts = await memory.search(state["question"])
    return {**state, "memories": facts}
```

Add `@lifecycle.resource` when Harnest should instead own application-scoped
startup and reverse-order shutdown. Lifecycle ownership alone does not publish
the entered value; `@context.provider` makes that exposure explicit:

```python
# lifecycle/memory.py
import os

from google.cloud import bigquery
from harnest import context
from harnest import lifecycle
from harnest.lib.memory.bigquery import BigQueryMemory


@lifecycle.resource
@context.provider("memory")
async def memory():
    client = bigquery.Client(project=os.environ["GCP_PROJECT"])
    memory = BigQueryMemory(client, table=os.environ["MEMORY_TABLE"])
    try:
        yield memory
    finally:
        client.close()
```

Keep `BigQueryMemory` and other reusable implementations under nested root
library paths such as `lib/memory/bigquery.py`; import them as
`harnest.lib.memory.bigquery`. Namespace folders need no `__init__.py`.
Dependencies such as `google-cloud-bigquery` belong in `pyproject.toml`.

Context providers are provider factories, not tools, nodes, agents, or
invocation/model/authentication listeners. Combining those execution roles is
rejected. Names must be unique. Unknown names and calls to
`context.resource(name)` outside an active Harnest invocation fail clearly at
runtime. Storage and checkpointers remain private unless the author deliberately
publishes them with `@context.provider`. That returns the raw implementation, so agent
code must use `context.user_id` and `context.session_id`, respect leases, and
avoid mutating framework checkpoint state directly.
The compiler imports providers without connecting to external services.

Harnest binds the context around `/responses`, `/live`, direct
`run_agent_message` calls, and their managed nodes, tools, lifecycle listeners,
and subagents. A framework-specific endpoint or native ADK/LangGraph target called
outside that boundary has no Harnest context. Advanced code that needs context
must therefore run through the compiled Harnest application.

## Authentication and credentials

Authentication establishes one complete `AuthPrincipal`; credential providers
receive that principal unchanged in `CredentialRequest.principal`. Trusted
tools and library functions resolve downstream credentials through
`context.credentials`. See [authentication.md](authentication.md) for the
request-header bridge, pass-through and token-exchange policies, redaction,
queued-work behavior, and complete examples.

## Portable phases

- `authenticate(connection, principal)` runs once on each protected HTTP/SSE
  request or WebSocket handshake. It returns `AuthPrincipal` or `None`. The
  read-only `ConnectionContext` contains transport, method, path, headers,
  cookies, and query values without exposing FastAPI. The pipeline starts at
  `None`, fails closed if no listener resolves a principal, and never permits an
  established `user_id` to change. With no auth listeners, local anonymous mode
  remains enabled.
- `http.agent_principal(connection, principal)` grants permissions to the
  built-in invocation routes: `/responses`, live, AG-UI and A2A. It receives the
  same read-only `ConnectionContext` and the authenticated `AuthPrincipal`, and
  returns an `AgentRuntimePrincipal` (sync or async). Returning `None` denies
  the invocation (A2A reports hook denial as a protocol error). At most one hook is
  allowed. Without it, built-in routes run in compatibility mode with every tool
  visible, unless `server.agentPrincipal: required` is set, in which case they
  refuse with 403. Custom `AgentInvoker` routes keep passing `agent_principal=`
  themselves. Resumed approvals and client tools keep the principal of the run
  they resume. Advanced ADK also serves its native routes in required mode. They bypass this hook.

  ```python
  @lifecycle.http.agent_principal
  def grant(connection, principal):
      return AgentRuntimePrincipal.create(
          permissions=principal.claims.get("permissions", ())
      )
  ```
- `before_create_session(context, request)` (`@lifecycle.session.before_create`)
  inspects or transforms `SessionCreateRequest` (`state`, `server_state`,
  `ttl_seconds`, `hidden`) with verified `SessionPolicyContext.claims` without
  changing `session_id` or `user_id`.
- `before_list_sessions(context, query)` (`@lifecycle.session.before_list`)
  inspects or transforms `SessionListQuery` (`include_hidden`) with verified
  `SessionPolicyContext.claims` without changing `user_id`.
- `session_created(info, record)` (`@lifecycle.session.created`) observes
  committed sessions after creation.
- `before_invoke(context, request)` pipelines `InvocationRequest` values.
- `on_event(context, event)` pipelines runtime events; return `DROP_EVENT` to
  suppress one.
- `after_invoke(context, result)` pipelines `InvocationResult`. A streamed
  result is already public, so its after hook is observational.
- `on_error(context, error)` observes failures. Observer failures never replace
  the primary error.
- `before_model(context, request)` receives `ModelLifecycleContext` (exposing
  verified `claims`, `metadata`, public `state`, and `server_state`) and neutral
  `ModelCallRequest` (`model`, `messages`, `tools`, `system_directives`, plus
  `.with_model`, `.hide_tools`, `.allow_tools`, `.append_directive`); return a
  replacement, `ModelCallResponse` to short-circuit, or `None`.
- `after_model(context, response)` pipelines neutral `ModelCallResponse`.
- `on_model_error(context, error)` observes model failures without masking them.

Managed ADK and LangGraph agents lower portable model listeners through native
model callbacks/middleware while keeping provider request types private. Both
frameworks support message text edits, monotonic tool visibility narrowing (with
defense-in-depth tool-execution blocking for hidden tools), per-call model
overrides (`str`, `ModelConnector`, or framework model), per-call
`system_directives` (never persisted to agent definitions or session state), and
short-circuiting. Native opaque fields, tool calls, metadata, usage, IDs, and
structured output are preserved. Use a native framework extension only when
direct SDK internals are required. Arbitrary advanced native model calls do not
receive portable hooks automatically; configure Harnest's LiteLLM lifecycle or a
native plugin/middleware explicitly.

## Framework extensions

Use an explicit synchronous zero-argument factory when portable hooks cannot
express a framework feature:

```python
@lifecycle.framework_extension(order=30)
def audit_plugin():
    from google.adk.plugins.base_plugin import BasePlugin
    return BasePlugin(name="audit")


@lifecycle.framework_extension(order=30)
def guardrail_middleware():
    from langchain.agents.middleware import AgentMiddleware
    return AgentMiddleware()
```

ADK plugins retain all native `BasePlugin` callbacks and are attached in order
to `App.plugins`. LangGraph middleware is passed to managed agent construction.
Advanced LangGraph graphs are already compiled, so middleware must instead be
wired before `Agent.advanced(...)`; Harnest rejects a discovered late factory.
Wrong native return types, duplicate ADK plugin names, symlinks, and public
non-Python extension resources fail compilation. A native factory targeting the
agent's other framework also fails instead of being silently ignored.

"""The Harnest Python SDK: `from harnest.sdk import tool, task, cron, lifecycle, Agent, Runtime, govern`.

Workers import only the stdlib modules here. The embedded `Runtime`, `govern` and the sidecar client load on first
use, so a tool file never pays for them.
"""

from __future__ import annotations

import asyncio
import base64
from collections.abc import Callable, Mapping
from dataclasses import dataclass, field
import sys
from typing import Any, BinaryIO, Protocol

# Checked here because every Harnest worker and every project imports this module first. An older Python would
# otherwise fail later with an error that does not say why.
if sys.version_info < (3, 13):
    raise ImportError(
        f"Harnest needs Python 3.13 or newer, and {sys.executable} is {sys.version.split()[0]}. "
        "Install a newer one, then use a .venv or set HARNEST_PYTHON."
    )


class HostError(Exception):
    """Report a failed reverse call back into the Fused host."""

    def __init__(self, message: str, kind: str = "error", op: str = "") -> None:
        super().__init__(message)
        self.message = message
        self.kind = kind
        self.op = op


class RetryableError(Exception):
    """Mark an error as transient so callers report retryable=True."""

    def __init__(self, message: str) -> None:
        super().__init__(message)
        self.retryable = True


def retryable(error: BaseException | str) -> RetryableError:
    """Wrap an exception or message so Fused marks the failure retryable."""
    # Preserve the original exception text when wrapping non-retryable errors.
    if isinstance(error, BaseException):
        wrapped = RetryableError(str(error) or type(error).__name__)
        wrapped.__cause__ = error
        return wrapped
    return RetryableError(str(error))


@dataclass(frozen=True)
class Suspension:
    """Pause unit execution pending human approval with opaque resume state."""

    message: str
    state: Any = None


class ResumeDecision(dict[str, Any]):
    """Approval resume decision supporting both dict keys (decision['approved']) and attributes (decision.approved)."""

    def __init__(self, approved: bool, reason: str = "", state: Any = None) -> None:
        super().__init__(approved=bool(approved), reason=str(reason), state=state)

    @property
    def approved(self) -> bool:
        """Return whether the human approved resuming execution."""
        return bool(self.get("approved"))

    @property
    def reason(self) -> str:
        """Return optional approver rationale text."""
        return str(self.get("reason") or "")

    @property
    def state(self) -> Any:
        """Return the opaque suspension state saved before pausing."""
        return self.get("state")


class HostInvoker(Protocol):
    """Internal transport callback used by UnitContext to issue reverse calls."""

    async def invoke_host(self, request_id: str, op: str, args: dict[str, Any]) -> Any:
        """Issue one reverse call and await its reply."""
        ...


class ToolsProxy:
    """Expose host tool invocation on UnitContext."""

    def __init__(self, call_fn: Callable[[str, dict[str, Any]], Any]) -> None:
        self._call_fn = call_fn

    async def call(self, name: str, input: dict[str, Any] | None = None) -> Any:
        """Call a host tool asynchronously and return its JSON output."""
        # Normalize omitted input dicts to an empty object per protocol rules.
        payload = {} if input is None else dict(input)
        return await self._call_fn("tool.call", {"name": name, "input": payload})


class SandboxHandle:
    """Execute code inside a named host sandbox."""

    def __init__(self, name: str, call_fn: Callable[[str, dict[str, Any]], Any]) -> None:
        self._name = name
        self._call_fn = call_fn

    async def run(self, code: str, files: list[dict[str, Any]] | None = None) -> Any:
        """Run code in the sandbox and return its execution result."""
        # Default omitted file attachments to an empty list per PROTOCOL.md.
        attached = [] if files is None else list(files)
        return await self._call_fn("sandbox.run", {"name": self._name, "code": code, "files": attached})


class SandboxesProxy:
    """Index host sandboxes by name (`ctx.sandboxes[name]` or attribute access)."""

    def __init__(self, call_fn: Callable[[str, dict[str, Any]], Any]) -> None:
        self._call_fn = call_fn

    def __getitem__(self, name: str) -> SandboxHandle:
        return SandboxHandle(name, self._call_fn)

    def __getattr__(self, name: str) -> SandboxHandle:
        return SandboxHandle(name, self._call_fn)


class StorageHandle:
    """Dispatch named custom-store method calls back into the host."""

    def __init__(self, name: str, call_fn: Callable[[str, dict[str, Any]], Any]) -> None:
        self._name = name
        self._call_fn = call_fn

    def __getattr__(self, method: str) -> Callable[..., Any]:
        async def _call(args: Mapping[str, Any] | None = None, /, **kwargs: Any) -> Any:
            merged: dict[str, Any] = {}
            # Merge optional positional mapping and keyword arguments into one args dict.
            if args is not None:
                merged.update(dict(args))
            merged.update(kwargs)
            return await self._call_fn("storage.call", {"name": self._name, "method": method, "args": merged})

        return _call


class AssetsProxy:
    """Expose session-scoped asset operations on UnitContext."""

    async def stat(self, asset_id: str) -> Any:
        """Read metadata without returning the payload."""
        return await self._call_fn("asset.stat", {"asset_id": asset_id})

    async def delete(self, asset_id: str) -> Any:
        """Delete an asset owned by the current session."""
        return await self._call_fn("asset.delete", {"asset_id": asset_id})

    async def url(self, asset_id: str, ttl_seconds: int = 0) -> Any:
        """Request a time-limited URL from a supporting store."""
        return await self._call_fn("asset.url", {"asset_id": asset_id, "ttl_seconds": ttl_seconds})

    def __init__(self, call_fn: Callable[[str, dict[str, Any]], Any]) -> None:
        self._call_fn = call_fn

    async def get(self, asset_id: str) -> Any:
        """Fetch an asset record and base64 payload by ID."""
        return await self._call_fn("asset.get", {"asset_id": asset_id})

    async def put(
        self,
        data: bytes | str,
        *,
        mime_type: str = "application/octet-stream",
        filename: str = "",
        id: str = "",
    ) -> Any:
        """Upload raw bytes or text as a session-scoped asset."""
        # Encode raw binary payloads as base64 for JSON wire transport.
        encoded = base64.b64encode(data).decode("ascii") if isinstance(data, bytes) else str(data)
        payload: dict[str, Any] = {"mime_type": mime_type, "filename": filename, "id": id}
        if isinstance(data, bytes):
            payload["data_base64"] = encoded
        else:
            payload["data"] = encoded
        return await self._call_fn("asset.put", payload)


REDACTED_CREDENTIAL_VALUE = "[REDACTED]"


class Credential:
    """Wrap a resolved secret value so str() and repr() never expose it."""

    def __init__(self, value: str) -> None:
        self._value = value

    def reveal(self) -> str:
        """Return the underlying secret string at an authorized boundary."""
        return self._value

    def __str__(self) -> str:
        return REDACTED_CREDENTIAL_VALUE

    def __repr__(self) -> str:
        return REDACTED_CREDENTIAL_VALUE


def _clean_scopes(scopes: Any) -> list[str]:
    """Trim whitespace and drop empty entries from an optional scope sequence."""
    # Return empty cleanly when callers omit scopes.
    if not scopes:
        return []
    return [item.strip() for item in scopes if isinstance(item, str) and item.strip()]


class CredentialsProxy:
    """Expose principal-scoped credential lookup on UnitContext."""

    def __init__(self, call_fn: Callable[[str, dict[str, Any]], Any]) -> None:
        self._call_fn = call_fn

    async def get(self, name: str, *, scopes: list[str] | tuple[str, ...] | None = None) -> Any:
        """Fetch a named credential payload scoped to the active principal."""
        payload: dict[str, Any] = {"name": name}
        cleaned = _clean_scopes(scopes)
        # Forward scopes only when non-empty to keep legacy host requests unchanged.
        if cleaned:
            payload["scopes"] = cleaned
        return await self._call_fn("credential.get", payload)

    async def resolve(self, name: str, *, scopes: list[str] | tuple[str, ...] | None = None) -> Credential:
        """Fetch a named credential and wrap the secret in a redacted Credential object."""
        trimmed = str(name).strip()
        # Reject blank credential names locally before issuing a host request.
        if not trimmed:
            raise HostError("credential name must be non-empty", kind="error", op="credential.get")
        reply = await self.get(trimmed, scopes=scopes)
        # Support both structured {"value": "..."} replies and bare string values.
        if isinstance(reply, Mapping):
            return Credential(str(reply.get("value", "")))
        return Credential("" if reply is None else str(reply))


class StateProxy:
    """Expose public and server-private session state helpers on UnitContext."""

    def __init__(self, call_fn: Callable[[str, dict[str, Any]], Any], prefix: str = "") -> None:
        self._call_fn = call_fn
        self._prefix = prefix

    def namespace(self, prefix: str) -> StateProxy:
        """Return a child StateProxy scoping keys under prefix."""
        trimmed = str(prefix).strip().strip(":")
        # Leave the current proxy unchanged when callers supply an empty prefix.
        if not trimmed:
            return self
        next_prefix = f"{self._prefix}:{trimmed}" if self._prefix else trimmed
        return StateProxy(self._call_fn, next_prefix)

    def _key(self, raw: str) -> str:
        """Apply the configured namespace prefix to a session state key."""
        return f"{self._prefix}:{raw}" if self._prefix else raw

    async def get(self, key: str | None = None) -> Any:
        """Read the public session state snapshot, or a single key when provided."""
        snapshot = await self._call_fn("state.get", {})
        # Return the full map when no specific key was requested.
        if key is None:
            return snapshot
        return snapshot.get(self._key(key)) if isinstance(snapshot, Mapping) else None

    async def set(self, key: str, value: Any) -> Any:
        """Write a single public session state entry."""
        return await self._call_fn("state.set", {"key": self._key(key), "value": value})

    async def update(self, updates: Mapping[str, Any]) -> Any:
        """Merge multiple public session state entries atomically."""
        scoped = {self._key(str(k)): v for k, v in updates.items()}
        return await self._call_fn("state.update", {"updates": scoped})

    async def delete(self, key: str) -> Any:
        """Remove a single public session state entry."""
        return await self._call_fn("state.delete", {"key": self._key(key)})

    async def server_get(self, key: str) -> Any:
        """Read a server-private session state entry (returning {"found", "value"})."""
        return await self._call_fn("state.server_get", {"key": self._key(key)})

    async def server_set(self, key: str, value: Any) -> Any:
        """Write a server-private session state entry."""
        return await self._call_fn("state.server_set", {"key": self._key(key), "value": value})

    async def server_delete(self, key: str) -> Any:
        """Remove a server-private session state entry."""
        return await self._call_fn("state.server_delete", {"key": self._key(key)})

    async def server_snapshot(self) -> Any:
        """Return the server-private session state snapshot (filtered to the namespace when scoped)."""
        snapshot = await self._call_fn("state.server_snapshot", {})
        # Return full snapshot directly on the root namespace or non-mapping replies.
        if not self._prefix or not isinstance(snapshot, Mapping):
            return snapshot
        head = f"{self._prefix}:"
        return {k[len(head):]: v for k, v in snapshot.items() if isinstance(k, str) and k.startswith(head)}


class JournalProxy:
    """Expose durable session-scoped journal read/write helpers on UnitContext."""

    def __init__(self, call_fn: Callable[[str, dict[str, Any]], Any]) -> None:
        self._call_fn = call_fn

    async def get(self, key: str) -> Any:
        """Fetch a durable journal entry by key."""
        return await self._call_fn("journal.get", {"key": key})

    async def put(self, key: str, value: Any) -> Any:
        """Persist a durable journal entry by key."""
        return await self._call_fn("journal.put", {"key": key, "value": value})


class MemoryProxy:
    """Expose scoped long-term memory search and store helpers on UnitContext."""

    def __init__(self, call_fn: Callable[[str, dict[str, Any]], Any]) -> None:
        self._call_fn = call_fn

    async def search(self, scope: str, prefix: str = "", limit: int = 0) -> Any:
        """Search memory entries under scope and prefix up to limit items."""
        return await self._call_fn("memory.search", {"scope": scope, "prefix": prefix, "limit": limit})

    async def store(self, scope: str, key: str, value: Any) -> Any:
        """Save value under scope and key in the host memory store."""
        return await self._call_fn("memory.store", {"scope": scope, "key": key, "value": value})


class SkillsProxy:
    """Expose progressive-disclosure skill listing, loading, and learning helpers."""

    def __init__(self, call_fn: Callable[[str, dict[str, Any]], Any]) -> None:
        self._call_fn = call_fn

    async def list(self) -> Any:
        """List skill descriptors available to the active invocation."""
        return await self._call_fn("skill.list", {})

    async def load(self, id: str, version: str = "") -> Any:
        """Load a skill document by ID and optional version string."""
        return await self._call_fn("skill.load", {"id": id, "version": version})

    async def load_resource(self, id: str, path: str) -> Any:
        """Read a supplementary resource file inside a skill package."""
        return await self._call_fn("skill.load_resource", {"id": id, "path": path})

    async def record_outcome(self, successful: bool) -> Any:
        """Report whether the invocation succeeded for skill learning."""
        return await self._call_fn("skill.record_outcome", {"successful": bool(successful)})

    async def propose(self, name: str, reason: str = "") -> Any:
        """Nominate a reusable workflow as a learned skill candidate."""
        trimmed = str(name).strip()
        # Reject blank proposal names locally before issuing a host request.
        if not trimmed:
            raise HostError("skill proposal name must be non-empty", kind="error", op="skill.propose")
        return await self._call_fn("skill.propose", {"name": trimmed, "reason": reason})


class MCPHandle:
    """Invoke tools, resources, and prompts on a named host-managed MCP server."""

    def __init__(self, server: str, call_fn: Callable[[str, dict[str, Any]], Any]) -> None:
        self._server = server
        self._call_fn = call_fn

    async def call(self, tool: str, args: Mapping[str, Any] | None = None) -> Any:
        """Invoke an MCP tool with JSON object arguments."""
        payload = {} if args is None else dict(args)
        return await self._call_fn("mcp.call", {"server": self._server, "tool": tool, "args": payload})

    async def read_resource(self, uri: str) -> Any:
        """Read an MCP resource by URI from the configured server."""
        return await self._call_fn("mcp.read_resource", {"server": self._server, "uri": uri})

    async def get_prompt(self, name: str, args: Mapping[str, Any] | None = None) -> Any:
        """Resolve a named prompt template on the configured MCP server."""
        payload = {} if args is None else dict(args)
        return await self._call_fn("mcp.get_prompt", {"server": self._server, "name": name, "args": payload})


def _adapt_cron_callback(fn: Callable[..., Any]) -> Callable[..., Any]:
    """Bind (), (ctx) or (ctx, arguments) once without depending on parameter names."""
    import inspect

    sig = inspect.signature(fn)
    for count in (2, 1, 0):
        try:
            sig.bind(*([None] * count))
        except TypeError:
            # Check arity before scheduling so a TypeError inside the job never causes a retry.
            continue
        # Preserve coroutine detection for the normal two-parameter form.
        if count == 2:
            return fn

        def invoke(ctx: UnitContext, arguments: dict[str, Any]) -> Any:
            """Pass the leading arguments accepted by this callback."""
            return fn(*(ctx, arguments)[:count])

        return invoke
    raise TypeError("inline cron callback must accept (), (ctx) or (ctx, arguments)")


@dataclass(frozen=True)
class TaskHandle:
    """Reference a reusable task without returning its private arguments to the caller."""

    task_id: str
    name: str
    durable: bool
    _call_fn: Callable[..., Any] = field(repr=False, compare=False)

    async def run(self) -> Any:
        """Execute once now and return the result without consuming a scheduled occurrence."""
        reply = await self._call_fn("task.run", {"task_id": self.task_id})
        return reply["output"]


class CronProxy:
    """Schedule a task reference or keep an inline callable in the serving worker."""

    def __init__(self, ctx: UnitContext) -> None:
        """Use the active invocation for both reverse calls and callback identity."""
        self._ctx = ctx
        self._callbacks: dict[str, tuple[str, str | None, Callable[..., Any]]] | None = None

    async def create(
        self, *, name: str, target: str | UnitDefinition | TaskHandle | Callable[..., Any], schedule: str,
        arguments: dict[str, Any] | None = None, prompt: str | None = None,
        max_runs: int = 0, max_consecutive_failures: int = 0,
    ) -> Any:
        """Schedule by task ID, @task definition or worker-local function in UTC."""
        payload: dict[str, Any] = {
            "name": name, "schedule": schedule, "max_runs": max_runs,
            "max_consecutive_failures": max_consecutive_failures,
        }
        # Omit absent fields so prompt and handler jobs stay mutually exclusive.
        if arguments is not None:
            payload["arguments"] = dict(arguments)
        if prompt is not None:
            payload["prompt"] = prompt
        # Keep the handle separate from deployed task IDs and opaque callback IDs.
        if isinstance(target, TaskHandle):
            payload["task_id"] = target.task_id
            return await self._ctx._call_host("cron.create", payload)
        return await self._register("cron.create", target, payload)

    async def _register(self, op: str, target: Any, payload: dict[str, Any]) -> Any:
        """Bind task and cron targets through one worker-local callback registry."""
        key = self._bind_target(target, payload)
        try:
            return await self._ctx._call_host(op, payload)
        except BaseException:
            # A rejected or canceled registration no longer owns a live callable.
            if key and self._callbacks is not None:
                self._callbacks.pop(key, None)
            raise

    def _bind_target(self, target: Any, payload: dict[str, Any]) -> str | None:
        """Keep executable values inside the worker and send only stable names or handles."""
        # A registered task already has a deployment ID.
        if isinstance(target, UnitDefinition):
            if target.kind != "task":
                raise TypeError("cron target must be a task")
            target = target.name
        # Names can refer to tasks written in any supported language.
        if isinstance(target, str):
            payload["target"] = target
            return None
        # Raw functions require a persistent dispatcher to retain their captures.
        if not callable(target) or self._callbacks is None:
            raise TypeError("inline cron target requires a callable in a serving worker")
        import secrets

        key = secrets.token_hex(16)
        fn = _adapt_cron_callback(target)
        self._callbacks[key] = (self._ctx.session_id, self._ctx.principal, fn)
        payload["callback_id"] = key
        return key


class TasksProxy:
    """Create reusable task bindings or defer a background invocation."""

    def __init__(self, call_fn: Callable[..., Any], cron_proxy: CronProxy | None = None) -> None:
        """Share the active worker registry with cron creation."""
        self._call_fn = call_fn
        self._cron = cron_proxy

    async def create(
        self, *, name: str, target: str | UnitDefinition | Callable[..., Any],
        arguments: dict[str, Any] | None = None, durable: bool = False,
        max_retries: int | None = None, idempotency_key: str = "",
    ) -> TaskHandle:
        """Bind arguments without executing the task. Pass the result to ctx.cron.create."""
        payload = {"name": name, "arguments": dict(arguments or {}), "durable": durable}
        # Omitted limits inherit the registered handler's policy.
        if max_retries is not None:
            payload["max_retries"] = max_retries
        # Idempotency is explicit and scoped to the current conversation.
        if idempotency_key:
            payload["idempotency_key"] = idempotency_key
        # Standalone proxies have no callback registry but can still bind a task ID.
        if self._cron is None:
            if not isinstance(target, str):
                raise TypeError("standalone task creation needs a task ID")
            result = await self._call_fn("task.create", {**payload, "target": target})
        else:
            result = await self._cron._register("task.create", target, payload)
        return TaskHandle(**result, _call_fn=self._call_fn)

    async def defer(
        self,
        task: str,
        input: dict[str, Any] | None = None,
        *,
        queue: str = "",
        delay_ms: int = 0,
    ) -> Any:
        """Enqueue a background task immediately via the host task.defer callback."""
        payload: dict[str, Any] = {"task": task, "input": {} if input is None else dict(input)}
        if queue:
            payload["queue"] = queue
        if delay_ms > 0:
            payload["delay_ms"] = delay_ms
        return await self._call_fn("task.defer", payload)


class UIProxy:
    """Expose immediate UI event emission over reverse callbacks."""

    def __init__(self, call_fn: Callable[[str, dict[str, Any]], Any]) -> None:
        self._call_fn = call_fn

    async def emit(self, event: Mapping[str, Any]) -> Any:
        """Emit a structured UI event immediately via the host ui.emit callback."""
        return await self._call_fn("ui.emit", {"event": dict(event)})


def _derive_idempotency_key(explicit: str, invocation_id: str, call_id: str) -> str:
    """Prefer an explicit idempotency key, falling back to invocation_id:call_id correlation."""
    # Honor host-provided idempotency keys verbatim when non-empty.
    if explicit:
        return explicit
    # Combine invocation and call IDs deterministically matching Go unit.Ctx.
    if invocation_id and call_id:
        return f"{invocation_id}:{call_id}"
    return call_id or invocation_id


class SessionLease:
    """Bind state mutations to the current unit's owning session."""

    def __init__(self, call: Callable[..., Any]) -> None:
        """Retain this unit's reverse channel."""
        self._call = call

    async def snapshot(self) -> dict[str, Any]:
        """Read the active lease without mutating the session."""
        return await self._call("session.lease", {"action": "snapshot"})

    async def patch_state(self, data: dict[str, Any]) -> dict[str, Any]:
        """Merge public state while rejecting protected keys."""
        return await self._call("session.lease", {"action": "patch_state", "data": data})

    async def replace_state(self, data: dict[str, Any]) -> dict[str, Any]:
        """Replace public state while preserving runtime keys."""
        return await self._call("session.lease", {"action": "replace_state", "data": data})

    async def replace_application_data(self, data: dict[str, Any]) -> dict[str, Any]:
        """Replace the application data visible to the caller."""
        return await self._call("session.lease", {"action": "replace_application_data", "data": data})

    async def patch_server_state(self, data: dict[str, Any]) -> dict[str, Any]:
        """Merge server-side state under the active lease."""
        return await self._call("session.lease", {"action": "patch_server_state", "data": data})

    async def replace_server_state(self, data: dict[str, Any]) -> dict[str, Any]:
        """Replace the trusted server-side state."""
        return await self._call("session.lease", {"action": "replace_server_state", "data": data})


class ChildAgent:
    """Access an isolated child only during its parent turn."""

    def __init__(self, call: Callable[..., Any], handle: str) -> None:
        """Keep the opaque handle paired with the caller's host."""
        self._call, self._handle = call, handle

    async def run(self, input: Any, state: dict[str, Any] | None = None) -> dict[str, Any]:
        """Start an isolated child turn."""
        return await self._call("subagent.call", {"action": "run", "handle": self._handle, "input": input, "state": state})

    async def resume(self, payload: dict[str, Any], state: dict[str, Any] | None = None) -> dict[str, Any]:
        """Continue the current wait on this child only."""
        return await self._call("subagent.call", {"action": "resume", "handle": self._handle, "payload": payload, "state": state})

    async def close(self) -> None:
        """Release the handle before the parent turn ends."""
        await self._call("subagent.call", {"action": "close", "handle": self._handle})


class UnitContext:
    """Carry per-call metadata, logging, effects, and host reverse-call helpers."""

    def __init__(
        self,
        *,
        unit: str,
        request_id: str,
        invocation_id: str = "",
        call_id: str = "",
        session_id: str = "",
        framework: str = "",
        agent_name: str = "",
        parent_agent_name: str = "",
        depth: int = 0,
        is_root: bool | None = None,
        idempotency_key: str = "",
        metadata: Mapping[str, Any] | None = None,
        principal: str | None = None,
        deadline_ms: int | None = None,
        host: HostInvoker | None = None,
        on_pause: Callable[[], None] | None = None,
        on_resume: Callable[[], None] | None = None,
        loop: asyncio.AbstractEventLoop | None = None,
    ) -> None:
        """Bind unit services to this invocation and its reverse channel."""
        self.unit = unit
        self._request_id = request_id
        self.invocation_id = invocation_id
        self.call_id = call_id
        self.session_id = session_id
        self.framework = framework
        self.agent_name = agent_name
        self.parent_agent_name = parent_agent_name
        self.depth = depth
        # Respect explicit host is_root flag instead of inferring solely from depth.
        self.is_root = (depth == 0) if is_root is None else bool(is_root)
        self.idempotency_key = _derive_idempotency_key(idempotency_key, invocation_id, call_id)
        # Copy host metadata defensively so handler mutations do not leak across references.
        self.metadata: dict[str, Any] = dict(metadata) if isinstance(metadata, Mapping) else {}
        self.principal = principal
        self.deadline_ms = deadline_ms
        self._host = host
        self._on_pause = on_pause
        self._on_resume = on_resume
        self._loop = loop
        self.effects: list[dict[str, Any]] = []
        self.cancelled = False
        self.tools = ToolsProxy(self._call_host)
        self.sandboxes = SandboxesProxy(self._call_host)
        self.assets = AssetsProxy(self._call_host)
        self.credentials = CredentialsProxy(self._call_host)
        self.lease = SessionLease(self._call_host)
        self.state = StateProxy(self._call_host)
        self.journal = JournalProxy(self._call_host)
        self.memory = MemoryProxy(self._call_host)
        self.skills = SkillsProxy(self._call_host)
        self.cron = CronProxy(self)
        self.tasks = TasksProxy(self._call_host, self.cron)
        self.ui = UIProxy(self._call_host)

    async def model_delta(self, text: str, type: str = "text.delta") -> None:
        """Stream a text or reasoning delta from the current model provider."""
        await self._call_host("model.delta", {"text": text, "type": type})

    async def _call_host(self, op: str, args: dict[str, Any]) -> Any:
        # Reject host calls when running standalone without an active protocol host.
        if self._host is None:
            raise HostError("this program is not connected to Fused", kind="unavailable", op=op)
        # Pause unit deadline accounting while waiting for the host (e.g. human approval).
        if self._on_pause is not None:
            self._on_pause()
        try:
            return await self._host.invoke_host(self._request_id, op, args)
        finally:
            if self._on_resume is not None:
                self._on_resume()

    def call_host_sync(self, op: str, args: dict[str, Any]) -> Any:
        """Bridge a reverse call from a synchronous worker thread onto the protocol event loop."""
        # Require an attached event loop when invoking sync bridge from a worker thread.
        if self._loop is None:
            raise HostError("no active event loop for sync host call", kind="unavailable", op=op)
        future = asyncio.run_coroutine_threadsafe(self._call_host(op, args), self._loop)
        return future.result()

    def storage(self, name: str) -> StorageHandle:
        """Return a dynamic method proxy for one of the agent's custom stores."""
        return StorageHandle(name, self._call_host)

    def mcp(self, server: str) -> MCPHandle:
        """Return a handle for invoking tools, resources, and prompts on a named MCP server."""
        return MCPHandle(server, self._call_host)

    async def resource(self, name: str) -> Any:
        """Fetch an invocation-scoped dependency or resource by name from the host."""
        return await self._call_host("resource.get", {"name": name})

    async def client_tool(self, name: str, input: Mapping[str, Any] | None = None) -> Any:
        """Invoke a client-hosted tool via client_tool.request and await its output."""
        trimmed = str(name).strip()
        # Reject blank client-tool names before issuing a host request.
        if not trimmed:
            raise HostError("client tool name must be non-empty", kind="error", op="client_tool.request")
        payload = {} if input is None else dict(input)
        return await self._call_host("client_tool.request", {"name": trimmed, "input": payload})

    def log(self, level: str, message: str) -> None:
        """Write one formatted diagnostic line to stderr so stdout stays protocol-only."""
        sanitized = str(message).replace("\n", " ")
        sys.stderr.write(f"[{self.call_id}] {level.upper()} {self.unit}: {sanitized}\n")
        sys.stderr.flush()

    def defer_task(
        self,
        task: str,
        input: dict[str, Any] | None = None,
        *,
        queue: str | None = None,
        delay_ms: int | None = None,
    ) -> None:
        """Record a defer_task effect to be applied if this call finishes with done."""
        # Normalize omitted task input to an empty object.
        payload = {} if input is None else dict(input)
        entry: dict[str, Any] = {"task": task, "input": payload}
        if queue:
            entry["queue"] = queue
        if delay_ms is not None and delay_ms > 0:
            entry["delay_ms"] = delay_ms
        self.effects.append({"defer_task": entry})

    def emit_ui(self, event: Mapping[str, Any]) -> None:
        """Record a ui_event effect to be emitted if this call finishes with done."""
        self.effects.append({"ui_event": dict(event)})

    def request_approval(self, message: str, state: Any = None) -> Suspension:
        """Suspend execution for human approval with opaque resume state."""
        return Suspension(message=str(message), state=state)

    async def start_subagent(self, name: str, *, timeout_seconds: int = 0) -> ChildAgent:
        """Start an authorized child within this turn."""
        handle = await self._call_host("subagent.call", {"action": "start", "name": name, "timeout_seconds": timeout_seconds})
        return ChildAgent(self._call_host, handle)

    async def request_approval_live(
        self,
        message: str,
        *,
        input: dict[str, Any] | None = None,
        state: Any = None,
    ) -> Any:
        """Issue a live approval.request reverse call for hosts supporting inline decisions."""
        payload: dict[str, Any] = {"message": str(message)}
        if input is not None:
            payload["input"] = dict(input)
        if state is not None:
            payload["state"] = state
        return await self._call_host("approval.request", payload)


@dataclass
class UnitDefinition:
    """Describe one registered tool, task, cron, or hook unit."""

    name: str
    kind: str
    description: str
    input_schema: dict[str, Any] = field(default_factory=lambda: {"type": "object", "properties": {}})
    run: Callable[..., Any] | None = None
    on_resume: Callable[..., Any] | None = None
    approval: str | None = None
    on_deny: str | None = None
    client_tool: bool = False
    permission: str | None = None
    private_input: bool = False
    approval_timeout_seconds: int | None = None
    client_tool_timeout_seconds: int | None = None
    durable: bool = False
    timeout_seconds: int | None = None
    queue: str = "default"
    max_retries: int = 3
    schedule: str | None = None
    dynamic: bool = False
    agent_managed: bool = False
    problems: list[str] = field(default_factory=list)
    explicit_name: bool = field(default=False, repr=False)
    private_input_response: str | None = None
    output_schema: dict[str, Any] | None = None


def _validate_unit_options(
    kind: str,
    description: str,
    run_fn: Callable[..., Any] | None,
    *,
    approval: str | None,
    on_deny: str | None,
    max_retries: int,
    schedule: str | None,
    timeout_seconds: int | None,
) -> list[str]:
    """Validate declaration invariants and collect human-readable problems for describe."""
    problems: list[str] = []
    # Require a callable handler and non-empty description for every unit.
    if run_fn is None or not callable(run_fn):
        problems.append(f"{kind}() requires a callable run handler")
    if not isinstance(description, str) or not description.strip():
        problems.append(f"{kind}() requires a non-empty description")
    _check_approval_options(kind, approval, on_deny, problems)
    _check_runtime_limits(kind, max_retries, schedule, timeout_seconds, problems)
    return problems


def _check_approval_options(
    kind: str,
    approval: str | None,
    on_deny: str | None,
    problems: list[str],
) -> None:
    """Validate tool-only approval and denial policies."""
    if kind != "tool" and (approval is not None or on_deny is not None):
        problems.append("approval and on_deny are only supported on tools")
    if on_deny is not None and on_deny not in {"tell_model", "end_run"}:
        problems.append("on_deny must be 'tell_model' or 'end_run'")


def _check_runtime_limits(
    kind: str,
    max_retries: int,
    schedule: str | None,
    timeout_seconds: int | None,
    problems: list[str],
) -> None:
    """Validate retry bounds, cron schedules, and timeout values."""
    if not isinstance(max_retries, int) or max_retries < 0 or max_retries > 100:
        problems.append("max_retries must be an integer between 0 and 100")
    # Dynamic targets omit their schedule until the host receives a creation request.
    if kind == "cron" and schedule is not None and (not isinstance(schedule, str) or not schedule.strip()):
        problems.append("cron() requires a schedule")
    if timeout_seconds is not None and (not isinstance(timeout_seconds, int) or timeout_seconds <= 0):
        problems.append("timeout_seconds must be a positive integer")


def _resolve_description(fn: Callable[..., Any] | None, name: str, description: str | None) -> str:
    """Pick explicit description, function docstring, or a generated fallback."""
    if description is not None:
        return description
    doc = (fn.__doc__ or "").strip() if fn is not None else ""
    if doc:
        return doc
    return f"Execute {name}." if fn is not None and name else ""


def _check_extended_tool_options(
    kind: str,
    *,
    client_tool: bool,
    permission: str | None,
    private_input: bool,
    approval_timeout_seconds: int | None,
    client_tool_timeout_seconds: int | None,
    problems: list[str],
) -> None:
    """Validate client-tool, permission, private-input, and wait-timeout options on tools."""
    has_ext = (
        bool(client_tool)
        or permission is not None
        or bool(private_input)
        or approval_timeout_seconds is not None
        or client_tool_timeout_seconds is not None
    )
    # Reject tool-only metadata options when declared on task, cron, or hook units.
    if kind != "tool" and has_ext:
        problems.append("client_tool, permission, private_input, and wait timeouts are only supported on tools")
    # Ensure permission tokens are non-empty strings so access control never silently opens.
    if permission is not None and (not isinstance(permission, str) or not permission.strip()):
        problems.append("permission must be a non-empty string")
    # Reject booleans or non-positive wait TTL values.
    if approval_timeout_seconds is not None and (
        isinstance(approval_timeout_seconds, bool) or not isinstance(approval_timeout_seconds, int) or approval_timeout_seconds <= 0
    ):
        problems.append("approval_timeout_seconds must be a positive integer")
    if client_tool_timeout_seconds is not None and (
        isinstance(client_tool_timeout_seconds, bool) or not isinstance(client_tool_timeout_seconds, int) or client_tool_timeout_seconds <= 0
    ):
        problems.append("client_tool_timeout_seconds must be a positive integer")


def _build_unit(
    kind: str,
    fn: Callable[..., Any] | None,
    *,
    name: str | None,
    description: str | None,
    input: dict[str, Any] | None,
    on_resume: Callable[..., Any] | None,
    approval: str | None,
    on_deny: str | None,
    client_tool: bool = False,
    permission: str | None = None,
    private_input: bool = False,
    private_input_response: str | None = None,
    output_schema: dict[str, Any] | None = None,
    approval_timeout_seconds: int | None = None,
    client_tool_timeout_seconds: int | None = None,
    durable: bool,
    timeout_seconds: int | None,
    queue: str,
    max_retries: int,
    schedule: str | None,
    dynamic: bool = False,
    agent_managed: bool = False,
) -> UnitDefinition:
    """Construct a validated UnitDefinition from explicit arguments or a decorated callable."""
    resolved_name = name or (getattr(fn, "__name__", "") if fn is not None else "")
    resolved_desc = _resolve_description(fn, resolved_name, description)
    # Cron units accept no input schema per PROTOCOL.md.
    schema = {"type": "object", "properties": {}} if kind == "cron" or input is None else dict(input)
    problems = _validate_unit_options(
        kind,
        resolved_desc,
        fn,
        approval=approval,
        on_deny=on_deny,
        max_retries=max_retries,
        schedule=schedule,
        timeout_seconds=timeout_seconds,
    )
    # Preserve schema and private-output invariants on both worker and embedded descriptions.
    if output_schema is not None and not isinstance(output_schema, dict):
        problems.append("output_schema must be an object")
    if private_input_response is not None and (not isinstance(private_input_response, str) or not private_input_response.strip()):
        problems.append("private_input_response must be a non-empty string")
    # A missing expression never opts a handler into dynamic scheduling by accident.
    if kind == "cron" and dynamic == (schedule is not None):
        problems.append("cron() requires a schedule or dynamic=True, exclusively")
    # Only dynamic targets may be delegated to Loop.
    if agent_managed and not dynamic:
        problems.append("agent_managed requires dynamic=True")
    _check_extended_tool_options(
        kind,
        client_tool=client_tool,
        permission=permission,
        private_input=private_input,
        approval_timeout_seconds=approval_timeout_seconds,
        client_tool_timeout_seconds=client_tool_timeout_seconds,
        problems=problems,
    )
    return UnitDefinition(
        name=resolved_name,
        kind=kind,
        description=resolved_desc,
        input_schema=schema,
        run=fn,
        on_resume=on_resume,
        approval=approval,
        on_deny=on_deny,
        client_tool=bool(client_tool),
        permission=permission.strip() if isinstance(permission, str) and permission.strip() else None,
        private_input=bool(private_input), private_input_response=private_input_response, output_schema=output_schema,
        approval_timeout_seconds=approval_timeout_seconds,
        client_tool_timeout_seconds=client_tool_timeout_seconds,
        durable=durable,
        timeout_seconds=timeout_seconds,
        queue=queue,
        max_retries=max_retries,
        schedule=schedule,
        dynamic=dynamic,
        agent_managed=agent_managed,
        problems=problems,
        explicit_name=bool(name),
    )


def tool(
    fn: Callable[..., Any] | None = None,
    *,
    name: str | None = None,
    description: str | None = None,
    input: dict[str, Any] | None = None,
    run: Callable[..., Any] | None = None,
    on_resume: Callable[..., Any] | None = None,
    approval: str | None = None,
    on_deny: str | None = None,
    client_tool: bool = False,
    permission: str | None = None,
    private_input: bool = False,
    private_input_response: str | None = None,
    output_schema: dict[str, Any] | None = None,
    approval_timeout_seconds: int | None = None,
    client_tool_timeout_seconds: int | None = None,
    durable: bool = False,
    timeout_seconds: int | None = None,
) -> Any:
    """Declare a tool unit directly or via `@tool` decorator."""
    target = run if run is not None else fn
    # Support `@tool(...)` decorator factory usage when no function is supplied immediately.
    if target is None:
        def _decorate(func: Callable[..., Any]) -> UnitDefinition:
            """Preserve all tool options for decorator calls."""
            return _build_unit(
                "tool", func, name=name, description=description, input=input,
                on_resume=on_resume, approval=approval, on_deny=on_deny,
                client_tool=client_tool, permission=permission, private_input=private_input,
                private_input_response=private_input_response, output_schema=output_schema,
                approval_timeout_seconds=approval_timeout_seconds,
                client_tool_timeout_seconds=client_tool_timeout_seconds,
                durable=durable, timeout_seconds=timeout_seconds,
                queue="default", max_retries=3, schedule=None,
            )

        return _decorate
    return _build_unit(
        "tool", target, name=name, description=description, input=input,
        on_resume=on_resume, approval=approval, on_deny=on_deny,
        client_tool=client_tool, permission=permission, private_input=private_input,
        private_input_response=private_input_response, output_schema=output_schema,
        approval_timeout_seconds=approval_timeout_seconds,
        client_tool_timeout_seconds=client_tool_timeout_seconds,
        durable=durable, timeout_seconds=timeout_seconds,
        queue="default", max_retries=3, schedule=None,
    )


def task(
    fn: Callable[..., Any] | None = None,
    *,
    name: str | None = None,
    description: str | None = None,
    input: dict[str, Any] | None = None,
    run: Callable[..., Any] | None = None,
    queue: str = "default",
    max_retries: int = 3,
    durable: bool = False,
    timeout_seconds: int | None = None,
) -> Any:
    """Declare a queued task unit directly or via `@task` decorator."""
    target = run if run is not None else fn
    # Support `@task(...)` decorator factory usage when no function is supplied immediately.
    if target is None:
        def _decorate(func: Callable[..., Any]) -> UnitDefinition:
            return _build_unit(
                "task", func, name=name, description=description, input=input,
                on_resume=None, approval=None, on_deny=None,
                durable=durable, timeout_seconds=timeout_seconds,
                queue=queue, max_retries=max_retries, schedule=None,
            )

        return _decorate
    return _build_unit(
        "task", target, name=name, description=description, input=input,
        on_resume=None, approval=None, on_deny=None,
        durable=durable, timeout_seconds=timeout_seconds,
        queue=queue, max_retries=max_retries, schedule=None,
    )


def cron(
    fn: Callable[..., Any] | None = None,
    *,
    name: str | None = None,
    description: str | None = None,
    run: Callable[..., Any] | None = None,
    schedule: str | None = None,
    dynamic: bool = False,
    agent_managed: bool = False,
    queue: str = "default",
    max_retries: int = 3,
    durable: bool = False,
    timeout_seconds: int | None = None,
) -> Any:
    """Declare a fixed cron or a dynamic target optionally managed by Loop."""
    target = run if run is not None else fn

    def _decorate(func: Callable[..., Any]) -> UnitDefinition:
        """Apply the same scheduling options to direct and decorator forms."""
        return _build_unit(
            "cron", func, name=name, description=description, input=None,
            on_resume=None, approval=None, on_deny=None,
            durable=durable, timeout_seconds=timeout_seconds,
            queue=queue, max_retries=max_retries, schedule=schedule,
            dynamic=dynamic, agent_managed=agent_managed,
        )

    # Delay registration when used as a decorator factory.
    return _decorate if target is None else _decorate(target)


def hook(
    fn: Callable[..., Any] | None = None,
    *,
    name: str | None = None,
    description: str | None = None,
    input: dict[str, Any] | None = None,
    run: Callable[..., Any] | None = None,
    durable: bool = False,
    timeout_seconds: int | None = None,
) -> Any:
    """Declare a private lifecycle hook unit directly or via `@hook` decorator."""
    target = run if run is not None else fn
    # Support `@hook(...)` decorator factory usage when no function is supplied immediately.
    if target is None:
        def _decorate(func: Callable[..., Any]) -> UnitDefinition:
            return _build_unit(
                "hook", func, name=name, description=description, input=input,
                on_resume=None, approval=None, on_deny=None,
                durable=durable, timeout_seconds=timeout_seconds,
                queue="default", max_retries=3, schedule=None,
            )

        return _decorate
    return _build_unit(
        "hook", target, name=name, description=description, input=input,
        on_resume=None, approval=None, on_deny=None,
        durable=durable, timeout_seconds=timeout_seconds,
        queue="default", max_retries=3, schedule=None,
    )


def serve_protocol(
    units: Any,
    *,
    stdin: BinaryIO | None = None,
    stdout: BinaryIO | None = None,
    app_description: Callable[[], Any] | None = None,
) -> None:
    """Serve the provided units (and optional describe.app provider) over NDJSON stdin/stdout."""
    from .protocol import serve_protocol as _serve

    _serve(units, stdin=stdin, stdout=stdout, app_description=app_description)


from .app import END, LIFECYCLE_PHASES, START, Agent, Graph, Model, build_app_description, lifecycle, reset_app_registry
from .app import register_provider, configure_app, register_factory, run_factory_phase, run_all_factory_phases
from .decisions import BoundJudge, DailyBudget, ChoicePolicy, ThresholdPolicy, choice, decide, predicate, score
from .portable import TokenPolicy, OutputPolicy, SkillSelection, Retry, Compaction, ProviderKind, RuntimeOptions, FeedbackConfig
from .features import (
    capture_workflow,
    decide_skill,
    draft_skill,
    every_turns,
    extract_memory,
    judge_run,
    near_context_limit,
    record_scores,
    register_compaction,
    register_decision_model,
    register_evals_improvement,
    register_memory,
    register_skills_improvement,
    register_small_model,
    release_skill,
    same_tool_sequence,
    sample_runs,
    save_proposal,
    summarize_history,
)

# Names that live in the embedded runtime, packs and sidecar client. They load on first use so that workers, which
# run every tool, task and hook, keep importing the stdlib-only modules above and nothing else.
_LAZY_EXPORTS = {
    "ApprovalHandler": "harnest.governance",
    "ApprovalRequest": "harnest.governance",
    "ApprovalRequiredError": "harnest.governance",
    "GovernanceCore": "harnest.governance",
    "PolicyDeniedError": "harnest.governance",
    "RunResult": "harnest.runtime",
    "Runtime": "harnest.runtime",
    "govern": "harnest.runtime",
    "run_governed": "harnest.runtime",
    "SidecarClient": "harnest.sidecar",
    "SidecarError": "harnest.sidecar",
    "resolve_sidecar_binary": "harnest.sidecar",
}


def __getattr__(name: str) -> Any:
    """Load a runtime, pack or sidecar name the first time a project imports it."""
    module_name = _LAZY_EXPORTS.get(name)
    # Anything else is a misspelled or removed name, which must fail like a normal missing attribute.
    if module_name is None:
        raise AttributeError(f"module {__name__!r} has no attribute {name!r}")
    import importlib

    value = getattr(importlib.import_module(module_name), name)
    # Cache the resolved object so later lookups skip this function.
    globals()[name] = value
    return value

__all__ = [
    "Agent",
    "AssetsProxy",
    "Credential",
    "CredentialsProxy",
    "CronProxy",
    "END",
    "Graph",
    "HostError",
    "JournalProxy",
    "LIFECYCLE_PHASES",
    "MCPHandle",
    "MemoryProxy",
    "Model",
    "REDACTED_CREDENTIAL_VALUE",
    "ResumeDecision",
    "RetryableError",
    "START",
    "SkillsProxy",
    "StateProxy",
    "Suspension",
    "TaskHandle",
    "TasksProxy",
    "UIProxy",
    "UnitContext",
    "UnitDefinition",
    "build_app_description",
    "register_factory", "run_factory_phase", "run_all_factory_phases", "BoundJudge", "DailyBudget", "ChoicePolicy", "ThresholdPolicy",
    "configure_app", "register_provider", "TokenPolicy", "OutputPolicy", "SkillSelection", "Retry", "Compaction", "ProviderKind", "RuntimeOptions", "FeedbackConfig",
    "cron",
    "hook",
    "lifecycle",
    "reset_app_registry",
    "retryable",
    "serve_protocol",
    "task",
    "tool",
    "choice",
    "decide",
    "predicate",
    "score",
]

# Lifecycle features and Harnest's version of each of their steps.
__all__ += [
    "capture_workflow",
    "decide_skill",
    "draft_skill",
    "every_turns",
    "extract_memory",
    "judge_run",
    "near_context_limit",
    "record_scores",
    "register_compaction",
    "register_decision_model",
    "register_evals_improvement",
    "register_memory",
    "register_skills_improvement",
    "register_small_model",
    "release_skill",
    "same_tool_sequence",
    "sample_runs",
    "save_proposal",
    "summarize_history",
]

# The embedded runtime, packs for ADK and LangGraph apps, and the sidecar client.
__all__ += sorted(_LAZY_EXPORTS)

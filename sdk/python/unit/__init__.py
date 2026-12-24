"""Fused stdlib-only Python unit SDK public authoring API."""

from __future__ import annotations

import asyncio
import base64
from collections.abc import Callable, Mapping
from dataclasses import dataclass, field
import sys
from typing import Any, BinaryIO, Protocol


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
    """Expose host asset get/put operations on UnitContext."""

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


class TasksProxy:
    """Expose immediate background task deferral over reverse callbacks."""

    def __init__(self, call_fn: Callable[[str, dict[str, Any]], Any]) -> None:
        self._call_fn = call_fn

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
        self.state = StateProxy(self._call_host)
        self.journal = JournalProxy(self._call_host)
        self.memory = MemoryProxy(self._call_host)
        self.skills = SkillsProxy(self._call_host)
        self.tasks = TasksProxy(self._call_host)
        self.ui = UIProxy(self._call_host)

    async def run_step(
        self, step: str, value: Any, *, builtin: str = "", options: Mapping[str, Any] | None = None
    ) -> Any:
        """Run Harnest's version of a step, so code that replaces it can add to it instead of rewriting it."""
        args: dict[str, Any] = {"step": step, "input": value}
        if builtin:
            args.update({"builtin": builtin, "with": dict(options or {})})
        return await self._call_host("step.run", args)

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
    problems: list[str] = field(default_factory=list)
    explicit_name: bool = field(default=False, repr=False)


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
    if kind == "cron" and (not isinstance(schedule, str) or not schedule.strip()):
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
    approval_timeout_seconds: int | None = None,
    client_tool_timeout_seconds: int | None = None,
    durable: bool,
    timeout_seconds: int | None,
    queue: str,
    max_retries: int,
    schedule: str | None,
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
        private_input=bool(private_input),
        approval_timeout_seconds=approval_timeout_seconds,
        client_tool_timeout_seconds=client_tool_timeout_seconds,
        durable=durable,
        timeout_seconds=timeout_seconds,
        queue=queue,
        max_retries=max_retries,
        schedule=schedule,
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
            return _build_unit(
                "tool", func, name=name, description=description, input=input,
                on_resume=on_resume, approval=approval, on_deny=on_deny,
                client_tool=client_tool, permission=permission, private_input=private_input,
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
    queue: str = "default",
    max_retries: int = 3,
    durable: bool = False,
    timeout_seconds: int | None = None,
) -> Any:
    """Declare a scheduled cron unit directly or via `@cron` decorator."""
    target = run if run is not None else fn
    # Support `@cron(...)` decorator factory usage when no function is supplied immediately.
    if target is None:
        def _decorate(func: Callable[..., Any]) -> UnitDefinition:
            return _build_unit(
                "cron", func, name=name, description=description, input=None,
                on_resume=None, approval=None, on_deny=None,
                durable=durable, timeout_seconds=timeout_seconds,
                queue=queue, max_retries=max_retries, schedule=schedule,
            )

        return _decorate
    return _build_unit(
        "cron", target, name=name, description=description, input=None,
        on_resume=None, approval=None, on_deny=None,
        durable=durable, timeout_seconds=timeout_seconds,
        queue=queue, max_retries=max_retries, schedule=schedule,
    )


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
from .improvement import (
    BuiltinStep,
    capture_workflow,
    decide_skill,
    draft_skill,
    register_decision_model,
    register_skills_improvement,
    register_small_model,
    same_tool_sequence,
    save_proposal,
)

# Alias legacy package names so `from unit import ...` and `from sdk.python.unit import ...` share one identity.
sys.modules.setdefault("unit", sys.modules[__name__])
sys.modules.setdefault("sdk.python.unit", sys.modules[__name__])


__all__ = [
    "Agent",
    "AssetsProxy",
    "BuiltinStep",
    "Credential",
    "CredentialsProxy",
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
    "TasksProxy",
    "UIProxy",
    "UnitContext",
    "UnitDefinition",
    "build_app_description",
    "capture_workflow",
    "cron",
    "decide_skill",
    "draft_skill",
    "hook",
    "lifecycle",
    "register_decision_model",
    "register_skills_improvement",
    "register_small_model",
    "reset_app_registry",
    "retryable",
    "same_tool_sequence",
    "save_proposal",
    "serve_protocol",
    "task",
    "tool",
]

"""Fused stdlib-only Python unit SDK public authoring API."""

from __future__ import annotations

import asyncio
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


class UnitContext:
    """Carry per-call metadata, logging, effects, and host reverse-call helpers."""

    def __init__(
        self,
        *,
        unit: str,
        request_id: str,
        invocation_id: str = "",
        call_id: str = "",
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

    def log(self, level: str, message: str) -> None:
        """Write one formatted diagnostic line to stderr so stdout stays protocol-only."""
        sanitized = str(message).replace("\n", " ")
        sys.stderr.write(f"[{self.call_id}] {level.upper()} {self.unit}: {sanitized}\n")
        sys.stderr.flush()

    def defer_task(self, task: str, input: dict[str, Any] | None = None) -> None:
        """Record a defer_task effect to be applied if this call finishes with done."""
        # Normalize omitted task input to an empty object.
        payload = {} if input is None else dict(input)
        self.effects.append({"defer_task": {"task": task, "input": payload}})

    def request_approval(self, message: str, state: Any = None) -> Suspension:
        """Suspend execution for human approval with opaque resume state."""
        return Suspension(message=str(message), state=state)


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
    return UnitDefinition(
        name=resolved_name,
        kind=kind,
        description=resolved_desc,
        input_schema=schema,
        run=fn,
        on_resume=on_resume,
        approval=approval,
        on_deny=on_deny,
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
                durable=durable, timeout_seconds=timeout_seconds,
                queue="default", max_retries=3, schedule=None,
            )

        return _decorate
    return _build_unit(
        "tool", target, name=name, description=description, input=input,
        on_resume=on_resume, approval=approval, on_deny=on_deny,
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
) -> None:
    """Serve the provided units over NDJSON stdin/stdout until stdin closes."""
    from .protocol import serve_protocol as _serve

    _serve(units, stdin=stdin, stdout=stdout)


# Alias package names so `from unit import ...` and `from sdk.python.unit import ...` share one identity.
sys.modules.setdefault("unit", sys.modules[__name__])
sys.modules.setdefault("sdk.python.unit", sys.modules[__name__])


__all__ = [
    "HostError",
    "RetryableError",
    "Suspension",
    "UnitContext",
    "UnitDefinition",
    "cron",
    "hook",
    "retryable",
    "serve_protocol",
    "task",
    "tool",
]

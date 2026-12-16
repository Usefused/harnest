"""Collect bounded, payload-free execution facts and resolve MCP origins in the worker."""

from __future__ import annotations

import asyncio
from collections.abc import Callable
from contextvars import ContextVar, Token
from dataclasses import dataclass, field, replace
import re
from threading import Lock
from time import monotonic_ns, time_ns
from types import TracebackType
from typing import Protocol, runtime_checkable

from ._tool_call import current_tool_call_id

_MAX_CALLS = 256
_IDENTIFIER = re.compile(r"[a-zA-Z0-9_][a-zA-Z0-9_.:~-]{0,255}")


@dataclass(frozen=True, slots=True)
class ToolObservation:
    """Immutable execution identity and outcome, without arguments or results.

    The occurrence id is unique within a turn. A public client is the managed
    binding, not proof of which server handled a gateway call. Only the
    configured registry may supply server and tool identities.
    """

    id: str
    name: str
    outcome: str
    error: bool
    duration_ms: int
    dispatched: bool
    started_at: int
    framework_id: str | None = None
    client: str | None = None
    capability_id: str | None = None
    binding_id: str | None = None
    server_id: str | None = None
    tool_id: str | None = None
    registry_revision: str | None = None
    labels: tuple[str, ...] = ()

    @property
    def failed(self) -> bool:
        """Include recovered errors as well as errors returned to the caller."""
        return self.error


@dataclass(frozen=True, slots=True)
class RegistryEntry:
    """An authoritative catalog match for one observed MCP execution."""

    server_id: str
    tool_id: str
    labels: tuple[str, ...] = ()
    revision: str | None = None

    def __post_init__(self) -> None:
        """Bound identifiers and reject mutable or non-scalar catalog details."""
        if type(self.labels) is not tuple or len(self.labels) > 64:
            raise ValueError("registry labels must be a tuple of at most 64 identifiers")
        identifiers = (self.server_id, self.tool_id, *self.labels)
        if self.revision is not None:
            identifiers += (self.revision,)
        if any(type(key) is not str or not _IDENTIFIER.fullmatch(key) for key in identifiers):
            raise ValueError("invalid registry identifier")


@runtime_checkable
class EvaluationRegistry(Protocol):
    """Resolve against a worker-local catalog, returning None for uncertain identity."""

    def resolve(self, call: ToolObservation) -> RegistryEntry | None:
        """Match the binding and call time without guessing from tool names."""
        ...


def _resolve(registry: EvaluationRegistry | None, call: ToolObservation) -> RegistryEntry | None:
    """Fail closed on unavailable catalogs, unknown bindings and malformed entries."""
    if registry is None or call.client is None:
        return None
    try:
        entry = registry.resolve(call)
    except Exception:
        return None
    return entry if type(entry) is RegistryEntry else None


def resolve_calls(
    calls: tuple[ToolObservation, ...], registry: EvaluationRegistry | None,
) -> tuple[ToolObservation, ...]:
    """Resolve once in the worker and pin this policy's identities through capture."""
    resolved = []
    for original in calls:
        # An observation may have passed through a different policy's resolver.
        call = replace(original, server_id=None, tool_id=None, registry_revision=None, labels=())
        entry = _resolve(registry, call)
        if entry is not None:
            call = replace(call, server_id=entry.server_id, tool_id=entry.tool_id,
                           registry_revision=entry.revision, labels=entry.labels)
        resolved.append(call)
    return tuple(resolved)


@dataclass(slots=True)
class _Binding:
    """Invalidate inherited context when the driver leaves the invocation."""

    owner: ToolObservations | None
    _token: Token[_Binding | None] = field(init=False, repr=False)

    def __enter__(self) -> None:
        """Use the revocable binding itself as the context manager for this call."""
        self._token = _ACTIVE.set(self)

    def __exit__(
        self, exc_type: type[BaseException] | None, exc: BaseException | None,
        traceback: TracebackType | None,
    ) -> None:
        """Revoke inherited access even if an async stream closes in another task."""
        self.owner = None
        try:
            _ACTIVE.reset(self._token)
        except ValueError:
            # A different context cannot reset the original task's token.
            pass
        finally:
            # A late tool attempt may keep this binding alive past the request.
            del self._token


_ACTIVE: ContextVar[_Binding | None] = ContextVar("harnest_eval_observer", default=None)


def active_observations() -> ToolObservations | None:
    """Look up the optional observer without allocating for disabled evaluations."""
    binding = _ACTIVE.get()
    return binding.owner if binding is not None else None


class ToolObservations:
    """One turn's execution-order log, reusable across same-process resumes."""

    __slots__ = ("_on_call", "_calls", "_pending", "_lock", "total", "failed", "truncated")

    def __init__(self, on_call: Callable[[ToolObservation], None] | None = None) -> None:
        """Bound retained evidence independently of tool execution concurrency."""
        self._on_call = on_call
        self._calls: list[ToolObservation | None] = []
        self._pending: dict[tuple[str, str | None, str], int] = {}
        self._lock = Lock()
        self.total = 0
        self.failed = False
        self.truncated = False

    def activate(self) -> _Binding:
        """Use a new binding for each resume so earlier tasks stay revoked."""
        return _Binding(self)

    def snapshot(self) -> tuple[ToolObservation, ...]:
        """Return only finished attempts, in start order even for parallel calls."""
        if not self._calls:
            return ()
        return tuple(call for call in self._calls if call is not None)

    def begin(
        self, name: str, *, client: str | None = None, capability_id: str | None = None,
        binding_id: str | None = None, native: bool = True, framework_id: str | None = None,
    ) -> _Attempt | None:
        """Allocate a slot without waiting on parallel sync tools in executor threads."""
        binding = _ACTIVE.get()
        if binding is None or binding.owner is not self:
            return None
        if native and framework_id is None:
            framework_id = current_tool_call_id()
        if type(framework_id) is not str or not _IDENTIFIER.fullmatch(framework_id):
            framework_id = None
        if not self._lock.acquire(blocking=False):
            self.truncated = True
            return None
        try:
            index = self._reserve(name, client, framework_id)
        finally:
            self._lock.release()
        if index is None:
            return None
        return _Attempt(binding, index, name, client, capability_id, binding_id,
                        framework_id, monotonic_ns(), time_ns() // 1_000_000)

    def _reserve(self, name: str, client: str | None, framework_id: str | None) -> int | None:
        """Reuse a suspended slot only on a matching native call, client and tool."""
        if framework_id is not None:
            previous = self._pending.pop((framework_id, client, name), None)
            if previous is not None:
                self._calls[previous] = None
                return previous
        self.total += 1
        if len(self._calls) >= _MAX_CALLS or type(name) is not str or not _IDENTIFIER.fullmatch(name):
            self.truncated = True
            return None
        self._calls.append(None)
        return len(self._calls) - 1

    def _finish(self, index: int, call: ToolObservation) -> None:
        """Complete the reserved slot and hand off terminal calls without awaiting I/O."""
        self._calls[index] = call
        if call.error:
            self.failed = True
        if call.outcome == "suspended":
            if call.framework_id is not None:
                self._pending[(call.framework_id, call.client, call.name)] = index
            return
        if self._on_call is not None:
            try:
                self._on_call(call)
            except Exception:
                # A delivery failure must not replace the tool's result or exception.
                self.truncated = True


@dataclass(slots=True)
class _Attempt:
    """Hold only structural identity across a tool await."""

    binding: _Binding
    index: int
    name: str
    client: str | None
    capability_id: str | None
    binding_id: str | None
    framework_id: str | None
    started_ns: int
    started_at: int
    dispatched: bool = False

    def finish(self, outcome: str, dispatched: bool) -> None:
        """Preserve the provider id separately from the unique local occurrence."""
        owner = self.binding.owner
        if owner is None:
            return
        call = ToolObservation(
            id=f"call.{self.index + 1}", name=self.name, client=self.client,
            capability_id=self.capability_id, binding_id=self.binding_id,
            framework_id=self.framework_id, outcome=outcome, dispatched=dispatched,
            error=outcome in {"failed", "recovered"},
            duration_ms=(monotonic_ns() - self.started_ns) // 1_000_000,
            started_at=self.started_at,
        )
        owner._finish(self.index, call)

    def exception(self, error: BaseException, dispatched: bool = True) -> None:
        """Distinguish control flow from a real execution failure without retaining errors."""
        from .agent.approval import ApprovalError

        try:
            outcome = _exception_outcome(error)
        except Exception:
            # A broken adapter's suspension check cannot replace the tool error.
            outcome = "failed"
        self.finish(outcome, dispatched and not isinstance(error, ApprovalError))

    def returned(self, result: object, dispatched: bool = True) -> None:
        """Inspect only conventional flags on plain local results, never user properties."""
        if not dispatched:
            self.finish("finished", False)
            return
        try:
            failed = _local_failure(result)
        except Exception:
            # Even plain dictionaries can hold keys with custom equality.
            if self.binding.owner is not None:
                self.binding.owner.truncated = True
            return
        self.finish("failed" if failed else "committed", True)


def _local_failure(result: object) -> bool:
    """Read plain error flags without invoking tool-owned truth or equality methods."""
    if type(result) is not dict:
        return False
    status, error = result.get("status"), result.get("error")
    if result.get("isError") is True or (type(status) is str and status == "error"):
        return True
    return error is not None and error is not False and not (type(error) is str and not error)


def _exception_outcome(error: BaseException) -> str:
    """Map portable errors to fixed outcome codes, preserving suspension and denial."""
    from .agent.approval import ApprovalDenied, ApprovalExpired, ApprovalRequired
    from .durable import is_framework_suspension

    if isinstance(error, asyncio.CancelledError):
        return "cancelled"
    if isinstance(error, (ApprovalDenied, ApprovalExpired)):
        return "denied"
    if isinstance(error, ApprovalRequired) or is_framework_suspension(error):
        return "suspended"
    return "failed"

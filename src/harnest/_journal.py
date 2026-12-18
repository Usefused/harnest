"""Execution-local replay positions and codec-backed results for tools, models and steps."""

from __future__ import annotations

import asyncio
from collections.abc import Callable, Iterator, Sequence
from contextlib import contextmanager
from contextvars import ContextVar
from dataclasses import dataclass, field
import functools
import inspect
import json
import time
from typing import Any

from ._durability_records import DurableRecords
from ._json import json_value
from ._record_checkpoints import digest
from ._tool_call import current_tool_call_id

_MISSING = object()
_LOWERING: ContextVar[bool] = ContextVar("durable_lowering", default=True)


@contextmanager
def lowering_policy(enabled: bool) -> Iterator[None]:
    """Avoid installing replay adapters on targets compiled without durability."""
    token = _LOWERING.set(enabled)
    try:
        yield
    finally:
        _LOWERING.reset(token)


def durable_lowering() -> bool:
    """Expose the current compilation policy to framework adapters."""
    return _LOWERING.get()


@dataclass
class Execution:
    """Only the owner establishes scope. Child branches inherit independent positions."""

    application: Any
    records: DurableRecords
    user: str
    session: str
    identity: str
    task: bool = False
    request: Any = None
    parked: Any = None
    scoped: Any = None
    partition: str = ""
    positions: dict[tuple[str, ...], int] = field(default_factory=dict)
    locks: dict[str, asyncio.Lock] = field(default_factory=dict)
    teardown: list[Callable[[], None]] = field(default_factory=list)

    @property
    def prefix(self) -> str:
        """Separate jobs from invocations even when their supplied IDs coincide."""
        return prefix(self.application.name, self.user, self.session, self.identity, self.task) + self.partition

    @property
    def retention(self) -> int:
        """Use the application policy for every result."""
        return getattr(self.application, "retention_seconds", 604800)

    def position(self, kind: str, name: str) -> str:
        """Count repeated labels separately for each native tool and nested agent."""
        call = current_tool_call_id() or ""
        # A child client tool can request approval before the tool wrapper
        # runs. Its ephemeral native ID changes on every reconstructed session.
        if branch() and kind == "wait":
            call = ""
        lane = (branch(), call, kind, name)
        index = self.positions.get(lane, 0)
        self.positions[lane] = index + 1
        return self.prefix + digest(*lane, str(index))

    async def lookup(self, kind: str, key: str) -> Any:
        """Distinguish recorded JSON null from an absent result."""
        row = await self.records.get_record(kind, key)
        return _MISSING if row is None else row.value["result"]

    async def save(self, kind: str, key: str, name: str, value: Any) -> Any:
        """Publish only successes and honor the winner of concurrent replays."""
        data = {"name": name, "result": json_value(value), "completedAt": time.time()}
        # Tier one cannot enumerate a run at completion. Bound its writes immediately.
        expires = time.time() + self.retention if self.records.tier == 1 else None
        row = await self.records.put_record(kind, key, data, if_absent=True, expires_at=expires)
        if row is not None:
            return value
        winner = await self.lookup(kind, key)
        if winner is _MISSING:
            raise RuntimeError("journal result disappeared during publication")
        return winner

    async def call(self, kind: str, key: str, name: str, operation: Callable[[], Any]) -> Any:
        """Serialize matching calls within one process without caching exceptions."""
        async with self.locks.setdefault(key, asyncio.Lock()):
            result = await self.lookup(kind, key)
            if result is not _MISSING:
                return result
            value = operation()
            if inspect.isawaitable(value):
                value = await value
            # Use the same JSON shape on the initial call and on every replay.
            result = await self.save(kind, key, name, value)
            return json_value(result) if kind == "step" else result


def prefix(application: str, user: str, session: str, identity: str, task: bool = False) -> str:
    """Make a private prefix for ownership-scoped journal listing."""
    return digest(application, user, session, identity, "task" if task else "run") + "/"


_ACTIVE: ContextVar[Execution | None] = ContextVar("journal", default=None)
_BRANCH: ContextVar[str] = ContextVar("journal_branch", default="")


def current() -> Execution | None:
    """Look up the enclosing execution without granting storage outside a run."""
    return _ACTIVE.get()


def branch() -> str:
    """Identify a deterministic nested agent call."""
    return _BRANCH.get()


@contextmanager
def child_scope(name: str) -> Iterator[None]:
    """Replay subagent calls under the same parent tool position."""
    active = current()
    token = _BRANCH.set(active.position("child", name) if active else "")
    try:
        yield
    finally:
        _BRANCH.reset(token)


@contextmanager
def execution(active: Execution | None) -> Iterator[None]:
    """Restore any parent scope when a nested invocation exits."""
    token = _ACTIVE.set(active)
    # Independently recoverable runs must address their journal identically
    # with or without the caller's live delegation stack.
    branch_token = _BRANCH.set("")
    try:
        yield
    finally:
        _BRANCH.reset(branch_token)
        _ACTIVE.reset(token)
        if active:
            for close in reversed(active.teardown):
                close()


async def tool_result(function: Callable[..., Any], operation: Callable[[], Any]) -> Any:
    """Use framework IDs, never model-supplied arguments, to replay successful tools."""
    from ._tool_call import tool_call_scope

    active = current()
    if active and active.task and not current_tool_call_id():
        # A direct Python call has no framework ID. Its position is stable on job replay.
        with tool_call_scope(digest(active.position("task_tool", function.__name__))):
            return await _invoke_tool(active, function, operation)
    # Child sessions are ephemeral. Rebind generated IDs to the parent call's
    # ordinal before computing nested tool, step, or wait keys on replay.
    if active and branch():
        with tool_call_scope(None):
            key = active.position("child_tool", function.__name__)
        with tool_call_scope(digest(key)):
            return await _invoke_tool(active, function, operation)
    return await _invoke_tool(active, function, operation)


async def _invoke_tool(
    active: Execution | None, function: Callable[..., Any], operation: Callable[[], Any]
) -> Any:
    """Respect both the application and individual tool recording settings."""
    from .durable import is_durable_tool

    call_id = current_tool_call_id()
    if (
        active
        and call_id
        and (getattr(active.application, "journal_tools", True) or is_durable_tool(function))
        and getattr(function, "__harnest_journal__", True)
    ):
        key = active.prefix + digest(branch(), call_id, function.__name__)
        return await active.call("tool", key, function.__name__, operation)
    result = operation()
    return await result if inspect.isawaitable(result) else result


def async_boundary(function: Any) -> Any:
    """Let synchronous tools access async persistence without blocking on the event loop."""
    if not durable_lowering() or not getattr(function, "__harnest_tool__", False):
        return function
    # Authored async tools reach the journal in their own wrapper. A synchronous
    # tool made awaitable for its hooks does not, so it still needs this one.
    if inspect.iscoroutinefunction(function) and not getattr(function, "__harnest_awaitable_tool__", False):
        return function

    @functools.wraps(function)
    async def invoke(*args: Any, **kwargs: Any) -> Any:
        """Preserve the callable's native argument schema."""
        from .agent_principal import require_capability

        # Recheck current permissions even when a cached result will skip the callable.
        require_capability(function, name=function.__name__)
        return await tool_result(function, lambda: function(*args, **kwargs))

    return invoke


def _model_key_name(model: Any) -> str:
    """Extract a deterministic string identifier from a model name, connector, or native object."""
    # Keep absent model identifiers empty to match legacy journal keys.
    if model is None:
        return ""
    # Plain string model names hash directly without alteration.
    if isinstance(model, str):
        return model
    # Prefer declared model_name or model attributes on connectors and native chat/LLM adapters.
    for attribute in ("model_name", "model"):
        candidate = getattr(model, attribute, None)
        if isinstance(candidate, str) and candidate:
            return candidate
    # Fall back to the qualified class name so custom fake models produce deterministic keys.
    return f"{type(model).__module__}.{type(model).__qualname__}"


def model_key(
    agent: str | None,
    model: Any,
    messages: Any,
    *,
    tools: Sequence[str] | None = None,
    system_directives: Sequence[str] = (),
) -> str | None:
    """Stable conversation position plus the ordinal of identical model requests."""
    active = current()
    # Skip journaling unless an active durable execution opted into model recording.
    if active is None or not getattr(active.application, "journal_models", False):
        return None
    parts = [
        agent or "",
        _model_key_name(model),
        json.dumps(json_value(messages), sort_keys=True, separators=(",", ":")),
    ]
    # Include tool visibility in the fingerprint only when explicitly provided.
    if tools is not None:
        parts.append("tools:" + json.dumps(list(tools), separators=(",", ":")))
    # Include per-call system directives in the fingerprint when non-empty.
    if system_directives:
        parts.append(
            "directives:" + json.dumps(list(system_directives), separators=(",", ":"))
        )
    fingerprint = digest(*parts)
    return active.position("model", fingerprint)


async def model_read(key: str | None) -> Any:
    """Read native responses only for opted-in calls."""
    active = current()
    if key is None or active is None:
        return None
    value = await active.lookup("model", key)
    return None if value is _MISSING else value


async def model_write(key: str | None, agent: str | None, value: Any) -> None:
    """Save the complete native response including original tool identities."""
    active = current()
    if key and active:
        await active.save("model", key, agent or "model", value)


async def expire_prefix(records: DurableRecords, kind: str, key: str, deadline: float) -> None:
    """Apply terminal retention to immutable entries, keeping concurrent changes fenced."""
    cursor = None
    while True:
        page = await records.list_records(kind, key, limit=100, cursor=cursor)
        for row in page.records:
            await records.put_record(
                kind, row.key, row.value, expected_version=row.version, expires_at=deadline
            )
        cursor = page.next_cursor
        if cursor is None:
            return


RESULT_KINDS = ("tool", "model", "step", "unit", "wait_result")


async def retain_results(records: DurableRecords, key: str, deadline: float) -> None:
    """Expire journal entries even if a different worker finalized the execution."""
    for kind in RESULT_KINDS:
        await expire_prefix(records, kind, key, deadline)

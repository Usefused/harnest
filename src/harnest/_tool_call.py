"""Bind the framework tool call ID and optional observation context."""

from __future__ import annotations

from collections.abc import Iterator
from contextlib import contextmanager
from contextvars import ContextVar
import hashlib
from typing import TYPE_CHECKING

if TYPE_CHECKING:
    from ._eval_observations import ToolObservations, _Binding


_TOOL_CALL_ID: ContextVar[str | None] = ContextVar("harnest_tool_call_id", default=None)


# The hook belongs to the tool path so inactive calls never import the collector.
_ACTIVE_OBSERVER: ContextVar[_Binding | None] = ContextVar("harnest_eval_observer", default=None)


def active_observations() -> ToolObservations | None:
    """Return only a still-live observer, including in inherited task contexts."""
    binding = _ACTIVE_OBSERVER.get()
    return binding.owner if binding is not None else None


def current_tool_call_id() -> str | None:
    """Return the active tool call's framework id, or None outside a tool call."""

    return _TOOL_CALL_ID.get()


def set_tool_call_id(call_id: str | None) -> None:
    """Bind or clear the id for adapters whose before/after hooks bracket a call.

    ADK runs each parallel call in its own task, so a value set in its
    before-tool callback is visible only to that call.
    """

    _TOOL_CALL_ID.set(call_id if isinstance(call_id, str) and call_id else None)


@contextmanager
def tool_call_scope(call_id: str | None) -> Iterator[None]:
    """Bind the id for the dynamic extent of one tool call."""

    token = _TOOL_CALL_ID.set(call_id if isinstance(call_id, str) and call_id else None)
    try:
        yield
    finally:
        _TOOL_CALL_ID.reset(token)


def idempotency_key(invocation_id: str, tool_call_id: str) -> str:
    """Derive a key that is stable across retries, crash recovery and durable resumes.

    Both inputs survive replay: the run id is reused when a run resumes, and
    frameworks keep their tool-call ids in checkpoints.
    """

    digest = hashlib.sha256(f"{invocation_id}\0{tool_call_id}".encode("utf-8")).hexdigest()
    return "harnest-idem-v1." + digest


__all__ = ["current_tool_call_id", "idempotency_key", "set_tool_call_id", "tool_call_scope"]

"""Define the bounded facts sent from a serving request to the evaluation process."""

from __future__ import annotations

from collections.abc import Mapping, Sequence
from typing import Any, NamedTuple

from ._eval_observations import ToolObservation
from ._eval_online_types import Evidence
from ._eval_scoring import MAX_TEXT
from .runtime_contract import RuntimeEvent

MAX_TOOL_EVENTS = 512


class Origin(NamedTuple):
    """Keep only approved receipt facts shared by a turn and its tool calls."""

    agent_name: str
    invocation_id: str
    transport: str | None = None
    metadata: dict[str, Any] | None = None
    trace_id: str | None = None
    span_id: str | None = None
    user: str | None = None
    session: str | None = None


class ToolFact(NamedTuple):
    """Detach structural facts without retaining a driver's arguments or results."""

    is_call: bool
    id: str | None
    name: str
    error: bool


class Frame(NamedTuple):
    """A single terminal snapshot, encoded as a typed JSON array by the sender."""

    origin: Origin
    status: str
    completed: int
    elapsed_ms: int | None = None
    sample: float = 0.0
    observations: tuple[ToolObservation, ...] = ()
    occurrence: str | None = None
    neutral: tuple[ToolFact, ...] = ()
    total_tokens: int | None = None
    model: str | None = None
    evidence: Evidence | None = None


def input_text(value: Any) -> str:
    """Read bounded text parts without serializing arbitrary request objects."""
    parts = value if isinstance(value, (list, tuple)) else (value,)
    if len(parts) > 256:
        raise ValueError("too many evidence parts")
    text = []
    remaining = MAX_TEXT
    for part in parts:
        value = part.get("text") if isinstance(part, Mapping) else part
        if isinstance(value, str):
            remaining -= len(value)
            if remaining < 0:
                raise ValueError("oversized evidence")
            text.append(value)
    return "".join(text)


def tool_events(events: Sequence[RuntimeEvent]) -> tuple[ToolFact, ...]:
    """Keep a bounded structural snapshot for pairing in the worker."""
    if len(events) > MAX_TOOL_EVENTS:
        raise ValueError("oversized trace")
    facts = []
    for event in events:
        kind = event.get("type")
        if kind in ("tool_call", "tool_result"):
            facts.append(tool_fact(event, kind == "tool_call"))
    return tuple(facts)


def tool_fact(event: RuntimeEvent, is_call: bool) -> ToolFact:
    """A neutral event cannot assert registry identity or carry raw results through IPC."""
    name, identity = event.get("name") or "", event.get("id")
    if type(name) is not str or len(name) > 256:
        raise ValueError("invalid tool name")
    if identity is not None and (type(identity) is not str or len(identity) > 256):
        raise ValueError("invalid tool identity")
    # Only results contribute to the paired activity's error flag.
    return ToolFact(is_call, identity, name, not is_call and _looks_like_error(event))


def _looks_like_error(event: Mapping[str, Any]) -> bool:
    """Recognise error shapes from framework tool results."""
    if event.get("status") == "error" or event.get("isError") is True:
        return True
    result = event.get("result", event.get("output"))
    return isinstance(result, Mapping) and bool(result.get("error"))

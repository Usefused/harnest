"""Validate policy-selected JSON fields against a single authorized online event."""

from __future__ import annotations

from collections.abc import Mapping
from dataclasses import asdict
import json
import math
from typing import Any

from ._eval_capture import ToolActivity
from ._eval_observations import ToolObservation
from ._eval_online_types import EvaluationEvent, Evidence, ToolCall, _code, bounded

_REFERENCES = {"trace_id", "span_id", "user_id", "session_id", "conversation_id"}
_MAX_BYTES = 128 * 1024


def _references(key: str, value: Any, event: EvaluationEvent) -> None:
    """Check protected field names even inside a user-defined mapping."""
    if key in _REFERENCES and value is not None:
        if type(value) is not str or value != getattr(event, key):
            raise ValueError("unauthorized evaluation reference")
    _check_special_field(key, value, event)


def _check_special_field(key: str, value: Any, event: EvaluationEvent) -> None:
    """Ensure named capture fields conform to the structural store contract."""
    if key == "metadata":
        if (
            not isinstance(value, Mapping)
            or not value.items() <= event.metadata.items()
        ):
            raise ValueError("unauthorized evaluation metadata")
    if key == "evidence" and value is not None and type(value) is not Evidence:
        raise ValueError("expected projected evidence")
    if key in {"tool_calls", "mcp_calls"}:
        _check_calls(key, value)


def _check_calls(key: str, value: Any) -> None:
    """Protect the structural fields consumed by local and SQL capture stores."""
    if type(value) not in (list, tuple):
        raise TypeError("expected a sequence of observed calls")
    bounded(len(value), 0, 512)
    if key == "tool_calls":
        if not all(type(item) is ToolActivity for item in value):
            raise TypeError("expected structural tool activity")
    elif not all(isinstance(item, ToolObservation) and item.client for item in value):
        raise TypeError("expected managed MCP calls")


def _scalar(value: Any) -> Any:
    """Avoid implicit string conversions and non-portable numeric encodings."""
    if type(value) not in (str, int, float, bool, type(None)):
        raise TypeError("unsupported evaluation capture value")
    if isinstance(value, float) and not math.isfinite(value):
        raise ValueError("expected a finite number")
    if len(str(value)) > 512:
        raise ValueError("oversized evaluation field")
    return value


class _Projection:
    """Detach JSON values with a shared work limit and a record of selected calls."""

    def __init__(
        self, event: EvaluationEvent, argument: EvaluationEvent | ToolCall
    ) -> None:
        """Use object identity to distinguish equal-looking calls from other turns."""
        self.event = event
        self.argument = argument
        self.observed = {id(call): call for call in event.observations}
        self.tools = {id(tool) for tool in event.tool_calls}
        self.selected: set[str] = set()
        self.remaining = 1024

    def mapping(self, value: Mapping[str, Any], depth: int = 0) -> dict[str, Any]:
        """Preserve explicitly named values while omitting unavailable references."""
        bounded(len(value), 0, 32)
        result = {}
        for key, item in value.items():
            _code(key)
            _references(key, item, self.event)
            if item is not None:
                result[key] = self.value(item, depth + 1)
        return result

    def value(self, value: Any, depth: int) -> Any:
        """Bound arbitrary nesting and reject payloads outside the projected view."""
        self.remaining -= 1
        if self.remaining < 0 or depth > 5:
            raise ValueError("capture is too complex")
        if isinstance(value, Mapping):
            return self.mapping(value, depth)
        if type(value) in (list, tuple):
            bounded(len(value), 0, 512)
            return [self.value(item, depth + 1) for item in value]
        return self._leaf(value)

    def _leaf(self, value: Any) -> Any:
        """Admit only known observed objects and bounded JSON primitives."""
        if isinstance(value, ToolObservation):
            return self._call(value)
        if type(value) is ToolActivity:
            if (
                id(value) not in self.tools
                or value.arguments is not None
                or value.result is not None
            ):
                raise ValueError("unobserved tool activity")
            return asdict(value)
        if type(value) is Evidence:
            if value is not self.event.evidence:
                raise ValueError("unapproved evidence")
            return asdict(value)
        return _scalar(value)

    def _call(self, value: ToolObservation) -> dict[str, Any]:
        """Persist structural call fields only, even if the callback saw owner IDs."""
        if value is self.argument:
            (value,) = self.event.observations
        call = self.observed.get(id(value))
        if call is None:
            raise ValueError("unobserved tool call")
        self.selected.add(call.id)
        return asdict(call)


def project_capture(
    fields: Mapping[str, Any],
    event: EvaluationEvent,
    argument: EvaluationEvent | ToolCall,
) -> tuple[dict[str, Any], tuple[ToolObservation, ...]]:
    """Constrain derived tool counts and scoring to the explicitly selected calls."""
    if not isinstance(fields, Mapping):
        raise TypeError("capture requires a field mapping")
    if not fields:
        return {}, ()
    projection = _Projection(event, argument)
    data = projection.mapping(fields)
    # Stop encoding at the limit, including when the same approved evidence
    # object was referenced under several different keys.
    remaining = _MAX_BYTES
    for chunk in json.JSONEncoder(allow_nan=False, ensure_ascii=False).iterencode(data):
        remaining -= len(chunk.encode())
        if remaining < 0:
            raise ValueError("oversized evaluation capture")
    calls = tuple(call for call in event.observations if call.id in projection.selected)
    return data, calls

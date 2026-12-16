"""Function decorators and immutable lifecycle registrations for online evaluations."""

from __future__ import annotations

from collections.abc import Awaitable, Callable, Sequence
from dataclasses import dataclass, field, replace
import inspect
from pathlib import Path
from typing import Literal, TypeVar

from ._eval_online_types import (
    EvaluationDecision,
    EvaluationEvent,
    Metric,
    OnlineOptions,
    Projector,
    ToolCall,
    _code,
    _probability,
)
from .lifecycle import _ONLINE_EVAL_ATTRIBUTE, _validate_storage_name, registrations_for
from .storage_registry import CustomStorage


_Decision = EvaluationDecision | None | Awaitable[EvaluationDecision | None]
_InvocationPolicy = Callable[[EvaluationEvent], _Decision]
_ToolPolicy = Callable[[ToolCall], _Decision]
Policy = _InvocationPolicy | _ToolPolicy
_Invocation = TypeVar("_Invocation", bound=_InvocationPolicy)
_Tool = TypeVar("_Tool", bound=_ToolPolicy)
_Policy = TypeVar("_Policy", bound=Policy)
_Factory = Callable[[], CustomStorage]


@dataclass(frozen=True, slots=True)
class OnlineRegistration:
    """Validated policy settings and the source references needed by the worker."""

    name: str
    version: str
    store: str
    options: OnlineOptions
    sample_rate: float
    scope: Literal["invocation", "tool_call"]
    registry: str | None
    capture_session_id: bool
    capture_user_id: bool
    source: Path | None = None
    project: Path | None = None
    line: int = 0
    store_factory: _Factory | None = field(default=None, repr=False)
    registry_factory: _Factory | None = field(default=None, repr=False)

    def __post_init__(self) -> None:
        """Validate policy bindings before connecting to a store."""
        _code(self.name)
        _code(self.version)
        _probability(self.sample_rate)
        _validate_storage_name(self.store, kind="online evaluation store")
        if self.registry is not None:
            _validate_storage_name(self.registry, kind="evaluation registry")
        if self.scope not in ("invocation", "tool_call"):
            raise ValueError("invalid online evaluation scope")
        if (
            type(self.capture_session_id) is not bool
            or type(self.capture_user_id) is not bool
        ):
            raise TypeError("capture identity options must be boolean")


def online_registration(value: object) -> OnlineRegistration | None:
    """Read a registration only from an explicitly decorated function."""
    if not inspect.isfunction(value):
        return None
    registration = vars(value).get(_ONLINE_EVAL_ATTRIBUTE)
    return registration if isinstance(registration, OnlineRegistration) else None


def registration(callback: Policy) -> OnlineRegistration:
    """Reject stale or undecorated declarations before evaluating any turns."""
    item = online_registration(callback)
    if item is None:
        raise ValueError("expected a registered online evaluation")
    return item


def _check_policy(policy: Policy) -> None:
    """Validate a single positional event parameter and exclusive lifecycle ownership."""
    if (
        not inspect.isfunction(policy)
        or inspect.isgeneratorfunction(policy)
        or inspect.isasyncgenfunction(policy)
    ):
        raise TypeError("online evaluation requires a sync or async function")
    if (
        online_registration(policy)
        or registrations_for(policy)
        or getattr(policy, "__harnest_tool__", False)
    ):
        raise TypeError("online evaluation decorators cannot be stacked")
    params = tuple(inspect.signature(policy).parameters.values())
    if len(params) != 1 or params[0].kind not in (
        inspect.Parameter.POSITIONAL_ONLY,
        inspect.Parameter.POSITIONAL_OR_KEYWORD,
    ):
        raise TypeError(
            "online evaluation requires exactly one positional event argument"
        )


def _register(
    scope: Literal["invocation", "tool_call"],
    store: str,
    name: str | None,
    version: str,
    sample_rate: float,
    registry: str | None,
    capture_session_id: bool,
    capture_user_id: bool,
    revision: str,
    metrics: Sequence[Metric],
    project: Projector | None,
    metadata_keys: Sequence[str],
    max_calls_per_day: int,
    concurrency: int,
    queue_size: int,
    timeout_seconds: float,
    conversation_secret: bytes | None,
) -> Callable[[_Policy], _Policy]:
    """Validate options immediately, then bind each declaration to its function."""
    if conversation_secret is not None and (
        not isinstance(conversation_secret, bytes) or len(conversation_secret) < 32
    ):
        raise ValueError("conversation_secret requires at least 32 bytes")
    if isinstance(metadata_keys, str):
        raise TypeError("metadata_keys requires a sequence of keys")
    options = OnlineOptions(
        revision,
        tuple(metrics),
        project,
        tuple(metadata_keys),
        max_calls_per_day,
        concurrency,
        queue_size,
        timeout_seconds,
        conversation_secret,
    )
    registration = OnlineRegistration(
        "default" if name is None else name,
        version,
        store,
        options,
        sample_rate,
        scope,
        registry,
        capture_session_id,
        capture_user_id,
    )

    def decorate(policy: _Policy) -> _Policy:
        """Keep the authored function so execution and discovery agree on its identity."""
        _check_policy(policy)
        # A method lives on its class and will never appear in the module exports
        # scanned by lifecycle discovery. Reject it instead of silently opting out.
        parent = policy.__qualname__.rpartition(".")[0]
        if parent and not parent.endswith("<locals>"):
            raise TypeError("online evaluation requires a module-level function")
        if name is None and policy.__name__.startswith("_"):
            raise ValueError("supply an explicit name= for private evaluation functions")
        bound = replace(
            registration,
            name=policy.__name__ if name is None else name,
            line=policy.__code__.co_firstlineno,
        )
        setattr(policy, _ONLINE_EVAL_ATTRIBUTE, bound)
        return policy

    return decorate


def online(
    *,
    store: str,
    name: str | None = None,
    version: str = "1",
    sample_rate: float = 1.0,
    registry: str | None = None,
    capture_session_id: bool = False,
    capture_user_id: bool = False,
    revision: str = "default",
    metrics: Sequence[Metric] = (),
    project: Projector | None = None,
    metadata_keys: Sequence[str] = (),
    max_calls_per_day: int = 0,
    concurrency: int = 2,
    queue_size: int = 128,
    timeout_seconds: float = 10,
    conversation_secret: bytes | None = None,
) -> Callable[[_Invocation], _Invocation]:
    """Register a function to select and capture completed responses."""
    return _register(
        "invocation",
        store,
        name,
        version,
        sample_rate,
        registry,
        capture_session_id,
        capture_user_id,
        revision,
        metrics,
        project,
        metadata_keys,
        max_calls_per_day,
        concurrency,
        queue_size,
        timeout_seconds,
        conversation_secret,
    )


def on_tool_call(
    *,
    store: str,
    name: str | None = None,
    version: str = "1",
    sample_rate: float = 1.0,
    registry: str | None = None,
    capture_session_id: bool = False,
    capture_user_id: bool = False,
    revision: str = "default",
    metrics: Sequence[Metric] = (),
    project: Projector | None = None,
    metadata_keys: Sequence[str] = (),
    max_calls_per_day: int = 0,
    concurrency: int = 2,
    queue_size: int = 128,
    timeout_seconds: float = 10,
    conversation_secret: bytes | None = None,
) -> Callable[[_Tool], _Tool]:
    """Register a function triggered by each completed tool call."""
    return _register(
        "tool_call",
        store,
        name,
        version,
        sample_rate,
        registry,
        capture_session_id,
        capture_user_id,
        revision,
        metrics,
        project,
        metadata_keys,
        max_calls_per_day,
        concurrency,
        queue_size,
        timeout_seconds,
        conversation_secret,
    )

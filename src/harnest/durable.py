"""Opt agents, graphs, tools, tasks and schedules into durable execution."""

from __future__ import annotations

from collections.abc import Callable, Mapping
from contextlib import contextmanager
from contextvars import ContextVar
from dataclasses import dataclass
from datetime import timedelta
import hashlib
import re
from typing import Any, Iterator, TypeVar, overload

from ._agent_tool import _register_tool
from ._durability_config import RunPolicy
from .agent import AgentDefinition, _AdvancedAgentDefinition
from .cron import _register_cron
from .frameworks.base import FrameworkName
from .frameworks.registry import iter_probe_adapters, require_framework
from .graph import Graph as _Graph
from .structured import PydanticModel
from .task import TaskCallable, _register_task


F = TypeVar("F", bound=Callable[..., Any])


@dataclass(frozen=True, slots=True)
class Agent(AgentDefinition, RunPolicy):
    """Declare a managed agent whose runs checkpoint in memory or in lifecycle storage."""

    def __post_init__(self) -> None:
        """Keep the managed definition contract and validate replay options."""
        AgentDefinition.__post_init__(self)
        self._validate_recovery()

    @classmethod
    def advanced(
        cls,
        target: Any,
        *,
        name: str | None = None,
        input_adapter: Callable[[str, Mapping[str, Any]], Any] | None = None,
        output_adapter: Callable[[Any], Any] | None = None,
        journal_tools: bool = True,
        journal_models: bool = False,
        retention: str = "7d",
        max_attempts: int = 3,
        lease_seconds: int = 30,
    ) -> _AdvancedAgentDefinition:
        """Opt a native entrypoint into recovery without mutating its framework object."""
        return _AdvancedRoot(
            target, name, input_adapter, output_adapter,
            journal_tools=journal_tools, journal_models=journal_models,
            retention=retention, max_attempts=max_attempts, lease_seconds=lease_seconds,
        )


@dataclass(frozen=True, slots=True)
class _AdvancedRoot(_AdvancedAgentDefinition, RunPolicy):
    """Preserve native target validation and recovery options through adapter selection."""

    def __post_init__(self) -> None:
        """Validate both the framework bridge and its declared policy."""
        _AdvancedAgentDefinition.__post_init__(self)
        self._validate_recovery()


@dataclass(frozen=True, slots=True)
class Graph(_Graph, RunPolicy):
    """Declare a workflow whose runs checkpoint in memory or in lifecycle storage."""

    def __post_init__(self) -> None:
        """Apply graph validation before opting the workflow into recovery."""
        _Graph.__post_init__(self)
        self._validate_recovery()


@overload
def tool(function: F) -> F: ...


@overload
def tool(
    *,
    description: str | None = None,
    output_schema: PydanticModel | None = None,
    journal: bool = True,
    permission: str | None = None,
) -> Callable[[F], F]: ...


def tool(
    function: F | None = None,
    *,
    description: str | None = None,
    output_schema: PydanticModel | None = None,
    journal: bool = True,
    permission: str | None = None,
) -> F | Callable[[F], F]:
    """Register an async tool with replayable steps, waits and results.

    A persistent provider lets Harnest resume this call after a restart.
    The caller needs its own durable entrypoint for whole-run recovery.
    """
    return _register_tool(
        function, replay=True, description=description, output_schema=output_schema,
        journal=journal, permission=permission,
    )


@overload
def task(function: F) -> TaskCallable[F]: ...


@overload
def task(
    *,
    queue: str = "default",
    max_retries: int = 3,
    timeout: float | timedelta | None = None,
    concurrency_key: str | None = None,
    concurrency_limit: int = 1,
    rate_limit: int | tuple[int, float] | None = None,
    priority: int = 0,
) -> Callable[[F], TaskCallable[F]]: ...


def task(
    function: F | None = None,
    *,
    queue: str = "default",
    max_retries: int = 3,
    timeout: float | timedelta | None = None,
    concurrency_key: str | None = None,
    concurrency_limit: int = 1,
    rate_limit: int | tuple[int, float] | None = None,
    priority: int = 0,
) -> Any:
    """Queue work with replay of completed steps across retries.

    Direct calls stay inline. A persistent provider allows queued jobs to
    survive restarts. The queue options match ``harnest.task.task``.
    """
    return _register_task(
        function, replay=True, queue=queue, max_retries=max_retries, timeout=timeout,
        concurrency_key=concurrency_key, concurrency_limit=concurrency_limit,
        rate_limit=rate_limit, priority=priority,
    )


def cron(
    schedule: str | None = None,
    *,
    arguments: Mapping[str, Any] | None = None,
    timezone: str = "UTC",
    queue: str = "default",
    max_retries: int = 3,
) -> Callable[[F], TaskCallable[F]]:
    """Register a replayable UTC schedule in cron/ with a durable queued task.

    Omit the expression for dynamic schedules. Direct calls stay inline.
    """
    return _register_cron(
        schedule, replay=True, arguments=arguments, timezone=timezone, queue=queue,
        max_retries=max_retries,
    )


_ARTIFACT_VERSION = "harnest-continuation/v1"
_IDENTIFIER = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._:/+-]{0,255}$")
_FRAMEWORK_IDENTIFIER = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._:/+-]{0,2047}$")


@dataclass(frozen=True, slots=True)
class ResumeArtifact:
    """Private framework identity required to resume one persisted tool call."""

    framework: FrameworkName
    framework_invocation_id: str
    tool_call_id: str
    tool_name: str
    version: str = _ARTIFACT_VERSION

    def __post_init__(self) -> None:
        """Reject identities that cannot safely cross storage backends."""

        require_framework(self.framework, "durable resume framework")
        for name, value in (
            ("tool_call_id", self.tool_call_id),
            ("tool_name", self.tool_name),
            ("version", self.version),
        ):
            if not isinstance(value, str) or not _IDENTIFIER.fullmatch(value):
                raise ValueError(f"durable resume {name} is invalid")
        # LangGraph's managed thread id contains the encoded ownership scope
        # and can exceed the smaller identifiers used in public declarations.
        if not isinstance(self.framework_invocation_id, str) or not _FRAMEWORK_IDENTIFIER.fullmatch(
            self.framework_invocation_id
        ):
            raise ValueError("durable resume framework_invocation_id is invalid")

    def public_dict(self) -> dict[str, str]:
        """Serialize only stable framework identity for durable persistence."""

        return {
            "framework": self.framework,
            # The v1 storage format keeps its original key so pending calls survive
            # the Python naming cleanup without changing replay identity.
            "native_invocation_id": self.framework_invocation_id,
            "tool_call_id": self.tool_call_id,
            "tool_name": self.tool_name,
            "version": self.version,
        }

    @classmethod
    def from_mapping(cls, value: Mapping[str, Any]) -> "ResumeArtifact":
        """Restore persisted identity without accepting extra compatibility fields."""

        expected = {
            "framework",
            "native_invocation_id",
            "tool_call_id",
            "tool_name",
            "version",
        }
        if not isinstance(value, Mapping) or set(value) != expected:
            raise ValueError("durable resume artifact fields are invalid")
        fields = dict(value)
        fields["framework_invocation_id"] = fields.pop("native_invocation_id")
        return cls(**fields)


@dataclass(frozen=True, slots=True)
class FrameworkResumeInput:
    """Private input that asks a framework driver to resume one saved call."""

    artifact: ResumeArtifact
    value: Any

    def __post_init__(self) -> None:
        """Require compiler-owned identity before bypassing ordinary user input."""

        if not isinstance(self.artifact, ResumeArtifact):
            raise TypeError("framework resume input requires a ResumeArtifact")


class FrameworkDurableSuspended(RuntimeError):
    """Control flow raised after a framework durably records an external wait."""


@dataclass(frozen=True, slots=True)
class FrameworkDurableCall:
    """Active framework call identity inherited by plugin continuation ports."""

    artifact: ResumeArtifact

    def submission_key(
        self,
        *,
        application_id: str,
        user_id: str,
        session_id: str,
        run_id: str,
        provider: str,
        capability: str,
    ) -> str:
        """Derive a stable opaque key that survives framework node replay."""

        # The native tool-call id is stable across framework replay. Binding all
        # ownership fields prevents a provider from accidentally deduplicating
        # two tenants or applications onto the same external submission.
        values = (
            application_id,
            user_id,
            session_id,
            run_id,
            provider,
            capability,
            self.artifact.framework,
            self.artifact.framework_invocation_id,
            self.artifact.tool_call_id,
        )
        encoded = "\0".join(values).encode("utf-8")
        return "harnest-submission-v1." + hashlib.sha256(encoded).hexdigest()

    def suspend(self, pending: Any) -> Any:
        """Enter the selected framework's persisted suspension primitive."""

        from .frameworks.registry import get_framework

        return get_framework(self.artifact.framework).suspend_durable(pending)


_ACTIVE_FRAMEWORK_CALL: ContextVar[FrameworkDurableCall | None] = ContextVar(
    "harnest_framework_durable_call", default=None
)


def current_framework_durable_call() -> FrameworkDurableCall | None:
    """Return the active framework call without exposing mutation authority."""

    return _ACTIVE_FRAMEWORK_CALL.get()


@contextmanager
def framework_durable_call(artifact: ResumeArtifact) -> Iterator[None]:
    """Bind framework identity only for the dynamic extent of one durable tool."""

    call = FrameworkDurableCall(artifact)
    token = _ACTIVE_FRAMEWORK_CALL.set(call)
    try:
        yield
    finally:
        _ACTIVE_FRAMEWORK_CALL.reset(token)


def is_framework_suspension(error: BaseException) -> bool:
    """Ask available adapters whether an exception is framework control flow."""

    from ._wake import Parked

    return isinstance(error, (FrameworkDurableSuspended, Parked)) or any(
        adapter.is_suspension(error) for adapter in iter_probe_adapters()
    )


def is_durable_tool(value: Any) -> bool:
    """Read the marker propagated through Harnest and framework wrappers."""

    return getattr(value, "__harnest_durable_tool__", False) is True


def _required_identity(value: Any, name: str) -> str:
    """Fail closed when a framework omits a persistence correlation field."""

    if not isinstance(value, str) or not value:
        raise RuntimeError(f"durable framework tool requires {name}")
    return value


def _tool_name(value: Callable[..., Any]) -> str:
    """Return the model-visible callable identity used for native resumption."""

    name = getattr(value, "__name__", None)
    if not isinstance(name, str) or not name:
        raise TypeError("durable tool must expose a stable __name__")
    return name


__all__ = [
    "Agent",
    "Graph",
    "tool",
    "task",
    "cron",
    "step",
    "signal",
    "sleep",
    "wait_for_signal",
    "FrameworkDurableSuspended",
    "FrameworkDurableCall",
    "FrameworkResumeInput",
    "ResumeArtifact",
    "current_framework_durable_call",
    "is_durable_tool",
    "framework_durable_call",
]


async def step(name: str, function: Callable[..., Any], /, *args: Any, **kwargs: Any) -> Any:
    """Record a successful JSON step and reuse it at the same replay position."""

    from ._journal import current

    active = current()
    if active is None:
        raise RuntimeError("durable.step requires a running Harnest invocation or task with durability enabled. Use harnest.durable to declare a tool, task, cron, agent or graph.")
    if not isinstance(name, str) or not name.strip() or len(name) > 256 or not callable(function):
        raise ValueError("durable.step needs a short nonempty name and callable")
    return await active.call(
        "step", active.position("step", name), name, lambda: function(*args, **kwargs)
    )


async def sleep(duration: timedelta | float) -> None:
    """Release the current invocation or worker until the interval has elapsed."""
    from ._wake import delay, wait

    await wait("sleep", "sleep", delay(duration))


async def wait_for_signal(name: str, *, timeout: timedelta | float | None = None) -> Any:
    """Suspend until a scoped signal arrives or raise TimeoutError on expiry."""
    from ._wake import delay, wait

    return await wait("signal", name, None if timeout is None else delay(timeout))


async def signal(run_id: str, name: str, payload: Any = None) -> bool:
    """Deliver one result to a named wait for this application and owner."""
    from ._wake import signal as deliver

    return await deliver(run_id, name, payload)

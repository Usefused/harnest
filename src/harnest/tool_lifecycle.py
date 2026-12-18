"""Portable lifecycle execution around Harnest-managed tools."""

from __future__ import annotations

from .lifecycle_transition import _after_transition

from collections.abc import Iterator

from collections.abc import Awaitable, Callable, Mapping, Sequence
from contextlib import contextmanager
from contextvars import ContextVar
from dataclasses import dataclass, field
import asyncio
import functools
import inspect
from types import MappingProxyType
from typing import TYPE_CHECKING, Any, TypeVar

from .lifecycle import LifecycleListener
from .lifecycle_transition import Finish, Next, TransitionContext, UNCHANGED
from ._annotations import preserve_wrapped_annotations
from ._tool_call import active_observations
from ._subagent_owner import tool_owner_scope


if TYPE_CHECKING:
    from ._eval_observations import _Attempt


F = TypeVar("F", bound=Callable[..., Any])
_PHASES = frozenset({"before_tool", "after_tool", "on_tool_error"})
_SYNC_BODY = "__harnest_sync_tool_body__"


class ToolLifecycleError(TypeError):
    """A tool interceptor returned invalid or ambiguous control flow."""


@dataclass(frozen=True, slots=True)
class ToolCallRequest:
    """Provider-neutral arguments for one managed tool call."""

    name: str
    args: tuple[Any, ...] = ()
    kwargs: Mapping[str, Any] = field(default_factory=dict)

    def __post_init__(self) -> None:
        """Freeze keyword arguments without serializing tool-owned values."""

        if not isinstance(self.name, str) or not self.name.strip():
            raise ValueError("tool call name must be a non-empty string")
        if not isinstance(self.args, tuple):
            raise TypeError("tool call args must be a tuple")
        if not isinstance(self.kwargs, Mapping):
            raise TypeError("tool call kwargs must be a mapping")
        object.__setattr__(self, "kwargs", MappingProxyType(dict(self.kwargs)))


@dataclass(frozen=True, slots=True)
class ToolLifecycleContext(TransitionContext):
    """Stable invocation identity associated with one managed tool call."""

    framework: str
    agent_name: str
    invocation_id: str
    user_id: str
    session_id: str
    tool_name: str


class ToolLifecyclePipeline:
    """Apply explicit portable interceptors around one managed tool call."""

    def __init__(self, listeners: Sequence[LifecycleListener], *, marked_calls: Any = None) -> None:
        """Share the marker journal only with tools in this runtime."""
        self.marked_calls = marked_calls
        selected = (item for item in listeners if item.phase in _PHASES)
        self._listeners = tuple(sorted(selected, key=_listener_order))
        # Synchronous tools keep their direct call path unless a hook must be awaited.
        self.awaits_hooks = any(_is_async(item.callback) for item in self._listeners)

    async def run(
        self,
        request: ToolCallRequest,
        handler: Callable[[ToolCallRequest], Awaitable[Any]],
        context: ToolLifecycleContext,
    ) -> Any:
        """Run one asynchronous tool call and notify errors without masking them."""

        try:
            current, finished = await self._before(context, request)
            result = finished.result if finished is not None else await handler(current)
            return await self._after(context, result)
        except BaseException as error:
            from .durable import is_framework_suspension

            # LangGraph interrupts are successful control flow whose checkpoint
            # must propagate untouched; reporting them as tool failures would
            # corrupt lifecycle audit semantics.
            if is_framework_suspension(error):
                raise
            await self._notify(context, error)
            raise

    def run_sync(
        self,
        request: ToolCallRequest,
        handler: Callable[[ToolCallRequest], Any],
        context: ToolLifecycleContext,
    ) -> Any:
        """Run one synchronous tool call while rejecting asynchronous hooks."""

        try:
            current, finished = self._before_sync(context, request)
            result = finished.result if finished is not None else handler(current)
            return self._after_sync(context, result)
        except BaseException as error:
            self._notify_sync(context, error)
            raise

    async def _before(
        self, context: ToolLifecycleContext, request: ToolCallRequest
    ) -> tuple[ToolCallRequest, Finish[Any] | None]:
        current = request
        for listener in self._phase("before_tool"):
            transition = await _resolve(listener.callback(context, current))
            current, finished = _before_transition(listener, current, transition)
            if finished is not None:
                return current, finished
        return current, None

    def _before_sync(
        self, context: ToolLifecycleContext, request: ToolCallRequest
    ) -> tuple[ToolCallRequest, Finish[Any] | None]:
        current = request
        for listener in self._phase("before_tool"):
            transition = _sync(listener.callback(context, current), listener)
            current, finished = _before_transition(listener, current, transition)
            if finished is not None:
                return current, finished
        return current, None

    async def _after(self, context: ToolLifecycleContext, result: Any) -> Any:
        current = result
        for listener in self._phase("after_tool"):
            transition = await _resolve(listener.callback(context, current))
            current, finished = _after_transition(
                current, transition, error_type=ToolLifecycleError,
                listener=f"tool listener {listener.identity}",
            )
            if finished:
                break
        return current

    def _after_sync(self, context: ToolLifecycleContext, result: Any) -> Any:
        current = result
        for listener in self._phase("after_tool"):
            transition = _sync(listener.callback(context, current), listener)
            current, finished = _after_transition(
                current, transition, error_type=ToolLifecycleError,
                listener=f"tool listener {listener.identity}",
            )
            if finished:
                break
        return current

    async def _notify(
        self, context: ToolLifecycleContext, error: BaseException
    ) -> None:
        for listener in self._phase("on_tool_error"):
            try:
                await _resolve(listener.callback(context, error))
            except BaseException:
                continue

    def _notify_sync(
        self, context: ToolLifecycleContext, error: BaseException
    ) -> None:
        for listener in self._phase("on_tool_error"):
            try:
                _sync(listener.callback(context, error), listener)
            except BaseException:
                continue

    def _phase(self, phase: str) -> tuple[LifecycleListener, ...]:
        return tuple(item for item in self._listeners if item.phase == phase)


_ACTIVE_TOOL_PIPELINE: ContextVar[ToolLifecyclePipeline | None] = ContextVar(
    "harnest_tool_lifecycle_pipeline", default=None
)


@contextmanager
def tool_lifecycle_scope(listeners: Sequence[LifecycleListener]) -> Iterator[None]:
    """Bind root lifecycle policy so nested managed tool calls inherit it."""

    with _tool_lifecycle_pipeline_scope(ToolLifecyclePipeline(listeners)):
        yield


@contextmanager
def _tool_lifecycle_pipeline_scope(pipeline: ToolLifecyclePipeline) -> Iterator[None]:
    """Bind one prevalidated pipeline for repeated runtime invocations."""

    if not isinstance(pipeline, ToolLifecyclePipeline):
        raise TypeError("tool lifecycle pipeline must be ToolLifecyclePipeline")
    token = _ACTIVE_TOOL_PIPELINE.set(pipeline)
    try:
        yield
    finally:
        _ACTIVE_TOOL_PIPELINE.reset(token)


def wrap_lifecycle_tool(function: F) -> F:
    """Apply local tool policy and optional observation once per call."""

    return _wrap_lifecycle_tool(function, local=True)


def _wrap_lifecycle_tool(function: F, *, local: bool) -> F:
    """The outer MCP boundary owns remote observations, including early finishes."""

    if getattr(function, "__harnest_tool_lifecycle_wrapped__", False):
        return function
    wrapped = _wrap_async_tool(function, local) if inspect.iscoroutinefunction(function) else _wrap_sync_tool(function)
    setattr(wrapped, "__harnest_tool_lifecycle_wrapped__", True)
    return wrapped


def _wrap_async_tool(function: F, local: bool) -> F:
    """Route managed calls through the journal before observing real executions."""
    from .durable import is_durable_tool

    marked = is_durable_tool(function)

    @functools.wraps(function)
    async def invoke(*args: Any, **kwargs: Any) -> Any:
        """Place observation inside journal replay so cached results cannot count twice."""
        from .agent_principal import require_capability

        require_capability(invoke, name=function.__name__)
        # SubAgents this call starts, including in its hooks, end with the call.
        async with tool_owner_scope():
            from ._journal import current, execution, tool_result

            active = current()
            # A marked tool called by a durable job replays with that job's lease.
            if active is not None and active.scoped is None and (marked or not active.task):
                return await tool_result(function, lambda: execute(args, kwargs))
            if marked:
                pipeline = _ACTIVE_TOOL_PIPELINE.get()
                lookup = pipeline.marked_calls if pipeline else None
                if lookup and (scoped := lookup(create=True)) is not None:
                    return await scoped.tool(function, lambda: execute(args, kwargs), args, kwargs)
            if active is None:
                return await execute(args, kwargs)
            # A plain tool called inside a marked function does not inherit its journal.
            with execution(None):
                return await execute(args, kwargs)

    async def execute(args: tuple[Any, ...], kwargs: dict[str, Any]) -> Any:
        """Run the authored coroutine inside its hooks and optional observation."""
        return await _execute_async(function.__name__, function, args, kwargs, local=local)

    preserve_wrapped_annotations(invoke, function)
    return invoke  # type: ignore[return-value]


async def _execute_async(
    name: str,
    body: Callable[..., Awaitable[Any]],
    args: tuple[Any, ...],
    kwargs: dict[str, Any],
    *,
    local: bool,
) -> Any:
    """Observe local execution without suppressing nested calls to other tools."""
    observations = active_observations() if local else None
    attempt = observations.begin(name) if observations else None
    try:
        result = await _dispatch_async(name, body, args, kwargs, attempt)
    except BaseException as error:
        if attempt:
            attempt.exception(error, attempt.dispatched)
        raise
    if attempt:
        attempt.returned(result, attempt.dispatched)
    return result


async def _dispatch_async(
    name: str,
    body: Callable[..., Awaitable[Any]],
    args: tuple[Any, ...],
    kwargs: dict[str, Any],
    attempt: _Attempt | None,
) -> Any:
    """Mark the handler boundary separately from a short circuit in a hook."""
    pipeline = _ACTIVE_TOOL_PIPELINE.get()
    if pipeline is None:
        if attempt:
            attempt.dispatched = True
        return await body(*args, **kwargs)

    async def handler(updated: ToolCallRequest) -> Any:
        """Record that the body ran before handing it the hooks' arguments."""
        if attempt:
            attempt.dispatched = True
        return await body(*updated.args, **dict(updated.kwargs))

    return await pipeline.run(ToolCallRequest(name, args, kwargs), handler, _tool_context(name))


def _wrap_sync_tool(function: F) -> F:
    """Route a synchronous managed call through the active pipeline."""

    @functools.wraps(function)
    def invoke(*args: Any, **kwargs: Any) -> Any:
        """Keep call observation scoped to actual managed tool invocation."""
        from .agent_principal import require_capability

        require_capability(invoke, name=function.__name__)
        observations = active_observations()
        attempt = observations.begin(function.__name__) if observations else None
        try:
            result = dispatch(args, kwargs, attempt)
        except BaseException as error:
            if attempt:
                attempt.exception(error, attempt.dispatched)
            raise
        if attempt:
            attempt.returned(result, attempt.dispatched)
        return result

    def dispatch(args: tuple[Any, ...], kwargs: dict[str, Any], attempt: _Attempt | None) -> Any:
        """Distinguish a locally executed function from a cached hook response."""
        pipeline = _ACTIVE_TOOL_PIPELINE.get()
        if pipeline is None:
            if attempt:
                attempt.dispatched = True
            return function(*args, **kwargs)
        request = ToolCallRequest(function.__name__, args, kwargs)

        def handler(updated: ToolCallRequest) -> Any:
            if attempt:
                attempt.dispatched = True
            return function(*updated.args, **dict(updated.kwargs))

        return pipeline.run_sync(request, handler, _tool_context(request.name))

    preserve_wrapped_annotations(invoke, function)
    # awaitable_tool needs the unwrapped body to put awaited hooks around it.
    setattr(invoke, _SYNC_BODY, (invoke, function))
    return invoke  # type: ignore[return-value]


def awaitable_tool(function: Any, *, offload: bool = False) -> Any:
    """Let an async caller run a synchronous managed tool with async hooks.

    Frameworks call this version, because a synchronous call cannot await.
    ``offload`` runs the authored body in a worker thread, for callers that
    already kept synchronous tools off the event loop. Other values, including
    tools that are already async, are returned unchanged.
    """

    owner, body = getattr(function, _SYNC_BODY, (None, None))
    # functools.wraps copies the marker. Another decorator around the tool must
    # still run, so only the managed wrapper itself is replaced.
    if owner is None or owner is not function:
        return function

    async def run_body(*args: Any, **kwargs: Any) -> Any:
        """Keep the authored body on the thread its caller chose."""
        return await _offload(body, args, kwargs) if offload else body(*args, **kwargs)

    @functools.wraps(function)
    async def invoke(*args: Any, **kwargs: Any) -> Any:
        """Use the direct call unless the active policy has a hook to await."""
        pipeline = _ACTIVE_TOOL_PIPELINE.get()
        if pipeline is None or not pipeline.awaits_hooks:
            return await _offload(function, args, kwargs) if offload else function(*args, **kwargs)
        from .agent_principal import require_capability

        require_capability(invoke, name=function.__name__)
        # An async hook can start SubAgents, which must end with this call.
        async with tool_owner_scope():
            return await _execute_async(function.__name__, run_body, args, kwargs, local=True)

    preserve_wrapped_annotations(invoke, function)
    setattr(invoke, "__harnest_awaitable_tool__", True)
    return invoke


async def _offload(function: Callable[..., Any], args: tuple[Any, ...], kwargs: dict[str, Any]) -> Any:
    """Run one synchronous call in a worker thread with the caller's context."""

    def call() -> Any:
        """Convert StopIteration, which asyncio futures cannot carry."""
        try:
            return function(*args, **kwargs)
        except StopIteration as error:
            raise RuntimeError("tool raised StopIteration") from error

    return await asyncio.to_thread(call)


def _tool_context(name: str) -> ToolLifecycleContext:
    """Derive tool ownership only from Harnest's revocable invocation context."""

    from . import context

    active = context.current()
    return ToolLifecycleContext(
        framework=active.framework,
        agent_name=active.agent_name,
        invocation_id=active.invocation_id,
        user_id=active.user_id,
        session_id=active.session_id,
        tool_name=name,
    )


def _before_transition(
    listener: LifecycleListener, current: ToolCallRequest, value: Any
) -> tuple[ToolCallRequest, Finish[Any] | None]:
    """Require explicit flow for new tool interceptors to prevent accidental bypass."""

    if isinstance(value, Finish):
        return current, value
    if not isinstance(value, Next):
        raise _transition_error(listener, "context.next(...) or context.finish(...)")
    if value.value is UNCHANGED:
        return current, None
    if not isinstance(value.value, ToolCallRequest):
        raise _transition_error(listener, "context.next(ToolCallRequest)")
    return value.value, None


def _transition_error(listener: LifecycleListener, expected: str) -> ToolLifecycleError:
    return ToolLifecycleError(
        f"tool listener {listener.identity} must return {expected}"
    )


def _listener_order(listener: LifecycleListener) -> tuple[Any, ...]:
    return (
        listener.order,
        listener.relative_path,
        listener.line,
        listener.function_name,
    )


async def _resolve(value: Any) -> Any:
    return await value if inspect.isawaitable(value) else value


def _sync(value: Any, listener: LifecycleListener) -> Any:
    if not inspect.isawaitable(value):
        return value
    closer = getattr(value, "close", None)
    if callable(closer):
        closer()
    raise RuntimeError(
        f"tool listener {listener.identity} is async, but your code called the "
        "tool directly from synchronous code; define the hook with 'def', or the "
        "tool with 'async def' and await it"
    )


def _is_async(callback: Any) -> bool:
    """Recognize coroutine functions and objects with an async ``__call__``."""

    return inspect.iscoroutinefunction(callback) or inspect.iscoroutinefunction(
        getattr(callback, "__call__", None)
    )


__all__ = [
    "ToolCallRequest",
    "ToolLifecycleContext",
    "ToolLifecycleError",
    "ToolLifecyclePipeline",
    "tool_lifecycle_scope",
    "wrap_lifecycle_tool",
]

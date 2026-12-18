"""Portable model-call lifecycle and framework-specific adapters."""

from __future__ import annotations

from collections.abc import Iterator, Mapping, MutableMapping

import inspect
from contextlib import contextmanager
from contextvars import ContextVar
from dataclasses import replace
from types import MappingProxyType
from typing import Any, Awaitable, Callable, Sequence

from .lifecycle import (
    LifecycleListener,
    ModelCallRequest,
    ModelCallResponse,
    ModelLifecycleContext,
)
from .lifecycle_transition import Finish, Next, UNCHANGED


class ModelLifecycleError(TypeError):
    """A portable model listener returned an invalid transformation."""


_ACTIVE_MODEL_CONTEXT: ContextVar[ModelLifecycleContext | None] = ContextVar(
    "harnest_model_lifecycle_context", default=None
)
_HIDDEN_MODEL_TOOLS: ContextVar[dict[str | None, frozenset[str]] | None] = ContextVar(
    "harnest_hidden_model_tools", default=None
)


@contextmanager
def model_invocation_scope(context: Any) -> Iterator[None]:
    """Bind neutral invocation identity and per-invocation hidden-tool state to nested model callbacks."""

    raw_metadata = getattr(context, "metadata", None)
    # Forward caller metadata only when present as a mapping; otherwise default to empty.
    metadata = raw_metadata if isinstance(raw_metadata, Mapping) else {}
    value = ModelLifecycleContext(
        context.framework,
        agent_name=context.agent_name,
        invocation_id=context.invocation_id,
        user_id=context.user_id,
        session_id=context.session_id,
        metadata=metadata,
    )
    attributes = getattr(context, "attributes", None)
    # Reuse one hidden-tool map across stream advancements without leaking it past invocation exit.
    hidden_store: dict[str | None, frozenset[str]] = (
        attributes.setdefault("_harnest_hidden_model_tools", {})
        if isinstance(attributes, MutableMapping)
        else {}
    )
    from .tokens import _invocation_token_state

    token = _ACTIVE_MODEL_CONTEXT.set(value)
    hidden_token = _HIDDEN_MODEL_TOOLS.set(hidden_store)
    try:
        with _invocation_token_state(context):
            yield
    finally:
        _HIDDEN_MODEL_TOOLS.reset(hidden_token)
        _ACTIVE_MODEL_CONTEXT.reset(token)


def current_model_context(framework: str) -> ModelLifecycleContext:
    """Return the active model lifecycle context for the matching framework."""
    current = _ACTIVE_MODEL_CONTEXT.get()
    # Provide an empty framework-scoped context when executed outside managed runtime drivers.
    if current is None:
        return ModelLifecycleContext(framework)
    # Reject cross-framework leakage if an adapter reads another framework's scope.
    if current.framework != framework:
        raise RuntimeError("model lifecycle framework does not match invocation")
    return current


def current_server_state(context: ModelLifecycleContext) -> Mapping[str, Any]:
    """Read immutable server-owned state from the active session lease for this invocation."""
    # Require explicit user and session identity so server state cannot cross tenant boundaries.
    if not context.user_id or not context.session_id:
        return MappingProxyType({})
    from .context_session import current_session_lease

    lease = current_session_lease(
        user_id=context.user_id,
        session_id=context.session_id,
        invocation_id=context.invocation_id,
    )
    # Return an empty mapping when no matching session lease is active.
    if lease is None:
        return MappingProxyType({})
    return _extract_server_state(lease.record)


def _extract_server_state(record: Any) -> Mapping[str, Any]:
    """Extract server_state from a session record, falling back to reserved application_data."""
    direct = getattr(record, "server_state", None)
    # Prefer a populated dedicated server_state mapping when supplied by the SessionStore.
    if isinstance(direct, Mapping) and direct:
        return MappingProxyType(dict(direct))
    application_data = getattr(record, "application_data", None)
    # Fall back to the reserved application_data lane when server_state is absent or empty.
    if isinstance(application_data, Mapping):
        nested = application_data.get("_harnest_server_state")
        if isinstance(nested, Mapping):
            return MappingProxyType(dict(nested))
    # Preserve an empty mapping when neither direct nor fallback server_state has entries.
    return MappingProxyType(dict(direct)) if isinstance(direct, Mapping) else MappingProxyType({})


def hidden_tools_for(
    original: ModelCallRequest, final: ModelCallRequest
) -> frozenset[str]:
    """Compute the set of tool names removed by before_model listeners."""
    # Only compute removed tools when both original and final requests declare a tool inventory.
    if original.tools is None or final.tools is None:
        return frozenset()
    return frozenset(original.tools) - frozenset(final.tools)


def record_hidden_model_tools(
    agent_name: str | None,
    hidden: frozenset[str],
    *,
    fallback: ContextVar[dict[str | None, frozenset[str]] | None] | None = None,
) -> None:
    """Record hidden tools for the executing agent in the active invocation or adapter fallback."""
    store = _HIDDEN_MODEL_TOOLS.get()
    # Prefer the invocation-scoped store shared across stream advancements and child tasks.
    if store is not None:
        if hidden:
            store[agent_name] = hidden
        else:
            store.pop(agent_name, None)
        return
    # Outside model_invocation_scope, isolate fallback state per task via a copied mapping.
    if fallback is not None:
        existing = fallback.get()
        updated = dict(existing) if existing is not None else {}
        if hidden:
            updated[agent_name] = hidden
        else:
            updated.pop(agent_name, None)
        fallback.set(updated)


def active_hidden_model_tools(
    agent_name: str | None,
    *,
    fallback: ContextVar[dict[str | None, frozenset[str]] | None] | None = None,
) -> frozenset[str]:
    """Return tools hidden by the latest before_model call for the executing agent."""
    store = _HIDDEN_MODEL_TOOLS.get()
    # Prefer the active invocation's hidden-tool table when bound.
    if store is not None:
        return store.get(agent_name, frozenset())
    # Fall back to adapter task-local state only when outside model_invocation_scope.
    if fallback is not None:
        existing = fallback.get()
        if existing is not None:
            return existing.get(agent_name, frozenset())
    return frozenset()


class ModelLifecyclePipeline:
    """Apply ordered neutral listeners around one framework model call."""

    def __init__(self, listeners: Sequence[LifecycleListener], *, framework: str) -> None:
        self._listeners = tuple(
            sorted(
                (
                    item
                    for item in listeners
                    if item.phase
                    in {"before_model", "after_model", "on_model_error"}
                ),
                key=lambda item: (
                    item.order,
                    item.relative_path,
                    item.line,
                    item.function_name,
                ),
            )
        )
        self._framework = framework

    async def run(
        self,
        request: ModelCallRequest,
        handler: Callable[[ModelCallRequest], Awaitable[ModelCallResponse]],
        *,
        context: ModelLifecycleContext | None = None,
    ) -> ModelCallResponse:
        call_context = context or ModelLifecycleContext(self._framework)
        try:
            current, short = await self._before(call_context, request)
            response = short or await handler(current)
            return await self._after(call_context, response)
        except BaseException as error:
            await self._notify(call_context, error)
            raise

    def run_sync(
        self,
        request: ModelCallRequest,
        handler: Callable[[ModelCallRequest], ModelCallResponse],
        *,
        context: ModelLifecycleContext | None = None,
    ) -> ModelCallResponse:
        call_context = context or ModelLifecycleContext(self._framework)
        try:
            current, short = self._before_sync(call_context, request)
            response = short or handler(current)
            return self._after_sync(call_context, response)
        except BaseException as error:
            self._notify_sync(call_context, error)
            raise

    async def _before(
        self, context: ModelLifecycleContext, request: ModelCallRequest
    ) -> tuple[ModelCallRequest, ModelCallResponse | None]:
        current = request
        for listener in self._phase("before_model"):
            value = await _resolve(listener.callback(context, current))
            current, short = _before_value(listener, current, value)
            if short is not None:
                return current, short
        return current, None

    def _before_sync(
        self, context: ModelLifecycleContext, request: ModelCallRequest
    ) -> tuple[ModelCallRequest, ModelCallResponse | None]:
        current = request
        for listener in self._phase("before_model"):
            value = _sync(listener.callback(context, current), listener)
            current, short = _before_value(listener, current, value)
            if short is not None:
                return current, short
        return current, None

    async def _after(
        self, context: ModelLifecycleContext, response: ModelCallResponse
    ) -> ModelCallResponse:
        current = response
        for listener in self._phase("after_model"):
            value = await _resolve(listener.callback(context, current))
            current, finished = _after_value(listener, current, value)
            if finished:
                break
        return current

    def _after_sync(
        self, context: ModelLifecycleContext, response: ModelCallResponse
    ) -> ModelCallResponse:
        current = response
        for listener in self._phase("after_model"):
            value = _sync(listener.callback(context, current), listener)
            current, finished = _after_value(listener, current, value)
            if finished:
                break
        return current

    async def _notify(
        self, context: ModelLifecycleContext, error: BaseException
    ) -> None:
        for listener in self._phase("on_model_error"):
            try:
                await _resolve(listener.callback(context, error))
            except BaseException:
                continue

    def _notify_sync(
        self, context: ModelLifecycleContext, error: BaseException
    ) -> None:
        for listener in self._phase("on_model_error"):
            try:
                _sync(listener.callback(context, error), listener)
            except BaseException:
                continue

    def _phase(self, name: str) -> tuple[LifecycleListener, ...]:
        return tuple(item for item in self._listeners if item.phase == name)


def portable_model_extension(
    listeners: Sequence[LifecycleListener], *, framework: str, journal: bool = False
) -> Any | None:
    """Create one native adapter only when portable model listeners exist."""

    selected = tuple(
        item
        for item in listeners
        if item.phase in {"before_model", "after_model", "on_model_error"}
    )
    if not selected and not journal:
        return None
    pipeline = ModelLifecyclePipeline(selected, framework=framework)
    from .frameworks.registry import get_framework

    return get_framework(framework).model_lifecycle_extension(pipeline)


def bind_model_extension(extension: Any, *, agent_name: str) -> Any:
    """Bind a portable native adapter to one managed agent when supported."""

    binder = getattr(extension, "_harnest_bind_agent", None)
    return binder(agent_name) if callable(binder) else extension


def _before_value(
    listener: LifecycleListener, current: ModelCallRequest, value: Any
) -> tuple[ModelCallRequest, ModelCallResponse | None]:
    """Validate and normalize one before_model listener return value."""
    # Explicit Finish short-circuits the model call with a ModelCallResponse.
    if isinstance(value, Finish):
        if isinstance(value.result, ModelCallResponse):
            return current, value.result
        raise ModelLifecycleError(
            f"model listener {listener.identity} must finish with ModelCallResponse"
        )
    # Explicit Next either leaves the request untouched or supplies a validated replacement.
    if isinstance(value, Next):
        if value.value is UNCHANGED:
            return current, None
        if isinstance(value.value, ModelCallRequest):
            return _validate_request_update(listener, current, value.value), None
        raise ModelLifecycleError(
            f"model listener {listener.identity} must continue with ModelCallRequest"
        )
    # Existing decorators keep their documented return contract while new
    # lifecycle namespaces can require explicit transitions after migration.
    if value is None:
        return current, None
    if isinstance(value, ModelCallRequest):
        return _validate_request_update(listener, current, value), None
    if isinstance(value, ModelCallResponse):
        return current, value
    raise ModelLifecycleError(
        f"model listener {listener.identity} must return ModelCallRequest, "
        "ModelCallResponse, or None"
    )


def _validate_request_update(
    listener: LifecycleListener,
    current: ModelCallRequest,
    updated: ModelCallRequest,
) -> ModelCallRequest:
    """Enforce monotonic tool narrowing and valid directive/model fields across listeners."""
    # Reject empty string model overrides even if a caller bypassed constructor checks.
    if isinstance(updated.model, str) and not updated.model.strip():
        raise ModelLifecycleError(
            f"model listener {listener.identity} model name must be a non-empty string"
        )
    normalized_tools = _validate_tools_update(listener, current.tools, updated.tools)
    normalized_directives = _validate_directives_update(
        listener, updated.system_directives
    )
    # Preserve the returned request instance when normalization made no structural changes.
    if (
        normalized_tools == updated.tools
        and normalized_directives == updated.system_directives
    ):
        return updated
    return replace(
        updated,
        tools=normalized_tools,
        system_directives=normalized_directives,
    )


def _normalize_tool_names(
    listener: LifecycleListener, updated_tools: Any
) -> tuple[str, ...]:
    """Validate and deduplicate a sequence of non-empty tool names returned by a listener."""
    # Reject raw strings, byte buffers, and non-sequences before iterating tool names.
    if isinstance(updated_tools, (str, bytes, bytearray)) or not isinstance(
        updated_tools, Sequence
    ):
        raise ModelLifecycleError(
            f"model listener {listener.identity} tools must be a sequence of tool names or None"
        )
    validated: list[str] = []
    for name in updated_tools:
        # Reject non-string or blank tool names so adapters never process invalid entries.
        if not isinstance(name, str) or not name.strip():
            raise ModelLifecycleError(
                f"model listener {listener.identity} tools must contain non-empty strings"
            )
        validated.append(name)
    return tuple(dict.fromkeys(validated))


def _validate_tools_update(
    listener: LifecycleListener,
    current_tools: tuple[str, ...] | None,
    updated_tools: Any,
) -> tuple[str, ...] | None:
    """Carry forward legacy tools=None updates and fail closed on unknown or invalid tool names."""
    # Preserve existing tools when a legacy listener constructs ModelCallRequest(model, messages).
    if updated_tools is None:
        return current_tools
    normalized = _normalize_tool_names(listener, updated_tools)
    # Fail closed if a listener tries to introduce an unknown or principal-denied tool.
    if current_tools is not None:
        allowed = frozenset(current_tools)
        unknown = [name for name in normalized if name not in allowed]
        if unknown:
            raise ModelLifecycleError(
                f"model listener {listener.identity} cannot expose unavailable "
                f"tool(s): {', '.join(unknown)}"
            )
    return normalized


def _validate_directives_update(
    listener: LifecycleListener, directives: Any
) -> tuple[str, ...]:
    """Ensure every per-call system directive returned by a listener is a non-empty string."""
    # Reject raw strings, byte buffers, and non-sequences before iterating directives.
    if isinstance(directives, (str, bytes, bytearray)) or not isinstance(
        directives, Sequence
    ):
        raise ModelLifecycleError(
            f"model listener {listener.identity} system_directives must be a sequence of strings"
        )
    validated: list[str] = []
    for item in directives:
        # Reject blank or non-string directives so adapters only emit valid system instructions.
        if not isinstance(item, str) or not item.strip():
            raise ModelLifecycleError(
                f"model listener {listener.identity} system_directives must contain non-empty strings"
            )
        validated.append(item)
    return tuple(validated)


def _after_value(
    listener: LifecycleListener, current: ModelCallResponse, value: Any
) -> tuple[ModelCallResponse, bool]:
    if isinstance(value, Finish):
        if isinstance(value.result, ModelCallResponse):
            return value.result, True
        raise ModelLifecycleError(
            f"model listener {listener.identity} must finish with ModelCallResponse"
        )
    if isinstance(value, Next):
        if value.value is UNCHANGED:
            return current, False
        if isinstance(value.value, ModelCallResponse):
            return value.value, False
        raise ModelLifecycleError(
            f"model listener {listener.identity} must continue with ModelCallResponse"
        )
    if value is None:
        return current, False
    if isinstance(value, ModelCallResponse):
        return value, False
    raise ModelLifecycleError(
        f"model listener {listener.identity} must return ModelCallResponse or None"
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
        f"model listener {listener.identity} is async; use async model execution"
    )


__all__ = [
    "ModelLifecycleError",
    "ModelLifecyclePipeline",
    "current_model_context",
    "model_invocation_scope",
    "portable_model_extension",
    "bind_model_extension",
]

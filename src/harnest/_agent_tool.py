"""Primary agent tool decorator implementation."""

from __future__ import annotations

from collections.abc import Callable
import functools
import inspect
from typing import Any, TypeVar, overload

from ._annotations import set_callable_annotations
from .assets import AssetScope
from .client_tool import current_transient_media
from .stored_media import model_uses_stored, stage_stored_media
from .structured import (
    PydanticModel,
    callable_output_schema,
    validate_output_schema,
    validate_output_value,
)


F = TypeVar("F", bound=Callable[..., Any])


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
    """Mark a typed Python function as a managed Harnest agent tool.

    The decorator preserves the typed signature, validates the description
    and optional output schema, and applies permissions before dispatch.
    Use ``@durable.tool`` for independent replay of an async tool.
    """
    return _register_tool(
        function, replay=False, description=description, output_schema=output_schema,
        journal=journal, permission=permission,
    )


def _register_tool(
    function: F | None = None,
    *,
    replay: bool,
    description: str | None = None,
    output_schema: PydanticModel | None = None,
    journal: bool = True,
    permission: str | None = None,
) -> F | Callable[[F], F]:
    """Apply the shared tool contract before recording replay eligibility."""

    if type(journal) is not bool:
        raise TypeError("tool journal must be a boolean")
    if permission is not None:
        from .agent_principal import validate_permission

        validate_permission(permission)
    configured_schema = validate_output_schema(output_schema, field_name="tool output_schema")

    def decorate(fn: F) -> F:
        _validate_tool_authoring(fn, description)
        if replay and not inspect.iscoroutinefunction(fn):
            raise TypeError("durable tools must be async functions")
        schema = configured_schema or callable_output_schema(fn)
        _validate_stored_tool(fn, schema)
        wrapped = _validated_tool(fn, schema) if schema is not None else fn
        setattr(wrapped, "__harnest_journal__", journal)
        setattr(wrapped, "__harnest_tool__", True)
        setattr(wrapped, "__harnest_durable_tool__", replay)
        if schema is not None:
            setattr(wrapped, "__harnest_output_schema__", schema)
        # Approval may be written above or below @tool. Delaying the wrapper
        # choice until both markers are present keeps both natural orders safe.
        from .agent.approval import wrap_approved_tool
        from .tool_lifecycle import wrap_lifecycle_tool

        # Lifecycle stays outside approval and validation so policy can stop a
        # call while every executed side effect still crosses those boundaries.
        governed = wrap_lifecycle_tool(wrap_approved_tool(wrapped))
        if permission is not None:
            from .agent_principal import attach_required_permissions

            attach_required_permissions(governed, (permission,))
        from ._child_config import register_tool

        register_tool(governed)
        return governed

    return decorate(function) if function is not None else decorate


def _validate_tool_authoring(function: Any, description: str | None) -> None:
    """Apply callable, decorator-exclusivity, and documentation checks."""

    if not callable(function):
        raise TypeError("@tool can only decorate callables")
    if getattr(function, "__harnest_client_input__", False):
        raise TypeError("private client input cannot also be a server tool")
    from .context import registration_for as context_registration_for
    from .lifecycle import registration_for as lifecycle_registration_for

    if context_registration_for(function) is not None:
        raise TypeError("context providers cannot also be tools")
    if lifecycle_registration_for(function) is not None:
        raise TypeError("lifecycle extensions cannot also be tools")
    if description:
        function.__doc__ = description
    if not (function.__doc__ or "").strip():
        name = getattr(function, "__name__", type(function).__name__)
        raise ValueError(f"tool {name!r} needs a docstring or description")


def _validate_stored_tool(function: Any, schema: PydanticModel | None) -> None:
    """Keep synchronous tool call semantics stable for durable media authors."""

    if schema is None or not model_uses_stored(schema):
        return
    if inspect.iscoroutinefunction(function):
        return
    raise TypeError("Stored media requires an async @tool function so asset storage can be awaited")


def _validated_tool(function: F, schema: PydanticModel) -> F:
    """Wrap a tool without changing whether callers await its implementation."""

    if inspect.iscoroutinefunction(function):

        @functools.wraps(function)
        async def async_call(*args: Any, **kwargs: Any) -> Any:
            value = await function(*args, **kwargs)
            validated = validate_output_value(
                schema, value, boundary=f"tool {function.__name__!r} output"
            )
            access = current_transient_media()
            if access is None:
                return validated
            from . import context

            active = context.current()
            validated = await stage_stored_media(
                validated,
                stores=active._asset_stores,
                scope=AssetScope(active.user_id, active.session_id),
            )
            return access.stage(validated)

        wrapped = async_call
    else:

        @functools.wraps(function)
        def sync_call(*args: Any, **kwargs: Any) -> Any:
            value = function(*args, **kwargs)
            validated = validate_output_value(
                schema, value, boundary=f"tool {function.__name__!r} output"
            )
            access = current_transient_media()
            return validated if access is None else access.stage(validated)

        wrapped = sync_call
    # Framework tool builders inspect the return annotation to advertise the
    # same schema that Harnest enforces after execution.
    set_callable_annotations(
        wrapped,
        {
            **getattr(function, "__annotations__", {}),
            "return": schema,
        },
    )
    wrapped.__signature__ = inspect.signature(function).replace(  # type: ignore[attr-defined]
        return_annotation=schema
    )
    return wrapped  # type: ignore[return-value]


__all__ = ["tool"]

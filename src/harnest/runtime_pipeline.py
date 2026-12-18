"""Explicit construction order for framework-neutral runtime capabilities."""

from __future__ import annotations

from typing import TYPE_CHECKING, Any, Sequence

from .application import RuntimeCapabilities
from .runtime_contract import RuntimeDriver
from .lifecycle_runtime import LifecycleRuntimeDriver
from .session import SessionStore

if TYPE_CHECKING:
    from .extension_runtime_manager import ExtensionRuntimeManager


def build_runtime_pipeline(
    driver: RuntimeDriver,
    capabilities: RuntimeCapabilities,
    extensions: Sequence[Any],
    *,
    manage_credential_provider: bool = True,
    extension_manager: ExtensionRuntimeManager | None = None,
    subagent_host: Any | None = None,
    marked_calls: Any = None,
) -> RuntimeDriver:
    """Wrap one backend in the single supported capability ownership order."""

    if not isinstance(capabilities, RuntimeCapabilities):
        raise TypeError("capabilities must be RuntimeCapabilities")
    session_store = _session_context_store(driver, capabilities)
    if extension_manager is not None:
        from .extension_runtime_manager import ExtensionRuntimeManager

        if not isinstance(extension_manager, ExtensionRuntimeManager):
            raise TypeError("extension_manager must be ExtensionRuntimeManager")
    # Every Harnest invocation owns identity and revocation context, even when
    # an agent declares no optional capabilities. Making this wrapper
    # conditional caused plain managed agents and MCP-only agents to observe
    # different context behavior based on unrelated configuration.
    current: RuntimeDriver = LifecycleRuntimeDriver(
        driver,
        extensions,
        context_values=capabilities.context_values,
        output_policy=capabilities.output_policy,
        asset_stores=capabilities.asset_stores,
        custom_stores=capabilities.custom_stores,
        memory_store=capabilities.memory_store,
        skill_registry=capabilities.skill_registry,
        sandbox_registry=capabilities.sandbox_registry,
        session_store=session_store,
        credential_provider=capabilities.credential_provider,
        manage_credential_provider=manage_credential_provider,
        extension_bindings=(
            None
            if extension_manager is None
            else extension_manager.invocation_bindings
        ),
        subagent_host=subagent_host,
        marked_calls=marked_calls,
    )
    if extension_manager is not None:
        from .extension_runtime_driver import ExtensionHostRuntimeDriver

        current = ExtensionHostRuntimeDriver(current, extension_manager)
    # Storage is outermost so extension start contexts see live custom stores and
    # shutdown cannot close them before extensions release their handles.
    return _with_storage(current, capabilities)


async def start_runtime_pipeline(driver: RuntimeDriver) -> None:
    """Eagerly start the explicit final wrapper when a host owns a lifespan."""

    starter = getattr(driver, "start", None)
    if callable(starter):
        await starter()


async def hand_over_runs(driver: RuntimeDriver) -> None:
    """Let other servers continue unfinished runs before this pipeline closes."""

    continuations = getattr(driver, "external_continuations", None)
    owner = getattr(continuations, "run_owner", None)
    if owner is not None:
        await owner.hand_over()


def _with_storage(
    driver: RuntimeDriver, capabilities: RuntimeCapabilities
) -> RuntimeDriver:
    """Install the storage wrapper only when the application owns storage."""

    if not (
        capabilities.session_store is not None
        or capabilities.checkpointer is not None
        or capabilities.asset_store is not None
        or capabilities.asset_stores
        or capabilities.custom_stores
        or capabilities.task_store is not None
        or capabilities.cron_store is not None
        or capabilities.memory_store is not None
        or capabilities.durability_store is not None
    ):
        return driver
    from .runtime_session import StorageRuntimeDriver

    return StorageRuntimeDriver(
        driver,
        storage_registry=capabilities.storage_registry,
        output_policy=capabilities.output_policy,
    )


def _session_context_store(
    driver: RuntimeDriver, capabilities: RuntimeCapabilities
) -> SessionStore | None:
    """Resolve only portable storage that can provide an invocation lease."""

    configured = capabilities.session_store
    if isinstance(configured, SessionStore):
        return configured
    # Host-injected LangGraph storage belongs to the backend, so the explicit
    # property is the only supported way for outer lifecycle hooks to reuse it.
    candidate = getattr(driver, "session_context_store", None)
    return candidate if isinstance(candidate, SessionStore) else None


__all__ = ["build_runtime_pipeline", "hand_over_runs", "start_runtime_pipeline"]

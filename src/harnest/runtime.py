"""Process bootstrap for standalone compiled Harnest artifacts.

The public wire protocol lives once in ``neutral_runtime``. Framework-specific
session and event translation lives in the two runtime driver modules.
"""

from __future__ import annotations

from collections.abc import AsyncIterator, Callable, Iterator, Sequence

import argparse
import asyncio
from contextlib import asynccontextmanager, contextmanager
from dataclasses import dataclass, replace
import importlib.util
from io import StringIO
import json
import os
from pathlib import Path
import signal
import ssl
import stat
import sys
import threading
from types import MappingProxyType
from typing import Annotated, Any, Mapping, get_args, get_origin
import uuid

from ._compile_state import is_compiling
from ._library import (
    LibraryConventionError,
    LibraryImportError,
    activate_authored_library,
    release_authored_library,
)
from .agent_principal import (
    AgentRuntimePrincipal,
    resolve_nested_agent_principal,
    validate_agent_principal_runtime,
)
from .application import CompiledApplication
from .runtime_auth import Authenticator
from .runtime_contract import (
    AgentInfo, InvocationRequest, InvocationResult, NoCustomerFacingOutputError,
    ResponseRequest, RuntimeDriver, RuntimeEvent, SessionConflictError,
    SessionMessage, SessionRecord,
)
from .frameworks.base import (
    FrameworkConventionError,
    RuntimeSessions,
    UnknownFrameworkError,
)
from .frameworks.registry import get_framework
from .session import SessionStore
from .server_config import (
    HTTPServerConfig,
    SERVER_CONFIG_FILENAME,
    ServerConfig,
    ServerConfigError,
    TLSServerConfig,
    load_app_server_config,
    load_server_config,
    validate_max_request_bytes,
)

_MAX_CARD_BYTES = 4 * 1024 * 1024
_COMPILED_MANIFEST_FILENAME = "harnest-manifest.json"
_DIRECT_USER_ID = "_harnest_direct"
_CLIENT_AUTH_TO_SSL: Mapping[str, int] = MappingProxyType(
    {
        "none": ssl.CERT_NONE,
        "optional": ssl.CERT_OPTIONAL,
        "required": ssl.CERT_REQUIRED,
    }
)


@dataclass(frozen=True, slots=True)
class AppRuntime:
    """Typed handle exposing live runtime objects attached to ``app.state.harnest``."""

    application: CompiledApplication
    driver: Any
    base_driver: Any
    root_agent: Any
    session_store: Any
    durability_store: Any
    checkpointer: Any
    storage_registry: Any
    custom_stores: Mapping[str, Any]


class _ActiveUnitsMiddleware:
    """Bind compiled sidecar units to every ASGI request and lifespan scope."""

    def __init__(self, app: Any, *, compiled_units: Any) -> None:
        """Store the wrapped ASGI application and its compiled units."""

        self._app = app
        self._compiled_units = compiled_units

    async def __call__(self, scope: Any, receive: Any, send: Any) -> None:
        """Bind compiled units into ContextVar scope for the duration of the ASGI call."""

        from .units import _bind_active_units

        with _bind_active_units(self._compiled_units):
            await self._app(scope, receive, send)


def _unwrap_base_driver(driver: Any) -> Any:
    """Walk wrapper RuntimeDrivers to return the innermost framework driver."""

    current = driver
    seen: set[int] = set()
    # Guard by object identity so unexpected proxy cycles cannot loop forever.
    while current is not None and id(current) not in seen:
        seen.add(id(current))
        # Check _driver before _inner because delegating wrappers expose _driver directly.
        inner = getattr(current, "_driver", None)
        if inner is None:
            inner = getattr(current, "_inner", None)
        if inner is None:
            return current
        current = inner
    return current


def _resolve_live_session_store(
    application: Any,
    base_driver: Any,
    sessions: RuntimeSessions,
) -> Any:
    """Resolve the active session authority across portable and native backends."""

    # Prefer explicit application or host-injected portable SessionStore instances first.
    if application.session_store is not None:
        return application.session_store
    if sessions.store is not None:
        return sessions.store
    context_store = getattr(base_driver, "session_context_store", None)
    # Fall back to the driver's portable context store, then native framework session service.
    if context_store is not None:
        return context_store
    if sessions.framework_service is not None:
        return sessions.framework_service
    return getattr(getattr(base_driver, "_runner", None), "session_service", None)


def _build_app_runtime(
    application: CompiledApplication,
    driver: Any,
    sessions: RuntimeSessions,
) -> AppRuntime:
    """Assemble the immutable AppRuntime handle attached to ``app.state.harnest``."""

    base_driver = _unwrap_base_driver(driver)
    framework_root = getattr(application.framework_app, "root_agent", None)
    # Prefer the framework App's live root_agent when present; otherwise use the compiled target.
    root_agent = framework_root if framework_root is not None else application.target
    return AppRuntime(
        application=application,
        driver=driver,
        base_driver=base_driver,
        root_agent=root_agent,
        session_store=_resolve_live_session_store(application, base_driver, sessions),
        durability_store=application.durability_store,
        checkpointer=application.checkpointer,
        storage_registry=application.storage_registry,
        custom_stores=MappingProxyType(dict(application.custom_stores)),
    )


class AgentRuntimeError(RuntimeError):
    """A compiled artifact cannot be loaded or served safely."""


class AgentExecutionTimeout(RuntimeError):
    """An invocation exceeded its configured deadline."""


def _apply_observability_defaults(framework: str) -> None:
    """Apply the privacy-safe telemetry defaults the selected framework declares."""

    for name, value in get_framework(framework).observability_defaults().items():
        os.environ.setdefault(name, value)


def _config_may_declare_evaluation(project: Path) -> bool:
    """Return True only when evaluation selection or config.yaml may define evals."""

    # Already-loaded evaluation components or CLI env selection must stay active.
    if "harnest._eval_components" in sys.modules or os.environ.get("HARNEST_EVAL_SELECTION"):
        return True
    config = project / "config.yaml"
    # Symlinks or unreadable files fall through so evaluation config fails closed.
    if config.is_symlink():
        return True
    if not config.is_file():
        return False
    try:
        return "evaluation" in config.read_text(encoding="utf-8", errors="ignore")
    except OSError:
        return True


@contextmanager
def _optional_evaluation_scope(
    project: Path, source: str | None = None
) -> Iterator[Any | None]:
    """Enter evaluation_scope lazily only when evaluation config or flags are active."""

    if not _config_may_declare_evaluation(project):
        yield None
        return
    from ._eval_components import evaluation_scope

    with evaluation_scope(project, source) as components:  # type: ignore[arg-type]
        yield components


def _maybe_with_skill_learning(driver: Any, application: Any) -> Any:
    """Wrap the driver with skill learning only when learning is configured."""

    # Skip importing _learning_runtime (and skills/tracing) when learning is unset.
    if getattr(application, "skill_learning", None) is None:
        return driver
    from ._learning_runtime import with_skill_learning

    return with_skill_learning(driver, application)


def load_compiled_application(artifact: str | Path) -> Any:
    """Bind the artifact configuration before importing any authored namespace."""

    directory = Path(artifact).resolve()
    if directory.is_symlink() or not directory.is_dir():
        raise AgentRuntimeError(f"compiled artifact directory is invalid: {directory}")
    entrypoint = directory / "agent.py"
    if entrypoint.is_symlink() or not entrypoint.is_file():
        raise AgentRuntimeError(f"compiled artifact is missing agent.py: {directory}")
    source_root = directory / "source"
    with _optional_evaluation_scope(source_root):
        try:
            library_acquired = activate_authored_library(source_root)
        except (LibraryConventionError, LibraryImportError) as exc:
            raise AgentRuntimeError(f"invalid authored Python namespace: {exc}") from exc
        try:
            return _import_compiled_application(entrypoint)
        except Exception:
            if library_acquired:
                release_authored_library(source_root)
            raise


def _import_compiled_application(entrypoint: Path) -> Any:
    """Import an artifact entrypoint after its authored namespace is ready."""

    module_name = f"_harnest_compiled_agent_{uuid.uuid4().hex}"
    spec = importlib.util.spec_from_file_location(module_name, entrypoint)
    if spec is None or spec.loader is None:
        raise AgentRuntimeError(f"cannot load compiled agent from {entrypoint}")
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    try:
        spec.loader.exec_module(module)
    except Exception as exc:
        raise AgentRuntimeError(
            f"failed to load compiled agent: {type(exc).__name__}: {exc}"
        ) from exc
    finally:
        sys.modules.pop(spec.name, None)

    from .application import CompiledApplication

    application = getattr(module, "application", None)
    if not isinstance(application, CompiledApplication):
        raise AgentRuntimeError(
            "compiled agent.py must export a CompiledApplication named application"
        )
    return application


def load_framework_app(artifact: str | Path) -> Any:
    """Load the framework-specific application object from a compiled artifact."""

    application = load_compiled_application(artifact)
    _apply_observability_defaults(application.framework)
    if application.framework_app is None:
        _release_application_extensions(application)
        release_authored_library(Path(artifact).resolve() / "source")
        raise AgentRuntimeError("compiled application does not expose a framework-specific application")
    return application.framework_app


def load_compiled_agent(artifact: str | Path) -> Any:
    """Load the selected framework's managed or advanced target."""

    return load_compiled_application(artifact).target


def load_agent_card(artifact: str | Path) -> dict[str, Any]:
    """Load the compiled YAML or JSON Agent Card."""

    path = Path(artifact).resolve() / "source" / "agent-card.yaml"
    if path.is_symlink() or not path.is_file():
        raise AgentRuntimeError(f"compiled artifact is missing agent-card.yaml: {path}")
    try:
        if path.stat().st_size > _MAX_CARD_BYTES:
            raise AgentRuntimeError("agent card exceeds the 4 MiB limit")
        contents = path.read_text(encoding="utf-8")
    except (OSError, UnicodeDecodeError) as exc:
        raise AgentRuntimeError(f"unable to read agent card: {exc}") from exc
    try:
        import yaml

        value = yaml.safe_load(contents)
    except ImportError:
        try:
            value = json.loads(contents)
        except ValueError as exc:
            raise AgentRuntimeError(
                "PyYAML is required to serve a YAML agent card"
            ) from exc
    except Exception as exc:
        raise AgentRuntimeError(f"invalid agent card YAML: {exc}") from exc
    if not isinstance(value, dict):
        raise AgentRuntimeError("agent card must contain a JSON object")
    return value


def _runtime_driver(
    application: Any,
    *,
    card: Mapping[str, Any] | None = None,
    extra_endpoints: Mapping[str, str] | None = None,
    sessions: RuntimeSessions | None = None,
    manage_credential_provider: bool = True,
    enable_cron: bool = True,
) -> Any:
    """Select a backend once and retain schedule ownership at the host boundary."""

    continuations = _external_continuation_runtime(application)
    extension_manager = _extension_runtime_manager(
        application, continuation_runtime=continuations
    )
    try:
        adapter = get_framework(application.framework)
    except UnknownFrameworkError as exc:
        raise AgentRuntimeError(f"unsupported framework: {application.framework}") from exc
    driver = adapter.create_runtime_driver(
        application,
        card=card,
        extra_endpoints=extra_endpoints,
        sessions=sessions if sessions is not None else RuntimeSessions(),
        extension_manager=extension_manager,
    )
    driver = _maybe_with_dynamic_plugins(driver, application)
    pipeline = _wrap_runtime_driver(
        application,
        driver,
        manage_credential_provider=manage_credential_provider,
        extension_manager=extension_manager,
    )
    if _run_ownership_enabled(application):
        from .runtime_run_ownership import RunOwnershipRuntimeDriver

        # Inside the continuation and task wrappers, so invocations they start
        # also hold run leases; outside storage, which must start first.
        pipeline = RunOwnershipRuntimeDriver(pipeline, application)
        if continuations is not None:
            continuations.run_owner = pipeline
    if continuations is not None:
        from .external_continuation_driver import ExternalContinuationRuntimeDriver

        pipeline = ExternalContinuationRuntimeDriver(pipeline, continuations)
    if application.tasks:
        from .runtime_task import TaskRuntimeDriver

        pipeline = TaskRuntimeDriver(
            pipeline,
            _task_runtime_manager(
                application,
                extension_manager=extension_manager,
                continuation_runtime=continuations,
                enable_cron=enable_cron,
            ),
        )
    if continuations is not None:
        # Bind the final wrapper so callback-driven resumes receive the same
        # context, extension, storage, and task capabilities as user invocations.
        continuations.bind_driver(pipeline)
    return _bind_marked_calls(application, pipeline)


def _maybe_with_dynamic_plugins(driver: Any, application: Any) -> Any:
    """Wrap DynamicAgentPluginRuntimeDriver only on managed roots with portable sessions."""

    # Dynamic session plugins persist snapshots in Harnest's portable
    # SessionStore, so backends without a session_context_store need no wrapper.
    if (
        application.mode != "managed"
        or application.kind != "agent"
        or getattr(driver, "session_context_store", None) is None
    ):
        return driver
    from .dynamic_agent_plugins import DynamicAgentPluginRuntimeDriver

    return DynamicAgentPluginRuntimeDriver(driver, application)


def _run_ownership_enabled(application: Any) -> bool:
    """Only load durability run ownership when both checkpointer and durability store exist."""

    registry = getattr(application, "storage_registry", None)
    return (
        getattr(application, "checkpointer", None) is not None
        and getattr(registry, "durability", None) is not None
    )


def _bind_marked_calls(application: Any, pipeline: Any) -> Any:
    """Expose local signal and inspection endpoints without a run owner."""
    scoped = getattr(application, "_marked_calls", None)
    if scoped is not None:
        pipeline._marked_calls = scoped
    return pipeline


def _task_runtime_manager(application: Any, **options: Any) -> Any:
    """Share the compiler-selected queue between task and schedule workers."""

    from .runtime_task_store import ProviderTaskRuntimeManager

    # The inner storage lifecycle owns the shared provider. The task wrapper
    # only owns workers, which must stop before that lifecycle closes pools.
    return ProviderTaskRuntimeManager(application, manage_storage=False, **options)


def _extension_runtime_manager(
    application: Any, *, continuation_runtime: Any | None = None
) -> Any | None:
    """Adopt the compiler's extension activation for one runtime pipeline."""

    if not application.extensions:
        return None
    from .extension_runtime_manager import ExtensionRuntimeManager

    return ExtensionRuntimeManager(
        application.extensions,
        framework=application.framework,
        root_agent_name=application.name,
        custom_stores=application.runtime_capabilities.custom_stores,
        continuation_runtime=continuation_runtime,
        # The compiled application transfers one namespace acquisition to the
        # process runtime; closing this manager consumes exactly that ownership.
        release_namespaces_on_close=True,
    )


def _external_continuation_runtime(application: Any) -> Any | None:
    """Attach durable response recovery whenever Harnest owns checkpoints."""

    extension_declared = any(
        "context.continuations" in item.descriptor.capabilities
        for item in application.extensions
    )
    store = application.runtime_capabilities.checkpointer
    # Skip importing checkpoint contracts when neither checkpoints nor continuations exist.
    if store is None and not extension_declared:
        return None
    from .checkpoint import HarnestStore

    if isinstance(store, HarnestStore):
        from .external_continuation import ExternalContinuationRuntime

        return ExternalContinuationRuntime(store, application_id=application.name)
    if extension_declared:
        # Native framework persistence cannot atomically own Harnest's portable
        # waiting state, so advanced mode fails closed for this capability.
        raise AgentRuntimeError(
            "extensions declaring context.continuations require a "
            "HarnestStore checkpoint provider and a durable.Agent or durable.Graph entrypoint"
        )
    return None


def _a2a_task_store(application: Any) -> Any | None:
    """Use the application checkpointer for A2A snapshots when it supports them."""

    from .checkpoint import A2ATaskPersistence

    persistence = application.runtime_capabilities.checkpointer
    if not isinstance(persistence, A2ATaskPersistence):
        return None
    from .runtime_a2a_store import HarnestA2ATaskStore

    # The adapter adds protocol serialization only; lifecycle and connections
    # remain owned by the already-registered Harnest storage resource.
    return HarnestA2ATaskStore(
        persistence,
        application_id=application.name,
    )


def _wrap_runtime_driver(
    application: Any,
    driver: Any,
    *,
    manage_credential_provider: bool = True,
    extension_manager: Any | None = None,
) -> Any:
    """Delegate all capability wrapper ordering to the runtime pipeline."""

    from .runtime_pipeline import build_runtime_pipeline

    return build_runtime_pipeline(
        driver,
        application.runtime_capabilities,
        application.lifecycle_extensions,
        manage_credential_provider=manage_credential_provider,
        extension_manager=extension_manager,
        subagent_host=_subagent_host(application),
        marked_calls=getattr(application, "_marked_calls", None),
    )


def _subagent_host(application: Any) -> Any | None:
    """Offer runtime SubAgents to managed applications; advanced mode has none yet."""

    if application.mode != "managed":
        return None
    from ._subagent import SubAgentHost

    return SubAgentHost(application)


def _direct_result(result: Any) -> dict[str, Any]:
    calls, responses = [], []
    for event in result.events:
        if event.get("type") == "tool_call":
            calls.append(
                {
                    "id": event.get("id"),
                    "name": event.get("name"),
                    "args": event.get("arguments"),
                }
            )
        elif event.get("type") == "tool_result":
            responses.append(
                {
                    "id": event.get("id", event.get("callId")),
                    "name": event.get("name"),
                    "response": event.get("result", event.get("output")),
                }
            )
    return {
        "text": result.text,
        "toolCalls": calls,
        "toolResponses": responses,
        "result": result.result,
    }


async def run_agent_message(
    artifact: str | Path,
    message: str,
    *,
    request_timeout: float = 300,
    agent_principal: AgentRuntimePrincipal | None = None,
) -> dict[str, Any]:
    """Run one request through the same driver used by the HTTP server."""

    if not isinstance(message, str) or not message.strip():
        raise ValueError("message must be a non-empty string")
    if request_timeout <= 0:
        raise ValueError("request timeout must be greater than zero")
    application = load_compiled_application(artifact)
    try:
        return await _run_agent_message(
            artifact,
            application,
            message,
            request_timeout=request_timeout,
            agent_principal=resolve_nested_agent_principal(agent_principal),
        )
    finally:
        release_authored_library(Path(artifact).resolve() / "source")


async def _run_agent_message(
    artifact: str | Path,
    application: Any,
    message: str,
    *,
    request_timeout: float,
    agent_principal: AgentRuntimePrincipal | None,
) -> dict[str, Any]:
    """Run direct execution while the caller owns the library lifecycle."""

    _apply_observability_defaults(application.framework)

    from .runtime_contract import InvocationRequest, require_customer_facing_output
    from .telemetry import configure_observability

    driver = None
    telemetry = None
    try:
        telemetry = configure_observability(
            application.name,
            framework=application.framework,
            exporter_factories=application.telemetry_exporters,
        )
        try:
            card = load_agent_card(artifact)
        except AgentRuntimeError:
            # Direct execution does not expose discovery metadata over HTTP.
            card = {}
        # A one-shot invocation may execute tasks, but it must never compete
        # with a long-lived server for periodic schedule ownership.
        driver = _maybe_with_skill_learning(
            _runtime_driver(application, card=card, enable_cron=False), application
        )
        validate_agent_principal_runtime(agent_principal, driver.info)
        session_id = uuid.uuid4().hex
        await driver.create_session(
            session_id=session_id, user_id=_DIRECT_USER_ID, state={}
        )
        request = InvocationRequest(
            input=message,
            user_id=_DIRECT_USER_ID,
            session_id=session_id,
            invocation_id=f"direct_{uuid.uuid4().hex}",
            metadata={},
            state_delta={},
            agent_principal=agent_principal,
            transport="direct",
        )
        from .logging import get_logger
        from .tracing import span

        logger = get_logger(f"runtime.{application.framework}")
        with span(
            "harnest.agent.invoke",
            **{
                "harnest.agent.name": application.name,
                "harnest.framework": application.framework,
                "harnest.mode": application.mode,
                "harnest.transport": "direct",
                "harnest.streaming": False,
            },
        ):
            logger.info("agent.invocation.started", agent_name=application.name)
            try:
                result = await asyncio.wait_for(
                    driver.invoke(request), timeout=request_timeout
                )
                require_customer_facing_output(result.text, result.result)
            except asyncio.TimeoutError as exc:
                logger.error("agent.invocation.timeout", agent_name=application.name)
                raise AgentExecutionTimeout(
                    "agent execution exceeded its deadline"
                ) from exc
            except Exception:
                logger.exception("agent.invocation.failed", agent_name=application.name)
                raise
            logger.info("agent.invocation.completed", agent_name=application.name)
        return _direct_result(result)
    finally:
        if driver is None:
            # No runtime manager exists to adopt the compiler acquisition.
            _release_application_extensions(application)
        else:
            await driver.close()
        if telemetry is not None:
            telemetry.force_flush()


def _has_stored_marker(metadata: Sequence[Any], stored_type: type[Any] | None) -> bool:
    """Return True when annotation metadata contains a ``Stored`` policy marker."""

    return stored_type is not None and any(
        isinstance(item, stored_type) for item in metadata
    )


def _schema_contains_media(
    annotation: Any,
    media_bases: tuple[type[Any], ...],
    stored_type: type[Any] | None,
    seen: set[int],
) -> bool:
    """Recursively detect media, asset reference, or Stored annotations on a schema."""

    if annotation is None or id(annotation) in seen:
        return False
    seen.add(id(annotation))
    if isinstance(annotation, type):
        return (bool(media_bases) and issubclass(annotation, media_bases)) or (
            _model_fields_contain_media(annotation, media_bases, stored_type, seen)
        )
    origin = get_origin(annotation)
    args = get_args(annotation)
    if origin is Annotated:
        return _has_stored_marker(args[1:], stored_type) or _schema_contains_media(
            args[0], media_bases, stored_type, seen
        )
    return any(
        _schema_contains_media(arg, media_bases, stored_type, seen) for arg in args
    )


def _model_fields_contain_media(
    model_cls: type[Any],
    media_bases: tuple[type[Any], ...],
    stored_type: type[Any] | None,
    seen: set[int],
) -> bool:
    """Inspect Pydantic model fields and their metadata for media or Stored markers."""

    fields = getattr(model_cls, "model_fields", None)
    if not isinstance(fields, Mapping):
        return False
    for field_info in fields.values():
        metadata = getattr(field_info, "metadata", ())
        if _has_stored_marker(metadata, stored_type):
            return True
        if _schema_contains_media(
            getattr(field_info, "annotation", None), media_bases, stored_type, seen
        ):
            return True
    return False


def _application_uses_media(application: Any) -> bool:
    """Report whether an application's schemas reference media, file, or stored asset types."""

    input_schema = getattr(application, "input_schema", None)
    output_schema = getattr(application, "output_schema", None)
    # Text-only agents without schemas never resolve uploaded or staged media fields.
    if input_schema is None and output_schema is None:
        return False
    # Media/Stored annotations cannot appear unless their defining module was already imported.
    content_mod = sys.modules.get("harnest.content")
    assets_mod = sys.modules.get("harnest.assets")
    if content_mod is None and assets_mod is None:
        return False
    media_bases = tuple(
        cls
        for cls in (
            getattr(content_mod, "_MediaContent", None),
            getattr(content_mod, "_AssetContent", None),
        )
        if isinstance(cls, type)
    )
    stored_type = getattr(assets_mod, "Stored", None)
    return _schema_contains_media(
        input_schema, media_bases, stored_type, set()
    ) or _schema_contains_media(output_schema, media_bases, stored_type, set())


def _application_with_asset_store(application: Any) -> Any:
    """Install the fixed-ceiling development store when none was authored."""

    if application.asset_store is not None:
        return application
    from .assets import MemoryAssetStore

    default = MemoryAssetStore()
    stores = dict(getattr(application, "asset_stores", {}))
    stores["default"] = default
    return replace(application, asset_store=default, asset_stores=stores)


@dataclass(frozen=True, slots=True)
class _ResolvedAppSettings:
    """Validated in-process server policy merged from server.yaml and explicit overrides."""

    bind_host: str
    request_timeout: float
    max_concurrency: int
    max_request_bytes: int
    playground_enabled: bool
    openapi_enabled: bool
    live_enabled: bool
    agui_enabled: bool
    a2a_enabled: bool
    framework_server: bool
    agent_principal_required: bool


def _pick_setting(override: Any, default: Any) -> Any:
    """Apply an explicit non-None override or inherit the compiled server.yaml value."""

    # None signals an omitted keyword argument rather than an explicit falsey value.
    if override is not None:
        return override
    return default


def _require_bool_setting(value: Any, name: str) -> bool:
    """Reject non-boolean flags so truthy strings cannot accidentally open transports."""

    # Guard on exact bool type to avoid accepting string values like "false".
    if not isinstance(value, bool):
        raise TypeError(f"{name} must be boolean")
    return value


def _resolve_app_settings(
    artifact: str | Path,
    *,
    bind_host: str | None,
    request_timeout: float | None,
    max_concurrency: int | None,
    max_request_bytes: int | None,
    playground_enabled: bool | None,
    openapi_enabled: bool | None,
    live_enabled: bool | None,
    agui_enabled: bool | None,
    a2a_enabled: bool | None,
    framework_server: bool | None,
    agent_principal_required: bool | None,
) -> _ResolvedAppSettings:
    """Merge compiled server.yaml policy with explicit create_fastapi_app overrides."""

    overrides = {
        "http.host": bind_host,
        "http.requestTimeoutSeconds": request_timeout,
        "http.maxConcurrentRequests": max_concurrency,
        "limits.maxRequestBytes": max_request_bytes,
        "playground.enabled": playground_enabled,
        "openapi": openapi_enabled,
        "live": live_enabled,
        "agui": agui_enabled,
        "a2a": a2a_enabled,
        "frameworkServer": framework_server,
        "agentPrincipal": agent_principal_required,
    }
    explicit = frozenset(name for name, value in overrides.items() if value is not None)
    server = load_app_server_config(
        Path(artifact) / SERVER_CONFIG_FILENAME,
        explicit_fields=explicit,
    )
    return _validate_app_settings(
        bind_host=_pick_setting(bind_host, server.http.host),
        request_timeout=_pick_setting(
            request_timeout, server.http.request_timeout_seconds
        ),
        max_concurrency=_pick_setting(
            max_concurrency, server.http.max_concurrent_requests
        ),
        max_request_bytes=_pick_setting(
            max_request_bytes, server.limits.max_request_bytes
        ),
        playground_enabled=_pick_setting(
            playground_enabled, server.playground.enabled
        ),
        openapi_enabled=_pick_setting(openapi_enabled, server.openapi),
        live_enabled=_pick_setting(live_enabled, server.live),
        agui_enabled=_pick_setting(agui_enabled, server.agui),
        a2a_enabled=_pick_setting(a2a_enabled, server.a2a),
        framework_server=_pick_setting(framework_server, server.framework_server),
        agent_principal_required=_pick_setting(
            agent_principal_required, server.agent_principal == "required"
        ),
    )


def _playground_assets_available() -> bool:
    """Import playground asset detection lazily only when Playground is requested."""

    from .playground import playground_available

    return playground_available()


def _validate_app_settings(
    *,
    bind_host: str,
    request_timeout: float,
    max_concurrency: int,
    max_request_bytes: int,
    playground_enabled: bool,
    openapi_enabled: bool,
    live_enabled: bool,
    agui_enabled: bool,
    a2a_enabled: bool,
    framework_server: bool,
    agent_principal_required: bool,
) -> _ResolvedAppSettings:
    """Enforce exact value and type bounds before loading authored application code."""

    # Preserve strict numeric bounds for timeouts and concurrency limits.
    if request_timeout <= 0:
        raise ValueError("request timeout must be greater than zero")
    if max_concurrency < 1:
        raise ValueError("max concurrency must be at least one")
    validated_bytes = validate_max_request_bytes(max_request_bytes)
    # A transport opt-in must never rely on the truthiness of a string.
    validated_live = _require_bool_setting(live_enabled, "live_enabled")
    validated_agui = _require_bool_setting(agui_enabled, "agui_enabled")
    validated_a2a = _require_bool_setting(a2a_enabled, "a2a_enabled")
    validated_framework_server = _require_bool_setting(
        framework_server, "framework_server"
    )
    validated_playground = _require_bool_setting(
        playground_enabled, "playground_enabled"
    )
    validated_openapi = _require_bool_setting(openapi_enabled, "openapi_enabled")
    validated_principal = _require_bool_setting(
        agent_principal_required, "agent_principal_required"
    )

    return _ResolvedAppSettings(
        bind_host=bind_host,
        request_timeout=request_timeout,
        max_concurrency=max_concurrency,
        max_request_bytes=validated_bytes,
        # Avoid importing playground modules when Playground is disabled.
        playground_enabled=validated_playground and _playground_assets_available(),
        openapi_enabled=validated_openapi,
        live_enabled=validated_live,
        agui_enabled=validated_agui,
        a2a_enabled=validated_a2a,
        framework_server=validated_framework_server,
        agent_principal_required=validated_principal,
    )


def create_fastapi_app(
    artifact: str | Path,
    *,
    bind_host: str | None = None,
    request_timeout: float | None = None,
    max_concurrency: int | None = None,
    max_request_bytes: int | None = None,
    playground_enabled: bool | None = None,
    openapi_enabled: bool | None = None,
    live_enabled: bool | None = None,
    agui_enabled: bool | None = None,
    a2a_enabled: bool | None = None,
    framework_server: bool | None = None,
    agent_principal_required: bool | None = None,
    session_store: SessionStore | None = None,
    framework_session_storage: Any | None = None,
    authenticator: Authenticator | None = None,
) -> Any:
    """Bind the selected components while loading the graph and constructing its server."""

    settings = _resolve_app_settings(
        artifact,
        bind_host=bind_host,
        request_timeout=request_timeout,
        max_concurrency=max_concurrency,
        max_request_bytes=max_request_bytes,
        playground_enabled=playground_enabled,
        openapi_enabled=openapi_enabled,
        live_enabled=live_enabled,
        agui_enabled=agui_enabled,
        a2a_enabled=a2a_enabled,
        framework_server=framework_server,
        agent_principal_required=agent_principal_required,
    )
    with _optional_evaluation_scope(Path(artifact) / "source", "online") as components:
        application = load_compiled_application(artifact)
        # Only attach a default MemoryAssetStore to the application when schemas
        # declare media or Stored fields so stateless text agents stay free of
        # StorageRuntimeDriver while HTTP asset routes remain lazy on demand.
        if application.asset_store is None and _application_uses_media(application):
            application = _application_with_asset_store(application)
        try:
            app = _build_fastapi_app(
                artifact,
                application=application,
                bind_host=settings.bind_host,
                request_timeout=settings.request_timeout,
                max_concurrency=settings.max_concurrency,
                max_request_bytes=settings.max_request_bytes,
                playground_enabled=settings.playground_enabled,
                openapi_enabled=settings.openapi_enabled,
                live_enabled=settings.live_enabled,
                agui_enabled=settings.agui_enabled,
                a2a_enabled=settings.a2a_enabled,
                framework_server=settings.framework_server,
                agent_principal_required=settings.agent_principal_required,
                session_store=session_store,
                framework_session_storage=framework_session_storage,
                authenticator=authenticator,
            )
            # Only install evaluation capture middleware when judges are configured.
            if components is not None and components.judges:
                from ._eval_components import EvaluationMiddleware

                app.add_middleware(EvaluationMiddleware, components=components)
            return app
        except Exception:
            _release_application_extensions(application)
            release_authored_library(Path(artifact).resolve() / "source")
            raise


def _build_fastapi_app(
    artifact: str | Path,
    *,
    application: Any,
    bind_host: str,
    request_timeout: float,
    max_concurrency: int,
    max_request_bytes: int,
    playground_enabled: bool,
    openapi_enabled: bool,
    live_enabled: bool,
    agui_enabled: bool,
    a2a_enabled: bool,
    framework_server: bool = False,
    agent_principal_required: bool = False,
    session_store: SessionStore | None = None,
    framework_session_storage: Any | None = None,
    authenticator: Authenticator | None = None,
) -> Any:
    """Apply the same transport and discovery choices to neutral and native backends."""

    _validate_session_storage_choice(
        application, framework_session_storage, session_store
    )
    card = load_agent_card(artifact)
    _apply_observability_defaults(application.framework)
    authenticator = _resolve_lifecycle_authenticator(
        application.lifecycle_extensions, authenticator
    )

    from .telemetry import (
        configure_observability,
        instrument_fastapi,
    )

    adapter = get_framework(application.framework)
    sessions = _host_sessions(
        adapter, artifact, application, framework_session_storage, session_store
    )
    # Harnest's modular neutral server is the default for every framework and mode;
    # framework-native HTTP servers are opt-in via server.frameworkServer / framework_server=True.
    if framework_server:
        if not adapter.exposes_framework_server(application):
            raise AgentRuntimeError(
                f"{application.framework} ({application.mode} mode) does not expose a native framework server"
            )
        app, telemetry = adapter.build_framework_server(
            artifact,
            application=application,
            bind_host=bind_host,
            card=card,
            sessions=sessions,
            request_timeout=request_timeout,
            max_concurrency=max_concurrency,
            max_request_bytes=max_request_bytes,
            playground_enabled=playground_enabled,
            openapi_enabled=openapi_enabled,
            live_enabled=live_enabled,
            agui_enabled=agui_enabled,
            a2a_enabled=a2a_enabled,
            agent_principal_required=agent_principal_required,
            authenticator=authenticator,
            telemetry_exporter_factories=application.telemetry_exporters,
        )
        outer_driver = getattr(getattr(app, "state", None), "_harnest_driver", None)
    else:
        from .neutral_runtime import create_neutral_app

        telemetry = configure_observability(
            application.name,
            framework=application.framework,
            exporter_factories=application.telemetry_exporters,
        )
        driver = _runtime_driver(application, card=card, sessions=sessions)
        eval_service = None
        mcp_service = None
        connectors_service = None
        studio_service = None
        if playground_enabled:
            from .playground_connectors import PlaygroundConnectorsService
            from .playground_eval import PlaygroundEvalService
            from .playground_mcp import PlaygroundMCPService
            from .playground_studio import PlaygroundStudioService

            mcp_service = PlaygroundMCPService(
                Path(artifact) / "source", application.framework
            )
            connectors_service = PlaygroundConnectorsService()
            eval_service = PlaygroundEvalService(
                artifact,
                application,
                driver,
            )
            studio_service = PlaygroundStudioService(
                Path(artifact) / "source",
                mode=application.mode,
                framework=application.framework,
            )

        # The eval service above keeps the raw driver so eval runs are never
        # captured as production traffic.
        from .runtime_event_log import response_events_for

        outer_driver = _maybe_with_skill_learning(driver, application)
        app = create_neutral_app(
            outer_driver,
            request_timeout=request_timeout,
            max_concurrency=max_concurrency,
            max_request_bytes=max_request_bytes,
            asset_store=application.asset_store,
            asset_stores=application.asset_stores,
            http_routes=application.http_routes,
            lifecycle_extensions=application.lifecycle_extensions,
            custom_stores=application.custom_stores,
            playground_enabled=playground_enabled,
            openapi_enabled=openapi_enabled,
            live_enabled=live_enabled,
            agui_enabled=agui_enabled,
            a2a_enabled=a2a_enabled,
            agent_principal_required=agent_principal_required,
            playground_eval_service=eval_service,
            playground_mcp_service=mcp_service,
            playground_connectors_service=connectors_service,
            playground_studio_service=studio_service,
            authenticator=authenticator,
            # Avoid importing the A2A task store adapter unless A2A is enabled.
            a2a_task_store=_a2a_task_store(application) if a2a_enabled else None,
            response_events=response_events_for(application),
        )
    _attach_app_runtime(app, application, outer_driver, sessions)
    instrument_fastapi(app, telemetry)
    _attach_library_lifecycle(app, Path(artifact).resolve() / "source")
    return app


def _attach_app_runtime(
    app: Any,
    application: CompiledApplication,
    driver: Any,
    sessions: RuntimeSessions,
) -> None:
    """Attach the typed AppRuntime handle and compiled-unit ASGI context to the app."""

    app.state.harnest = _build_app_runtime(application, driver, sessions)
    # Bind compiled units on every ASGI scope so hooks inside HTTP routes reuse live runners.
    if getattr(application, "compiled_units", None) is not None:
        app.add_middleware(
            _ActiveUnitsMiddleware, compiled_units=application.compiled_units
        )


def _host_sessions(
    adapter: Any,
    artifact: str | Path,
    application: Any,
    framework_storage: Any | None,
    store: SessionStore | None,
) -> RuntimeSessions:
    """Let the framework choose one session authority before its server is built."""

    try:
        return adapter.host_sessions(
            artifact, application, framework_storage=framework_storage, store=store
        )
    except FrameworkConventionError as exc:
        raise AgentRuntimeError(str(exc)) from exc


def _validate_session_storage_choice(
    application: Any,
    framework_storage: Any | None,
    store: SessionStore | None,
) -> None:
    """Reject host storage injection when the compiled agent owns that boundary."""

    if application.session_store is not None and (
        framework_storage is not None or store is not None
    ):
        raise AgentRuntimeError(
            "@lifecycle.storage.sessions cannot be combined with injected session storage"
        )


def _attach_driver_lifecycle(
    app: Any, driver: Any, *, startup_driver: Any | None = None, online: Any | None = None
) -> None:
    """Run the final pipeline inside ADK's active custom lifespan."""

    # Record the outermost framework server driver so _build_fastapi_app populates AppRuntime.
    if hasattr(app, "state"):
        app.state._harnest_driver = driver
    original_lifespan = app.router.lifespan_context

    @asynccontextmanager
    async def lifespan(application: Any) -> AsyncIterator[None]:
        """Own pipeline startup and cleanup around the framework lifespan."""

        from .runtime_pipeline import start_runtime_pipeline

        try:
            selected = driver if startup_driver is None else startup_driver
            await start_runtime_pipeline(selected)
            if online:
                online.start()
            async with original_lifespan(application):
                try:
                    # Import feedback worker orchestration only when feedback hooks are active.
                    if getattr(application.state, "feedback_hooks", None) is not None:
                        from .feedback_hooks import feedback_workers

                        async with feedback_workers(application):
                            yield
                    else:
                        yield
                finally:
                    # FastAPI skips shutdown handlers when a custom lifespan
                    # owns the app, so cleanup must occur before it exits.
                    await driver.close()
        except BaseException:
            # Startup failures before ``yield`` still transfer no live runtime
            # to FastAPI; idempotent close must reclaim partial acquisitions.
            await driver.close()
            raise

    app.router.lifespan_context = lifespan


def _resolve_lifecycle_authenticator(
    listeners: Any, authenticator: Authenticator | None
) -> Authenticator | None:
    from .lifecycle_runtime import lifecycle_authenticator

    discovered = lifecycle_authenticator(listeners)
    if discovered is not None and authenticator is not None:
        raise AgentRuntimeError(
            "auth lifecycle listeners cannot be combined with an injected authenticator"
        )
    return discovered or authenticator


def _attach_library_lifecycle(app: Any, source_root: Path) -> None:
    """Keep lazy imports valid through shutdown, including custom lifespans."""

    original_lifespan = app.router.lifespan_context

    @asynccontextmanager
    async def lifespan(application: Any) -> AsyncIterator[None]:
        """Retain authored modules until application shutdown completes."""

        try:
            async with original_lifespan(application):
                yield
        finally:
            release_authored_library(source_root)

    # Wrapping the active lifespan works for neutral and native ADK apps;
    # shutdown event handlers are skipped by frameworks with custom lifespans.
    app.router.lifespan_context = lifespan


def _release_application_extensions(application: Any) -> None:
    """Release an unadopted compiler acquisition without exposing namespaces."""

    from .extensions import release_extensions

    extensions = tuple(getattr(application, "extensions", ()))
    release_extensions(tuple(item.descriptor for item in extensions))


def _runtime_parser() -> argparse.ArgumentParser:
    """Build the generated launcher's explicit run/serve command surface."""

    parser = argparse.ArgumentParser(prog="harnest-agent")
    parser.add_argument("--artifact", type=Path, required=True, help=argparse.SUPPRESS)
    commands = parser.add_subparsers(dest="command", required=True)
    serve = commands.add_parser("serve", help="serve the compiled agent over HTTP")
    from ._eval_components import add_selection_flags

    add_selection_flags(serve, test=False)
    serve.add_argument("--host", default=None)
    serve.add_argument("--port", type=int, default=None)
    serve.add_argument("--request-timeout", type=float, default=None)
    serve.add_argument("--max-concurrency", type=int, default=None)
    serve.add_argument("--authoring-root", type=Path, default=None, help=argparse.SUPPRESS)
    serve.add_argument("--playground-assets", type=Path, default=None, help=argparse.SUPPRESS)
    serve.add_argument(
        "--playground",
        action=argparse.BooleanOptionalAction,
        default=None,
        help="enable or disable the local Playground UI (overrides server.yaml)",
    )
    serve.add_argument(
        "--allow-remote",
        action="store_true",
        default=None,
        help="allow a non-loopback bind; this server has no built-in authentication",
    )
    serve.add_argument(
        "--watch-stdin",
        action="store_true",
        default=False,
        help="terminate the server when stdin reaches EOF",
    )
    serve.add_argument(
        "--ssl-certfile",
        type=str,
        default=None,
        help="path to PEM-encoded server TLS certificate file",
    )
    serve.add_argument(
        "--ssl-keyfile",
        type=str,
        default=None,
        help="path to PEM-encoded server TLS private key file",
    )
    serve.add_argument(
        "--ssl-ca-certs",
        type=str,
        default=None,
        help="path to PEM CA certificate bundle for client verification",
    )
    serve.add_argument(
        "--ssl-client-auth",
        choices=("none", "optional", "required"),
        default=None,
        help="client certificate verification mode when TLS is enabled",
    )
    run = commands.add_parser("run", help="invoke the compiled agent in this process")
    run.add_argument("message", nargs="?", help="message to invoke (otherwise read stdin)")
    run.add_argument("--session", default=None)
    run.add_argument("--output", choices=("text", "json", "ndjson"), default="text")
    return parser


def _require_regular_tls_file(path_value: str, label: str) -> None:
    """Verify one resolved TLS file exists as a regular non-symlink file."""

    path = Path(path_value)
    try:
        info = path.lstat()
    except OSError as exc:
        raise ServerConfigError(f"{label} cannot be read: {path}") from exc
    # Fail closed on symlinks, directories, and special files to avoid credential redirection.
    if not stat.S_ISREG(info.st_mode):
        raise ServerConfigError(f"{label} must be a regular non-symlink file: {path}")


def _validate_tls_files(tls: TLSServerConfig) -> None:
    """Validate on-disk TLS certificate, key, and optional CA bundle files before serving."""

    # Skip filesystem checks when TLS serving is disabled.
    if not tls.enabled:
        return
    if tls.cert_file is not None:
        _require_regular_tls_file(tls.cert_file, "tls.certFile")
    if tls.key_file is not None:
        _require_regular_tls_file(tls.key_file, "tls.keyFile")
    if tls.ca_certs is not None:
        _require_regular_tls_file(tls.ca_certs, "tls.caCerts")


def _uvicorn_ssl_kwargs(tls: TLSServerConfig) -> dict[str, Any]:
    """Build uvicorn TLS keyword arguments only when server TLS is active."""

    # Omit ssl_* kwargs for plain HTTP so non-TLS callers and mocks stay clean.
    if not tls.enabled:
        return {}
    return {
        "ssl_certfile": tls.cert_file,
        "ssl_keyfile": tls.key_file,
        "ssl_ca_certs": tls.ca_certs,
        "ssl_cert_reqs": _CLIENT_AUTH_TO_SSL[tls.client_auth],
    }


def _watch_stdin_enabled(args: Any) -> bool:
    """Report whether CLI flags or HARNEST_WATCH_STDIN enabled parent-EOF shutdown."""

    # Accept the same environment values as the Go launcher (watchStdinEnv), so
    # one setting works however the server is started.
    configured = os.environ.get("HARNEST_WATCH_STDIN", "").strip().lower()
    return bool(getattr(args, "watch_stdin", False)) or configured in {"1", "true"}


def _default_stdin_eof_handler() -> None:
    """Request graceful server shutdown when stdin reaches EOF."""

    # Signal SIGTERM so uvicorn runs application shutdown lifespans cleanly.
    os.kill(os.getpid(), signal.SIGTERM)


def _start_stdin_watchdog(
    on_eof: Callable[[], None] | None = None,
) -> threading.Thread:
    """Start a daemon thread that invokes ``on_eof`` once stdin closes."""

    callback = _default_stdin_eof_handler if on_eof is None else on_eof
    # Capture stdin on the caller thread so patched test streams stay deterministic.
    stream = getattr(sys.stdin, "buffer", sys.stdin)

    def _monitor() -> None:
        """Drain stdin in bounded chunks until EOF or closure, then trigger callback."""

        if stream is not None:
            try:
                while stream.read(4096):
                    pass
            except (OSError, ValueError):
                # Closed descriptors or broken pipes indicate the parent process exited.
                pass
        callback()

    thread = threading.Thread(
        target=_monitor,
        name="harnest-stdin-watchdog",
        daemon=True,
    )
    thread.start()
    return thread


def _load_configured_server(args: Any) -> tuple[Any, ServerConfig]:
    """Resolve full server policy, validate TLS material, and construct the app."""

    server = load_server_config(args.artifact / SERVER_CONFIG_FILENAME)
    server = server.with_overrides(
        host=args.host,
        port=args.port,
        request_timeout_seconds=args.request_timeout,
        max_concurrent_requests=args.max_concurrency,
        allow_remote=args.allow_remote,
        tls_cert_file=getattr(args, "ssl_certfile", None),
        tls_key_file=getattr(args, "ssl_keyfile", None),
        tls_ca_certs=getattr(args, "ssl_ca_certs", None),
        tls_client_auth=getattr(args, "ssl_client_auth", None),
    )
    http = server.http
    if not http.allow_remote and http.host not in {"127.0.0.1", "::1", "localhost"}:
        raise ServerConfigError(
            "non-loopback binds require http.allowRemote: true in server.yaml"
        )
    _validate_tls_files(server.tls)
    application = _create_server_app(args, server)
    return application, server


def _load_server(args: Any) -> tuple[Any, HTTPServerConfig]:
    """Resolve server defaults and transport opt-ins before constructing the app."""

    application, server = _load_configured_server(args)
    return application, server.http


def _create_server_app(args: Any, server: Any) -> Any:
    """Capture CLI workspace capabilities only for the local Playground."""

    directory = getattr(args, "playground_assets", None)
    playground_override = getattr(args, "playground", None)
    # Skip importing playground modules on production launches without CLI assets.
    if directory is None:
        return _create_configured_app(
            args.artifact,
            server,
            False,
            playground_override=playground_override,
        )
    from .playground import playground_assets
    from .playground_authoring import authoring_workspace

    root = getattr(args, "authoring_root", None)
    eval_root = _local_eval_root(directory, server.http)
    with playground_assets(directory), authoring_workspace(root, eval_root=eval_root):
        return _create_configured_app(
            args.artifact,
            server,
            True,
            playground_override=playground_override,
        )


def _local_eval_root(directory: Path | None, http: HTTPServerConfig) -> Path | None:
    """Keep deployed launchers and remote-enabled servers outside workspace capture."""

    if directory is None or http.allow_remote or http.host not in {"localhost", "127.0.0.1", "::1"}:
        return None
    value = os.environ.get("HARNEST_PLAYGROUND_EVAL_ROOT")
    return Path(value) if value else None


def _create_configured_app(
    artifact: Path,
    server: Any,
    development: bool,
    *,
    playground_override: bool | None = None,
) -> Any:
    """Apply the compiled HTTP policy without making UI a production dependency."""

    from .server_concurrency import install_concurrency_limit

    del development
    http = server.http
    # Explicit CLI --playground/--no-playground overrides server.yaml; compiled
    # production artifacts default server.playground.enabled to False while
    # local `harnest serve` passes --playground unless the project set it.
    playground_enabled = (
        playground_override
        if playground_override is not None
        else server.playground.enabled
    )
    app = create_fastapi_app(
        artifact,
        bind_host=http.host,
        request_timeout=http.request_timeout_seconds,
        max_concurrency=http.max_concurrent_requests,
        max_request_bytes=server.limits.max_request_bytes,
        playground_enabled=playground_enabled,
        openapi_enabled=server.openapi,
        live_enabled=server.live,
        agui_enabled=server.agui,
        a2a_enabled=server.a2a,
        framework_server=server.framework_server,
        agent_principal_required=server.agent_principal == "required",
    )
    # The cap lives in the app rather than uvicorn so it counts in-flight
    # requests on both neutral and native ADK routes, not idle connections.
    install_concurrency_limit(
        app,
        http.max_concurrent_requests,
        playground_enabled=playground_enabled and _playground_assets_available(),
    )
    return app


def _serve_command(args: Any) -> int:
    """Serve a compiled artifact after validating its network exposure policy."""

    try:
        from ._eval_components import command_selection

        with command_selection(args):
            app, server = _load_configured_server(args)
        import uvicorn
    except (
        AgentRuntimeError,
        ImportError,
        OSError,
        ServerConfigError,
        TypeError,
        ValueError,
    ) as exc:
        print(f"harnest-agent: {exc}", file=sys.stderr)
        return 2
    http = server.http
    from .runtime_openapi import announce_openapi

    # Advertise https:// only when TLS certificate material is active on the listener.
    scheme = "https" if server.tls.enabled else "http"
    announce_openapi(app, host=http.host, port=http.port, scheme=scheme)
    # Start parent-EOF watchdog only after config validation succeeds so errors exit cleanly.
    if _watch_stdin_enabled(args):
        _start_stdin_watchdog()
    uvicorn.run(
        app,
        host=http.host,
        port=http.port,
        log_level="info",
        # http.maxConcurrentRequests is enforced in-app by
        # ConcurrencyLimitMiddleware; uvicorn's limit_concurrency counted idle
        # keep-alive connections and rejected parallel Playground asset loads.
        timeout_keep_alive=10,
        # Dynamic session and asset paths contain opaque private identifiers;
        # Harnest's structured telemetry remains the privacy-safe request signal.
        access_log=False,
        **_uvicorn_ssl_kwargs(server.tls),
    )
    return 0


def _read_local_message(stream: Any) -> str:
    """Read a bounded prompt from stdin so it never appears in process arguments."""

    value = stream.read(_MAX_CARD_BYTES + 1)
    if len(value.encode("utf-8")) > _MAX_CARD_BYTES:
        raise ValueError("local invocation input exceeds the 4 MiB limit")
    if not value.strip():
        raise ValueError("local invocation requires a non-empty message on stdin")
    return value


def _compiled_cli_enabled(artifact: str | Path) -> bool:
    """Read the immutable CLI opt-in before importing any authored code."""

    path = Path(artifact).resolve() / _COMPILED_MANIFEST_FILENAME
    manifest = _read_compiled_manifest(path)
    return _manifest_cli_enabled(manifest)


def _read_compiled_manifest(path: Path) -> dict[str, Any]:
    """Decode one bounded, unambiguous compiled manifest object."""

    if path.is_symlink() or not path.is_file():
        raise AgentRuntimeError(f"compiled artifact is missing {path.name}: {path}")
    try:
        if path.stat().st_size > _MAX_CARD_BYTES:
            raise AgentRuntimeError("compiled manifest exceeds the 4 MiB limit")
        manifest = json.loads(
            path.read_text(encoding="utf-8"),
            object_pairs_hook=_reject_duplicate_manifest_keys,
        )
    except AgentRuntimeError:
        raise
    except (OSError, UnicodeDecodeError, ValueError) as exc:
        raise AgentRuntimeError(f"invalid compiled manifest: {exc}") from exc
    if not isinstance(manifest, dict):
        raise AgentRuntimeError("compiled manifest must contain a JSON object")
    return manifest


def _manifest_cli_enabled(manifest: dict[str, Any]) -> bool:
    """Resolve the strict compiled CLI policy from the current manifest."""

    interfaces = manifest.get("interfaces")
    if not isinstance(interfaces, dict) or set(interfaces) != {"cli"}:
        raise AgentRuntimeError("compiled manifest interfaces must contain only cli")
    enabled = interfaces["cli"]
    if not isinstance(enabled, bool):
        raise AgentRuntimeError("compiled manifest interfaces.cli must be a boolean")
    return enabled


def _reject_duplicate_manifest_keys(pairs: list[tuple[str, Any]]) -> dict[str, Any]:
    """Reject ambiguous policy keys before using a compiled manifest."""

    value: dict[str, Any] = {}
    for key, item in pairs:
        if key in value:
            raise ValueError(f"duplicate JSON key {key!r}")
        value[key] = item
    return value


async def _run_local_artifact(args: Any, message: str) -> None:
    """Run one CLI turn while owning the compiled library and driver lifetimes."""

    application = load_compiled_application(args.artifact)
    try:
        await _run_local_application(application, args, message)
    finally:
        release_authored_library(args.artifact.resolve() / "source")


async def _run_local_application(application: Any, args: Any, message: str) -> None:
    """Execute the shared local adapter with scheduling disabled for one-shot use."""

    from ._context_agent import LocalAgentRuntime
    from .runtime_cli import run_local_cli
    from .telemetry import configure_observability

    _apply_observability_defaults(application.framework)
    driver = None
    telemetry = configure_observability(
        application.name,
        framework=application.framework,
        exporter_factories=application.telemetry_exporters,
    )
    try:
        try:
            card = load_agent_card(args.artifact)
        except AgentRuntimeError:
            card = {}
        driver = _runtime_driver(application, card=card, enable_cron=False)
        runtime = LocalAgentRuntime(
            driver,
            user_id=_DIRECT_USER_ID,
            transport="cli",
            trigger="user",
        )
        await run_local_cli(
            runtime,
            message,
            session_id=args.session,
            output=args.output,
            stdout=sys.stdout,
            stderr=sys.stderr,
        )
    finally:
        if driver is None:
            _release_application_extensions(application)
        else:
            await driver.close()
        telemetry.force_flush()


def _connection_hint(error: Exception) -> str:
    """Suggest endpoint checks for connection failures without printing provider payloads."""

    from .model_transport import endpoint_origin, is_connection_error

    # Inspect both direct and wrapped connection failures across ADK and LangGraph.
    if not is_connection_error(error):
        return ""
    origin = endpoint_origin(os.getenv("OPENAI_BASE_URL"))
    location = f" ({origin})" if origin else ""
    return f". Check that the configured model server is running and reachable at OPENAI_BASE_URL{location}."


def _run_command(args: Any) -> int:
    """Invoke one message, retaining safe task diagnostics and shell cancellation."""

    from .runtime_task import TaskRuntimeError

    try:
        if not _compiled_cli_enabled(args.artifact):
            raise AgentRuntimeError(
                "CLI invocation is disabled; set spec.interfaces.cli: true "
                "before compiling the agent"
            )
        # A positional message must not block on stdin; both forms share size validation.
        positional = getattr(args, "message", None)
        source = StringIO(positional) if positional is not None else sys.stdin
        message = _read_local_message(source)
        asyncio.run(_run_local_artifact(args, message))
    except KeyboardInterrupt:
        return 130
    except TaskRuntimeError as exc:
        # Task boundaries already sanitize provider failures; hiding their text
        # loses actionable storage and worker diagnostics without adding privacy.
        print(f"harnest-agent: {exc}", file=sys.stderr)
        return 1
    except (AgentRuntimeError, ImportError, OSError, TypeError, ValueError) as exc:
        print(f"harnest-agent: {exc}", file=sys.stderr)
        return 2
    except Exception as exc:
        # Provider exceptions can contain request content. The structured runtime
        # log retains the exception type while terminal output stays payload-free.
        print(
            f"harnest-agent: local invocation failed with {type(exc).__name__}{_connection_hint(exc)}",
            file=sys.stderr,
        )
        return 1
    return 0


def main(argv: list[str] | None = None) -> int:
    """Dispatch one explicit generated-artifact command."""

    args = _runtime_parser().parse_args(argv)
    if args.command == "run":
        return _run_command(args)
    return _serve_command(args)


# Keep the authored runtime contract narrower than this process-bootstrap module.
# Generated artifacts may call ``main`` directly, but it is not a library API.
__all__ = [
    "AgentExecutionTimeout",
    "AgentInfo",
    "AgentRuntimeError",
    "AppRuntime",
    "InvocationRequest",
    "InvocationResult",
    "NoCustomerFacingOutputError",
    "ResponseRequest",
    "RuntimeDriver",
    "RuntimeEvent",
    "SessionConflictError",
    "SessionMessage",
    "SessionRecord",
    "create_fastapi_app",
    "is_compiling",
    "load_agent_card",
    "load_compiled_agent",
    "load_framework_app",
    "load_compiled_application",
    "run_agent_message",
]


if __name__ == "__main__":
    raise SystemExit(main())

"""Modular HTTP router and FastAPI application assembly for the neutral runtime."""

from __future__ import annotations

import asyncio
from collections.abc import AsyncIterator, Mapping, Sequence
from contextlib import asynccontextmanager
from dataclasses import dataclass
from typing import TYPE_CHECKING, Any

from ..response_status import InMemoryResponseStatusStore
from ..runtime_auth import Authenticator
from ..runtime_contract import RuntimeDriver, response_request_model
from ..runtime_invocation import InvocationCoordinator
from ..runtime_openapi import API_DESCRIPTION
from ..server_config import validate_max_request_bytes
from .context import (
    MAX_REQUEST_BYTES,
    HttpContext,
    PlaygroundMountConfig,
)
from .middleware import install_http_middleware
from .registry import ModuleRegistry
from .routes_meta import MetaRoutes
from .routes_responses import ResponsesRoutes
from .routes_sessions import SessionsRoutes

if TYPE_CHECKING:
    from ..agent.approval import InMemoryApprovalStore
    from ..assets import AssetStore
    from ..client_tool import InMemoryClientToolStore


def _require_bool(value: Any, name: str) -> bool:
    """Reject non-boolean flags so truthy strings cannot accidentally open surfaces."""

    if not isinstance(value, bool):
        raise TypeError(f"{name} must be boolean")
    return value


def _require_optional_bool(value: Any, name: str) -> bool | None:
    """Accept None or an exact boolean for auto-detected capability flags."""

    if value is None:
        return None
    return _require_bool(value, name)


def _validate_router_options(
    *,
    request_timeout: float,
    max_concurrency: int,
    max_request_bytes: int,
    live_enabled: bool,
    agui_enabled: bool,
    a2a_enabled: bool,
    assets_enabled: bool,
    continuations_enabled: bool,
    durability_enabled: bool | None,
    playground_enabled: bool,
    agent_principal_required: bool,
) -> int:
    """Validate router bounds and boolean transport flags before building state."""

    _require_bool(live_enabled, "live_enabled")
    _require_bool(agui_enabled, "agui_enabled")
    _require_bool(a2a_enabled, "a2a_enabled")
    _require_bool(assets_enabled, "assets_enabled")
    _require_bool(continuations_enabled, "continuations_enabled")
    _require_optional_bool(durability_enabled, "durability_enabled")
    _require_bool(playground_enabled, "playground_enabled")
    _require_bool(agent_principal_required, "agent_principal_required")
    if request_timeout <= 0:
        raise ValueError("request timeout must be greater than zero")
    if max_concurrency < 1:
        raise ValueError("max concurrency must be at least one")
    return validate_max_request_bytes(max_request_bytes)


def _mount_optional_modules(
    router: Any, ctx: HttpContext, registry: ModuleRegistry
) -> None:
    """Import and mount only the optional route modules active for this context."""

    # Each optional module is imported strictly behind its enablement guard so
    # disabled transports and review surfaces never enter sys.modules.
    if ctx.assets_enabled:
        from .routes_assets import AssetsRoutes

        registry.register(AssetsRoutes(), router, ctx)
    if ctx.continuations_enabled:
        from .routes_continuations import ContinuationsRoutes

        registry.register(ContinuationsRoutes(), router, ctx)
    if ctx.durability_enabled:
        from .routes_durability import DurabilityRoutes

        registry.register(DurabilityRoutes(), router, ctx)
    if ctx.live_enabled:
        from .routes_live import LiveRoutes

        registry.register(LiveRoutes(), router, ctx)
    if ctx.a2a_enabled:
        from .routes_a2a import A2ARoutes

        registry.register(A2ARoutes(), router, ctx)
    if ctx.agui_enabled:
        from .routes_agui import AGUIRoutes

        registry.register(AGUIRoutes(), router, ctx)
    _mount_extension_modules(router, ctx, registry)


def _mount_extension_modules(
    router: Any, ctx: HttpContext, registry: ModuleRegistry
) -> None:
    """Import and mount optional review, custom-route, and Playground modules."""

    if ctx.feedback is not None:
        from .routes_feedback import FeedbackRoutes

        registry.register(FeedbackRoutes(), router, ctx)
    if ctx.online is not None and ctx.online.stores:
        from .routes_online_eval import OnlineEvalRoutes

        registry.register(OnlineEvalRoutes(), router, ctx)
    if ctx.http_routes:
        from .routes_custom import CustomRoutes

        registry.register(CustomRoutes(), router, ctx)
    if ctx.playground_enabled and ctx.playground_config is not None:
        from .routes_playground import PlaygroundRoutes

        registry.register(PlaygroundRoutes(), router, ctx)


def _wrap_content_driver(
    raw_driver: RuntimeDriver,
    asset_store: AssetStore | None,
    asset_stores: Mapping[str, AssetStore] | None,
) -> tuple[RuntimeDriver, AssetStore | None, Mapping[str, AssetStore] | None]:
    """Wrap ContentRuntimeDriver only when the agent declares a structured output schema."""

    # Text-only agents without output_schema never run output content validation or staging.
    if raw_driver.info.output_schema is None:
        return raw_driver, asset_store, asset_stores
    if asset_store is None:
        from ..assets import MemoryAssetStore

        resolved_assets: AssetStore = MemoryAssetStore()
    else:
        resolved_assets = asset_store
    stores = dict(asset_stores or {})
    stores.setdefault("default", resolved_assets)
    from ..runtime_content import ContentRuntimeDriver

    return (
        ContentRuntimeDriver(raw_driver, resolved_assets, stores),
        resolved_assets,
        stores,
    )


def create_neutral_router(
    driver: RuntimeDriver,
    *,
    request_timeout: float = 300,
    max_concurrency: int = 8,
    max_request_bytes: int = MAX_REQUEST_BYTES,
    live_enabled: bool = False,
    agui_enabled: bool = False,
    a2a_enabled: bool = False,
    assets_enabled: bool = True,
    continuations_enabled: bool = True,
    durability_enabled: bool | None = None,
    playground_enabled: bool = False,
    playground_config: PlaygroundMountConfig | None = None,
    agent_principal_required: bool = False,
    approval_store: InMemoryApprovalStore | None = None,
    client_tool_store: InMemoryClientToolStore | None = None,
    asset_store: AssetStore | None = None,
    asset_stores: Mapping[str, AssetStore] | None = None,
    a2a_task_store: Any | None = None,
    http_routes: Sequence[Any] = (),
    lifecycle_extensions: Sequence[Any] = (),
    response_events: Any | None = None,
    feedback: Any | None = None,
    online: Any | None = None,
) -> Any:
    """Assemble core routes and lazily mount enabled optional HTTP modules."""

    validated_bytes = _validate_router_options(
        request_timeout=request_timeout,
        max_concurrency=max_concurrency,
        max_request_bytes=max_request_bytes,
        live_enabled=live_enabled,
        agui_enabled=agui_enabled,
        a2a_enabled=a2a_enabled,
        assets_enabled=assets_enabled,
        continuations_enabled=continuations_enabled,
        durability_enabled=durability_enabled,
        playground_enabled=playground_enabled,
        agent_principal_required=agent_principal_required,
    )
    from ..http_agent_principal import builtin_principal_policy

    principal_policy = builtin_principal_policy(
        lifecycle_extensions, required=agent_principal_required
    )
    try:
        from fastapi import APIRouter
    except ImportError as exc:  # pragma: no cover - runtime dependency
        raise RuntimeError("The neutral runtime requires FastAPI") from exc

    raw_driver = driver
    semaphore = asyncio.Semaphore(max_concurrency)
    external_continuations = getattr(raw_driver, "external_continuations", None)
    # Auto-detect durability only when the driver exposes durable checkpoints or marked calls.
    effective_durability = (
        durability_enabled
        if durability_enabled is not None
        else (
            external_continuations is not None
            or getattr(raw_driver, "_marked_calls", None) is not None
        )
    )
    wrapped_driver, resolved_assets, resolved_stores = _wrap_content_driver(
        raw_driver, asset_store, asset_stores
    )
    request_model = response_request_model(wrapped_driver.info.input_schema)
    coordinator = InvocationCoordinator(
        driver=wrapped_driver,
        approvals=approval_store,
        client_tools=client_tool_store,
        assets=resolved_assets,
        asset_stores=resolved_stores,
        semaphore=semaphore,
        request_timeout=request_timeout,
        max_request_bytes=validated_bytes,
        external_continuations=external_continuations,
        response_events=response_events,
        principal_policy=principal_policy,
        response_statuses=InMemoryResponseStatusStore(feedback=feedback, online=online),
    )
    registry = ModuleRegistry()
    ctx = HttpContext(
        coordinator=coordinator,
        driver=wrapped_driver,
        raw_driver=raw_driver,
        response_request_model=request_model,
        semaphore=semaphore,
        request_timeout=request_timeout,
        max_request_bytes=validated_bytes,
        external_continuations=external_continuations,
        response_events=response_events,
        feedback=feedback,
        online=online,
        a2a_task_store=a2a_task_store,
        http_routes=tuple(http_routes),
        principal_policy=principal_policy,
        agent_principal_required=agent_principal_required,
        live_enabled=live_enabled,
        agui_enabled=agui_enabled,
        a2a_enabled=a2a_enabled,
        assets_enabled=assets_enabled,
        continuations_enabled=continuations_enabled,
        durability_enabled=effective_durability,
        playground_enabled=playground_enabled,
        registry=registry,
        playground_config=playground_config,
    )
    router = APIRouter()
    # Core kernel routes are always mounted before optional modules.
    registry.register(MetaRoutes(), router, ctx)
    registry.register(SessionsRoutes(), router, ctx)
    registry.register(ResponsesRoutes(), router, ctx)
    _mount_optional_modules(router, ctx, registry)
    return router


def _resolve_production_driver(
    driver: RuntimeDriver,
    lifecycle_extensions: Sequence[Any],
    custom_stores: Mapping[str, Any],
) -> tuple[RuntimeDriver, Any | None]:
    """Attach online evaluation capture only when an eval_online listener exists."""

    # Skip importing _eval_components completely when no online policies are registered.
    if not any(
        getattr(item, "phase", None) == "eval_online" for item in lifecycle_extensions
    ):
        return driver, None
    from .._eval_components import production_driver

    return production_driver(driver, lifecycle_extensions, custom_stores)


def _resolve_feedback(
    app: Any,
    agent_id: str,
    lifecycle_extensions: Sequence[Any],
    custom_stores: Mapping[str, Any],
    authenticator: Authenticator | None,
    playground_enabled: bool,
) -> Any | None:
    """Configure feedback only when a feedback listener or Playground is active."""

    # Feedback cannot activate without either a configure hook or local Playground UI.
    has_hook = any(
        getattr(item, "phase", None) == "feedback_configure"
        for item in lifecycle_extensions
    )
    if not has_hook and not playground_enabled:
        return None
    from ..feedback_runtime import configure_feedback

    return configure_feedback(
        app,
        agent_id,
        lifecycle_extensions,
        custom_stores,
        authenticator,
        playground_enabled,
    )


@dataclass(frozen=True, slots=True)
class NeutralAppBuilder:
    """Assemble a FastAPI application with lazy optional modules and shared middleware."""

    driver: RuntimeDriver
    request_timeout: float = 300
    max_concurrency: int = 8
    max_request_bytes: int = MAX_REQUEST_BYTES
    playground_enabled: bool = False
    openapi_enabled: bool = True
    live_enabled: bool = False
    agui_enabled: bool = False
    a2a_enabled: bool = False
    assets_enabled: bool = True
    continuations_enabled: bool = True
    durability_enabled: bool | None = None
    agent_principal_required: bool = False
    authenticator: Authenticator | None = None
    approval_store: InMemoryApprovalStore | None = None
    client_tool_store: InMemoryClientToolStore | None = None
    asset_store: AssetStore | None = None
    asset_stores: Mapping[str, AssetStore] | None = None
    a2a_task_store: Any | None = None
    response_events: Any | None = None
    http_routes: Sequence[Any] = ()
    lifecycle_extensions: Sequence[Any] = ()
    custom_stores: Mapping[str, Any] | None = None
    playground_eval_service: Any | None = None
    playground_mcp_service: Any | None = None
    playground_studio_service: Any | None = None
    playground_connectors_service: Any | None = None

    def build(self) -> Any:
        """Construct the FastAPI app, lifespan, mounted modules, and ASGI middleware."""

        _require_bool(self.playground_enabled, "playground_enabled")
        _require_bool(self.openapi_enabled, "openapi_enabled")
        active_playground = self._resolve_playground_active()
        try:
            from fastapi import FastAPI
        except ImportError as exc:  # pragma: no cover - runtime dependency
            raise RuntimeError("The neutral runtime requires FastAPI") from exc

        stores = self.custom_stores or {}
        # Keep offline runners and background work on the raw application driver.
        runtime_driver, online = _resolve_production_driver(
            self.driver, self.lifecycle_extensions, stores
        )
        playground_config: PlaygroundMountConfig | None = None
        if active_playground:
            from .routes_playground import wrap_playground_driver

            runtime_driver, trace_store = wrap_playground_driver(runtime_driver)
            playground_config = PlaygroundMountConfig(
                trace_store=trace_store,
                eval_service=self.playground_eval_service,
                openapi_enabled=self.openapi_enabled,
                mcp_service=self.playground_mcp_service,
                studio_service=self.playground_studio_service,
                connectors_service=self.playground_connectors_service,
                work_driver=self.driver,
            )

        @asynccontextmanager
        async def lifespan(_app: Any) -> AsyncIterator[None]:
            """Eagerly start and close the fully wrapped application runtime."""

            from ..runtime_pipeline import hand_over_runs, start_runtime_pipeline

            try:
                # Host startup surfaces configuration failures before the process
                # accepts traffic, while direct invocation retains safe lazy start.
                await start_runtime_pipeline(self.driver)
                if online is not None:
                    online.start()
                if getattr(_app.state, "feedback_hooks", None) is not None:
                    from ..feedback_hooks import feedback_workers

                    async with feedback_workers(_app):
                        yield
                else:
                    yield
            finally:
                # Runs without a client may still be working. Hand them over while every
                # layer is open, so closing one cannot make them fail.
                await hand_over_runs(self.driver)
                await runtime_driver.close()

        app = FastAPI(
            title=f"Harnest: {runtime_driver.info.name}",
            description=API_DESCRIPTION,
            openapi_tags=[
                {
                    "name": "Responses",
                    "description": (
                        "Start here: send a message, then reuse its session ID "
                        "or poll pending work."
                    ),
                }
            ],
            lifespan=lifespan,
        )
        feedback = _resolve_feedback(
            app,
            self.driver.info.id,
            self.lifecycle_extensions,
            stores,
            self.authenticator,
            active_playground,
        )
        router = create_neutral_router(
            runtime_driver,
            request_timeout=self.request_timeout,
            max_concurrency=self.max_concurrency,
            max_request_bytes=self.max_request_bytes,
            live_enabled=self.live_enabled,
            agui_enabled=self.agui_enabled,
            a2a_enabled=self.a2a_enabled,
            assets_enabled=self.assets_enabled,
            continuations_enabled=self.continuations_enabled,
            durability_enabled=self.durability_enabled,
            playground_enabled=active_playground,
            playground_config=playground_config,
            agent_principal_required=self.agent_principal_required,
            approval_store=self.approval_store,
            client_tool_store=self.client_tool_store,
            asset_store=self.asset_store,
            asset_stores=self.asset_stores,
            a2a_task_store=self.a2a_task_store,
            response_events=self.response_events,
            http_routes=self.http_routes,
            lifecycle_extensions=self.lifecycle_extensions,
            online=online,
            feedback=feedback,
        )
        app.include_router(router)
        install_http_middleware(
            app,
            max_request_bytes=self.max_request_bytes,
            live_enabled=self.live_enabled,
            lifecycle_extensions=self.lifecycle_extensions,
            authenticator=self.authenticator,
            openapi_enabled=self.openapi_enabled,
        )
        return app

    def _resolve_playground_active(self) -> bool:
        """Import Playground asset discovery only when Playground was opted in."""

        if not self.playground_enabled:
            return False
        from .routes_playground import resolve_playground_enabled

        return resolve_playground_enabled(True)


def create_neutral_app(
    driver: RuntimeDriver,
    *,
    request_timeout: float = 300,
    max_concurrency: int = 8,
    max_request_bytes: int = MAX_REQUEST_BYTES,
    playground_enabled: bool = False,
    openapi_enabled: bool = True,
    live_enabled: bool = False,
    agui_enabled: bool = False,
    a2a_enabled: bool = False,
    assets_enabled: bool = True,
    continuations_enabled: bool = True,
    durability_enabled: bool | None = None,
    agent_principal_required: bool = False,
    authenticator: Authenticator | None = None,
    approval_store: InMemoryApprovalStore | None = None,
    client_tool_store: InMemoryClientToolStore | None = None,
    asset_store: AssetStore | None = None,
    asset_stores: Mapping[str, AssetStore] | None = None,
    a2a_task_store: Any | None = None,
    response_events: Any | None = None,
    http_routes: Sequence[Any] = (),
    lifecycle_extensions: Sequence[Any] = (),
    custom_stores: Mapping[str, Any] | None = None,
    playground_eval_service: Any | None = None,
    playground_mcp_service: Any | None = None,
    playground_studio_service: Any | None = None,
    playground_connectors_service: Any | None = None,
) -> Any:
    """Build a framework-neutral FastAPI app with explicit opt-in transports."""

    return NeutralAppBuilder(
        driver=driver,
        request_timeout=request_timeout,
        max_concurrency=max_concurrency,
        max_request_bytes=max_request_bytes,
        playground_enabled=playground_enabled,
        openapi_enabled=openapi_enabled,
        live_enabled=live_enabled,
        agui_enabled=agui_enabled,
        a2a_enabled=a2a_enabled,
        assets_enabled=assets_enabled,
        continuations_enabled=continuations_enabled,
        durability_enabled=durability_enabled,
        agent_principal_required=agent_principal_required,
        authenticator=authenticator,
        approval_store=approval_store,
        client_tool_store=client_tool_store,
        asset_store=asset_store,
        asset_stores=asset_stores,
        a2a_task_store=a2a_task_store,
        response_events=response_events,
        http_routes=http_routes,
        lifecycle_extensions=lifecycle_extensions,
        custom_stores=custom_stores,
        playground_eval_service=playground_eval_service,
        playground_mcp_service=playground_mcp_service,
        playground_studio_service=playground_studio_service,
        playground_connectors_service=playground_connectors_service,
    ).build()

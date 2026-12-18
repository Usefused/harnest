"""Serve advanced ADK applications through ADK's own FastAPI server."""

from __future__ import annotations

from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
import inspect
import os
from pathlib import Path
import shutil
import tempfile
from typing import Any, Mapping

from ... import runtime as _runtime
from ...runtime import AgentRuntimeError
from ...runtime_auth import Authenticator
from ..base import RuntimeSessions


def _create_adk_fastapi_app(
    artifact: str | Path,
    *,
    application: Any,
    bind_host: str,
    session_service: Any,
    manage_credential_provider: bool = True,
) -> Any:
    """Create ADK's official app without inspecting private route closures."""

    try:
        from google.adk.cli.fast_api import get_fast_api_app
        from google.adk.cli.utils.base_agent_loader import BaseAgentLoader
    except ImportError as exc:
        raise AgentRuntimeError(
            "Google ADK's FastAPI server dependencies are required"
        ) from exc

    compiled_app = application.framework_app
    if compiled_app is None:
        raise AgentRuntimeError("compiled ADK application does not contain an App")
    card = _runtime.load_agent_card(artifact)
    app_name = compiled_app.root_agent.name

    class CompiledAgentLoader(BaseAgentLoader):
        def load_agent(self, agent_name: str) -> Any:
            if agent_name != app_name:
                raise ValueError(f"unknown compiled agent: {agent_name}")
            return compiled_app

        def list_agents(self) -> list[str]:
            return [app_name]

        def list_agents_detailed(self) -> list[dict[str, Any]]:
            return [
                {
                    "name": app_name,
                    "display_name": card.get("name"),
                    "description": getattr(compiled_app.root_agent, "description", ""),
                    "type": type(compiled_app.root_agent).__name__,
                }
            ]

    runtime_root = Path(tempfile.mkdtemp(prefix="harnest-adk-state-"))
    agents_dir = runtime_root / "adk_agents"
    (agents_dir / app_name).mkdir(parents=True)

    @asynccontextmanager
    async def lifespan(_app: Any) -> AsyncIterator[None]:
        """Keep ADK host state inside the final runtime pipeline lifetime."""

        from ...lifecycle_runtime import (
            _close_credential_provider,
            _start_credential_provider,
        )

        provider = application.credential_provider
        provider_started = False
        try:
            # Direct construction has no outer Harnest pipeline. Production
            # serving disables this owner so the composed pipeline starts the
            # same provider between plugins and extension resources.
            if manage_credential_provider and provider is not None:
                await _start_credential_provider(provider)
                provider_started = True
            yield
        finally:
            try:
                if provider_started:
                    await _close_credential_provider(provider)
            finally:
                shutil.rmtree(runtime_root, ignore_errors=True)

    kwargs: dict[str, Any] = {
        "agents_dir": str(agents_dir),
        "agent_loader": CompiledAgentLoader(),
        "artifact_service_uri": "memory://",
        "memory_service_uri": "memory://",
        "use_local_storage": False,
        "web": False,
        "a2a": False,
        "host": bind_host,
        "lifespan": lifespan,
        "reload_agents": False,
        "auto_create_session": False,
    }
    if "bind_host" in inspect.signature(get_fast_api_app).parameters:
        kwargs["bind_host"] = bind_host
    credential_service = None
    if application.credential_provider is not None:
        from .credentials import adk_credential_service

        credential_service = adk_credential_service(application.credential_provider)
    try:
        # Without a provider, retain ADK's in-memory warning because that
        # credential durability choice remains user-actionable.
        if session_service is None:
            return _build_adk_fastapi_app(
                get_fast_api_app,
                session_service_uri="memory://",
                credential_service=credential_service,
                kwargs=kwargs,
            )
        from .sessions import register_adk_session_service

        with register_adk_session_service(session_service) as service_uri:
            return _build_adk_fastapi_app(
                get_fast_api_app,
                session_service_uri=service_uri,
                credential_service=credential_service,
                kwargs=kwargs,
            )
    except Exception:
        shutil.rmtree(runtime_root, ignore_errors=True)
        raise

def _build_adk_fastapi_app(
    factory: Any,
    *,
    session_service_uri: str,
    credential_service: Any,
    kwargs: Mapping[str, Any],
) -> Any:
    """Use ADK's supported credential seam or its public server constructor."""

    if credential_service is None:
        return factory(session_service_uri=session_service_uri, **kwargs)
    if "credential_service" in inspect.signature(factory).parameters:
        return factory(
            session_service_uri=session_service_uri,
            credential_service=credential_service,
            **kwargs,
        )
    # ADK 2.8's convenience factory hardcodes in-memory credentials. ApiServer
    # exposes the service explicitly, so compose the equivalent production-safe
    # surface until the convenience factory gains that parameter.
    return _build_adk_api_server(
        session_service_uri=session_service_uri,
        credential_service=credential_service,
        kwargs=kwargs,
    )

def _build_adk_api_server(
    *,
    session_service_uri: str,
    credential_service: Any,
    kwargs: Mapping[str, Any],
) -> Any:
    """Construct ADK's public ApiServer with non-persisting credentials."""

    from google.adk.cli import fast_api as adk_fast_api

    agents_dir = str(kwargs["agents_dir"])
    loader = kwargs["agent_loader"]
    loader._allow_special_agents = False
    adk_fast_api.load_services_module(agents_dir)
    memory_service = adk_fast_api.create_memory_service_from_options(
        base_dir=agents_dir,
        memory_service_uri=str(kwargs["memory_service_uri"]),
    )
    session_service = adk_fast_api.create_session_service_from_options(
        base_dir=agents_dir,
        session_service_uri=session_service_uri,
        session_db_kwargs=None,
        use_local_storage=False,
    )
    artifact_service = adk_fast_api.create_artifact_service_from_options(
        base_dir=agents_dir,
        artifact_service_uri=str(kwargs["artifact_service_uri"]),
        strict_uri=True,
        use_local_storage=False,
    )
    server = adk_fast_api.ApiServer(
        agent_loader=loader,
        session_service=session_service,
        memory_service=memory_service,
        artifact_service=artifact_service,
        credential_service=credential_service,
        eval_sets_manager=adk_fast_api.LocalEvalSetsManager(agents_dir=agents_dir),
        eval_set_results_manager=adk_fast_api.LocalEvalSetResultsManager(
            agents_dir=agents_dir
        ),
        agents_dir=agents_dir,
        auto_create_session=False,
    )
    server.default_app_name = loader.list_agents()[0]
    app = server.get_fast_api_app(
        lifespan=kwargs["lifespan"],
        bind_host=kwargs.get("bind_host"),
    )
    adk_fast_api.maybe_install_request_metrics_middleware(
        app, otel_to_cloud=False
    )
    return app

def _ensure_healthz_route(app: Any) -> None:
    """Expose /healthz on native framework servers that do not already register it."""

    if any(getattr(route, "path", None) == "/healthz" for route in app.routes):
        return

    @app.get("/healthz", include_in_schema=False)
    async def health() -> dict[str, str]:
        """Expose a dependency-free process liveness signal."""

        return {"status": "ok"}


def _attach_native_driver_lifecycle(app: Any, driver: Any) -> None:
    """Start and close the compiled pipeline inside the native framework's lifespan."""

    # Record the runtime driver so _build_fastapi_app populates app.state.harnest.
    if hasattr(app, "state"):
        app.state._harnest_driver = driver
    original_lifespan = app.router.lifespan_context

    @asynccontextmanager
    async def lifespan(application: Any) -> AsyncIterator[None]:
        """Own pipeline startup and cleanup around the native server lifespan."""

        from ...runtime_pipeline import start_runtime_pipeline

        try:
            await start_runtime_pipeline(driver)
            async with original_lifespan(application):
                try:
                    yield
                finally:
                    # FastAPI skips shutdown handlers when a custom lifespan
                    # owns the app, so cleanup must occur before it exits.
                    await driver.close()
        except BaseException:
            # Startup failures before yield must still reclaim partial acquisitions.
            await driver.close()
            raise

    app.router.lifespan_context = lifespan


def _build_native_adk_app(
    artifact: str | Path,
    *,
    application: Any,
    bind_host: str,
    card: Mapping[str, Any],
    sessions: RuntimeSessions,
    request_timeout: float = 300,
    max_concurrency: int = 8,
    max_request_bytes: int = 1024 * 1024,
    playground_enabled: bool = False,
    openapi_enabled: bool = True,
    live_enabled: bool = False,
    agui_enabled: bool = False,
    a2a_enabled: bool = False,
    agent_principal_required: bool = False,
    authenticator: Authenticator | None = None,
    telemetry_exporter_factories: Any = (),
) -> tuple[Any, Any]:
    """Serve ADK's native FastAPI app with process safety, auth, and lifecycle only.

    Opting into ``frameworkServer: true`` replaces Harnest's modular neutral
    server rather than merging both route tables, so ``harnest._http``,
    Playground, A2A, AG-UI, feedback, and online eval routes are never imported
    or mounted here.
    """

    # Neutral-only transport, UI, and principal flags do not apply to framework-native servers.
    del request_timeout, max_concurrency, playground_enabled
    del agui_enabled, a2a_enabled, agent_principal_required

    from ...runtime_auth import install_authentication
    from ...runtime_openapi import configure_openapi
    from ...server_limits import install_request_size_limit
    from ...server_transports import install_live_policy
    from ...telemetry import configure_observability

    os.environ.setdefault("OTEL_SERVICE_NAME", application.name)
    app = _create_adk_fastapi_app(
        artifact,
        application=application,
        bind_host=bind_host,
        session_service=sessions.framework_service,
        manage_credential_provider=False,
    )
    _ensure_healthz_route(app)
    driver = _runtime._runtime_driver(
        application,
        card=card,
        sessions=sessions,
    )
    _attach_native_driver_lifecycle(app, driver)
    if application.lifecycle_extensions:
        from ...http_lifecycle import install_http_lifecycle

        install_http_lifecycle(app, application.lifecycle_extensions)
    # Install security middleware innermost-to-outermost: auth wraps HTTP lifecycle,
    # while request size limits and disabled-WebSocket policy wrap outermost.
    install_authentication(app, authenticator)
    install_request_size_limit(app, max_request_bytes)
    install_live_policy(app, live_enabled)
    configure_openapi(app, enabled=openapi_enabled)
    telemetry = configure_observability(
        application.name,
        framework=application.framework,
        use_global_providers=_adk_owns_otel(),
        exporter_factories=telemetry_exporter_factories,
    )
    return app, telemetry

def _adk_owns_otel() -> bool:
    names = (
        "OTEL_EXPORTER_OTLP_ENDPOINT",
        "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
        "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
        "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT",
    )
    return any(os.getenv(name, "").strip() for name in names)

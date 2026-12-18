"""Core discovery and liveness HTTP routes (/healthz and /agent)."""

from __future__ import annotations

from typing import Any, Mapping

from starlette.requests import Request

from ..runtime_openapi import openapi_resources
from .context import HttpContext


class MetaRoutes:
    """Mount core liveness and self-describing agent discovery endpoints."""

    name = "meta"

    def is_enabled(self, ctx: HttpContext) -> bool:
        """Keep liveness and discovery always mounted as part of the HTTP kernel."""

        del ctx
        return True

    def endpoints(self, ctx: HttpContext) -> Mapping[str, str]:
        """Advertise OpenAPI documentation paths when OpenAPI is enabled on the app."""

        del ctx
        return {
            "openapi": "/openapi.json",
            "openapiYaml": "/openapi.yaml",
            "docs": "/docs",
        }

    def metadata(self, ctx: HttpContext) -> Mapping[str, Any]:
        """Expose no extra top-level metadata beyond the core discovery payload."""

        del ctx
        return {}

    def mount(self, router: Any, ctx: HttpContext) -> None:
        """Register /healthz and /agent using the registry for dynamic capabilities."""

        @router.get("/healthz", include_in_schema=False)
        async def health() -> dict[str, str]:
            """Expose a dependency-free process liveness signal."""

            return {"status": "ok"}

        @router.get("/agent")
        async def agent_info(request: Request) -> dict[str, Any]:
            """Describe only enabled transport, feature, and documentation resources."""

            return _build_agent_info_payload(ctx, request)


def _build_agent_info_payload(ctx: HttpContext, request: Request) -> dict[str, Any]:
    """Assemble /agent discovery output exclusively from mounted modules and driver info."""

    info = ctx.driver.info
    endpoints = dict(ctx.registry.endpoints(ctx))
    endpoints.update(info.extra_endpoints)
    value: dict[str, Any] = {
        "id": info.id,
        "name": info.name,
        "description": info.description,
        "card": dict(info.card),
        "endpoints": endpoints,
    }
    value.update(ctx.registry.metadata(ctx))
    value["resources"] = openapi_resources()
    # Hide OpenAPI resources when documentation routes were disabled on the FastAPI app.
    if not getattr(request.app.state, "openapi_enabled", True):
        value["resources"] = []
        for name in ("openapi", "openapiYaml", "docs"):
            value["endpoints"].pop(name, None)
    # Discovery must agree with route availability even if custom driver metadata sets keys.
    if not ctx.live_enabled:
        value["endpoints"].pop("live", None)
    if not ctx.agui_enabled:
        value["endpoints"].pop("agui", None)
    if not ctx.a2a_enabled:
        value["endpoints"].pop("agentCard", None)
    if info.framework is not None:
        value["framework"] = info.framework
    if info.mode is not None:
        value["mode"] = info.mode
    if info.lifecycle_coverage:
        value["lifecycleCoverage"] = dict(info.lifecycle_coverage)
    return value

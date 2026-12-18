"""Optional AG-UI SSE transport route module (lazy-imports runtime_agui)."""

from __future__ import annotations

from typing import Any, Mapping

from .context import HttpContext


class AGUIRoutes:
    """Mount the POST /agui SSE bridge only when explicitly opted in."""

    name = "agui"

    def is_enabled(self, ctx: HttpContext) -> bool:
        """Enable AG-UI routes only when ``agui_enabled`` is True."""

        return ctx.agui_enabled

    def endpoints(self, ctx: HttpContext) -> Mapping[str, str]:
        """Advertise /agui on /agent when the bridge is mounted."""

        del ctx
        return {"agui": "/agui"}

    def metadata(self, ctx: HttpContext) -> Mapping[str, Any]:
        """Expose no extra top-level metadata on /agent."""

        del ctx
        return {}

    def mount(self, router: Any, ctx: HttpContext) -> None:
        """Lazily import runtime_agui and mount its SSE route."""

        from ..runtime_agui import mount_agui_routes

        mount_agui_routes(router, coordinator=ctx.coordinator)

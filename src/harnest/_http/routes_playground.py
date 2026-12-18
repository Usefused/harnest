"""Optional development Playground UI and trace-driver route module."""

from __future__ import annotations

from typing import Any, Mapping

from .context import HttpContext


def resolve_playground_enabled(requested: bool) -> bool:
    """Check UI asset availability lazily only when Playground was requested."""

    # Avoid importing playground or touching importlib.resources when disabled.
    if not requested:
        return False
    from ..playground import playground_available

    return playground_available()


def wrap_playground_driver(driver: Any) -> tuple[Any, Any]:
    """Wrap a runtime driver with Playground trace capture only when enabled."""

    from ..playground_trace import (
        PlaygroundTraceRuntimeDriver,
        PlaygroundTraceStore,
    )

    trace_store = PlaygroundTraceStore()
    return PlaygroundTraceRuntimeDriver(driver, trace_store), trace_store


class PlaygroundRoutes:
    """Mount development Playground UI, trace, eval, work, and connector routes."""

    name = "playground"

    def is_enabled(self, ctx: HttpContext) -> bool:
        """Mount Playground routes only when enabled and configured."""

        return ctx.playground_enabled and ctx.playground_config is not None

    def endpoints(self, ctx: HttpContext) -> Mapping[str, str]:
        """Advertise the local Playground root path on /agent when mounted."""

        del ctx
        return {"playground": "/"}

    def metadata(self, ctx: HttpContext) -> Mapping[str, Any]:
        """Expose no extra top-level metadata on /agent."""

        del ctx
        return {}

    def mount(self, router: Any, ctx: HttpContext) -> None:
        """Lazily import create_playground_router and include its routes."""

        config = ctx.playground_config
        if config is None:
            return
        from ..playground import create_playground_router

        playground_router = create_playground_router(
            config.trace_store,
            config.eval_service,
            openapi_enabled=config.openapi_enabled,
            mcp_service=config.mcp_service,
            studio_service=config.studio_service,
            connectors_service=config.connectors_service,
            work_driver=config.work_driver,
        )
        router.routes.extend(playground_router.routes)

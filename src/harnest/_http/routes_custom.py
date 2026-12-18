"""Optional authored @lifecycle.http_routes extension route module."""

from __future__ import annotations

from typing import Any, Mapping

from .context import HttpContext


class CustomRoutes:
    """Mount user-authored HTTP route extensions bound to the shared invoker."""

    name = "custom"

    def is_enabled(self, ctx: HttpContext) -> bool:
        """Mount custom extensions only when authored HTTP routes were provided."""

        return bool(ctx.http_routes)

    def endpoints(self, ctx: HttpContext) -> Mapping[str, str]:
        """Custom routes advertise themselves through OpenAPI rather than /agent keys."""

        del ctx
        return {}

    def metadata(self, ctx: HttpContext) -> Mapping[str, Any]:
        """Expose no extra top-level metadata on /agent."""

        del ctx
        return {}

    def mount(self, router: Any, ctx: HttpContext) -> None:
        """Bind compiled route factories to the live wrapped driver and stores."""

        from ..http_routes import mount_http_route_extensions

        # Factories capture an unbound invoker during compilation. Bind only after
        # the final wrapped driver and shared continuation stores are available.
        mount_http_route_extensions(router, ctx.http_routes, ctx.invoke_from_http_route)

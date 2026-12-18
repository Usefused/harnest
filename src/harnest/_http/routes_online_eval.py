"""Optional online evaluation review HTTP route module."""

from __future__ import annotations

from typing import Any, Mapping

from .context import HttpContext


class OnlineEvalRoutes:
    """Mount online evaluation summary routes only when queryable stores exist."""

    name = "online_eval"

    def is_enabled(self, ctx: HttpContext) -> bool:
        """Mount review routes only when online evaluation has active stores."""

        return ctx.online is not None and bool(ctx.online.stores)

    def endpoints(self, ctx: HttpContext) -> Mapping[str, str]:
        """Advertise the online evaluation review endpoint on /agent."""

        if not self.is_enabled(ctx):
            return {}
        return {"onlineEvaluations": "/evaluations/online"}

    def metadata(self, ctx: HttpContext) -> Mapping[str, Any]:
        """Expose no extra top-level metadata on /agent."""

        del ctx
        return {}

    def mount(self, router: Any, ctx: HttpContext) -> None:
        """Lazily import _eval_online_http and mount the review API."""

        from .._eval_online_http import mount_online

        mount_online(router, ctx.online)

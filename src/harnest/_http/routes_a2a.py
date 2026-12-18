"""Optional A2A protocol and well-known Agent Card route module."""

from __future__ import annotations

from typing import Any, Mapping

from .context import HttpContext


class A2ARoutes:
    """Mount /.well-known/agent-card.json and A2A protocol bindings when enabled."""

    name = "a2a"

    def is_enabled(self, ctx: HttpContext) -> bool:
        """Enable A2A discovery and transport routes only when explicitly opted in."""

        return ctx.a2a_enabled

    def endpoints(self, ctx: HttpContext) -> Mapping[str, str]:
        """Advertise the well-known Agent Card endpoint on /agent."""

        del ctx
        return {"agentCard": "/.well-known/agent-card.json"}

    def metadata(self, ctx: HttpContext) -> Mapping[str, Any]:
        """Expose no extra top-level metadata on /agent."""

        del ctx
        return {}

    def mount(self, router: Any, ctx: HttpContext) -> None:
        """Mount the Agent Card route and lazily delegate A2A bindings to runtime_a2a."""

        @router.get("/.well-known/agent-card.json", include_in_schema=False)
        async def agent_card() -> Mapping[str, Any]:
            """Return the compiled agent card without framework translation."""

            return ctx.driver.info.card

        from ..runtime_a2a import mount_a2a_routes

        mount_a2a_routes(
            router,
            driver=ctx.driver,
            coordinator=ctx.coordinator,
            task_store=ctx.a2a_task_store,
        )

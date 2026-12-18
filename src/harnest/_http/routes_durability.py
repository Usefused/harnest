"""Optional durability signal and step-journal inspection HTTP routes."""

from __future__ import annotations

from typing import Any, Mapping

from fastapi import Query
from starlette.requests import Request

from ..runtime_auth import principal_for
from .context import HttpContext


class DurabilityRoutes:
    """Mount durable signal delivery and step-journal routes when durability is active."""

    name = "durability"

    def is_enabled(self, ctx: HttpContext) -> bool:
        """Enable durability routes only when the host driver supports durable runs."""

        return ctx.durability_enabled

    def endpoints(self, ctx: HttpContext) -> Mapping[str, str]:
        """Keep /agent discovery unchanged for internal durability action endpoints."""

        del ctx
        return {}

    def metadata(self, ctx: HttpContext) -> Mapping[str, Any]:
        """Expose no extra top-level metadata on /agent."""

        del ctx
        return {}

    def mount(self, router: Any, ctx: HttpContext) -> None:
        """Lazily bind durable signal and step routes to the shared router."""

        from .. import runtime_durable_actions as actions

        @router.post("/responses/{response_id}/signals/{name}", tags=["Responses"])
        async def signal_response(
            response_id: str,
            name: str,
            request: Request,
            session_id: str | None = Query(default=None, alias="sessionId"),
        ) -> Any:
            """Queue one signal for a waiting invocation owned by the authenticated user."""

            payload = await ctx.read_json(request)
            value = payload["payload"] if set(payload) == {"payload"} else payload
            return await actions.signal(
                ctx.coordinator,
                principal_for(request).user_id,
                session_id,
                response_id,
                name,
                value,
            )

        @router.get("/responses/{response_id}/steps", tags=["Responses"])
        async def response_steps(
            response_id: str,
            request: Request,
            session_id: str = Query(alias="sessionId"),
            cursor: str | None = None,
        ) -> Any:
            """List the authenticated owner's recorded steps without their results."""

            return await actions.steps(
                ctx.coordinator,
                principal_for(request).user_id,
                session_id,
                response_id,
                cursor,
            )

"""Core response execution, SSE streaming, polling, and replay HTTP routes."""

from __future__ import annotations

from collections.abc import AsyncIterator
from typing import Any, Mapping

from fastapi import HTTPException, Query
from fastapi.responses import StreamingResponse
from starlette.requests import Request

from ..runtime_auth import principal_for
from ..runtime_openapi import response_operation
from .context import HttpContext


async def _replayed_frames(
    response_events: Any, owner: Mapping[str, str], after: int, timeout: float
) -> AsyncIterator[str]:
    """Encode replayed frames using the same SSE format as live response streams."""

    from ..runtime_sse import sse

    async for name, payload in response_events.replay(
        **owner, after=after, timeout=timeout
    ):
        yield sse(name, payload)


class ResponsesRoutes:
    """Mount core POST /responses, GET /responses/{id}, and optional event replay."""

    name = "responses"

    def is_enabled(self, ctx: HttpContext) -> bool:
        """Keep response routes always mounted as part of the core HTTP kernel."""

        del ctx
        return True

    def endpoints(self, ctx: HttpContext) -> Mapping[str, str]:
        """Advertise core response submission and status polling endpoints."""

        del ctx
        return {
            "responses": "/responses",
            "responseStatus": "/responses/{responseId}",
        }

    def metadata(self, ctx: HttpContext) -> Mapping[str, Any]:
        """Expose no extra top-level metadata on /agent."""

        del ctx
        return {}

    def mount(self, router: Any, ctx: HttpContext) -> None:
        """Register response submission, polling, and optional replay endpoints."""

        @router.post(
            "/responses",
            **response_operation(
                ctx.response_request_model,
                text_input=ctx.driver.info.input_schema is None,
            ),
        )
        async def responses(request: Request) -> Any:
            """Adapt one public response request to the shared invocation coordinator."""

            payload = await ctx.read_json(request)
            parsed: Any = ctx.parse_response(payload)
            stream, metadata = parsed.stream, parsed.metadata
            user_id = principal_for(request).user_id
            agent_principal = await ctx.coordinator.builtin_agent_principal(request)
            run = await ctx.coordinator.prepare_request(
                parsed.input,
                user_id=user_id,
                session_id=parsed.session_id,
                metadata=metadata,
                transport="stream" if stream else "response",
                agent_principal=agent_principal,
            )
            if not stream:
                return await ctx.coordinator.invoke_json(run)
            return StreamingResponse(
                ctx.coordinator.stream_response(run),
                media_type="text/event-stream",
            )

        @router.get(
            "/responses/{response_id}",
            tags=["Responses"],
            summary="Read response status and output",
        )
        async def response_status(
            response_id: str,
            request: Request,
            session_id: str = Query(alias="sessionId"),
        ) -> dict[str, Any]:
            """Poll one response without revealing cross-scope existence."""

            if not session_id.strip():
                raise HTTPException(
                    status_code=400, detail="sessionId must be non-empty"
                )
            return await ctx.coordinator.poll_json(
                response_id=response_id,
                user_id=principal_for(request).user_id,
                session_id=session_id,
            )

        # Mount stream replay only when an event log backend is configured.
        if ctx.response_events is not None:
            _mount_response_events(router, ctx)


def _mount_response_events(router: Any, ctx: HttpContext) -> None:
    """Register replay and cancellation, for responses that outlive their connection."""

    from .. import runtime_durable_actions as actions

    @router.post(
        "/responses/{response_id}/cancel",
        tags=["Responses"],
        summary="Stop a response",
    )
    async def cancel_response(
        response_id: str,
        request: Request,
        session_id: str = Query(alias="sessionId"),
    ) -> dict[str, Any]:
        """Stop a working or waiting response that its client no longer wants."""

        if not session_id.strip():
            raise HTTPException(status_code=400, detail="sessionId must be non-empty")
        return await actions.cancel(
            ctx.coordinator, principal_for(request).user_id, session_id, response_id
        )

    @router.get(
        "/responses/{response_id}/events",
        tags=["Responses"],
        summary="Reconnect to a response's event stream",
    )
    async def response_events_route(
        response_id: str,
        request: Request,
        session_id: str = Query(alias="sessionId"),
        after: int = Query(default=-1, ge=-1),
    ) -> Any:
        """Replay frames after ``after`` and follow the response until it ends."""

        if not session_id.strip():
            raise HTTPException(status_code=400, detail="sessionId must be non-empty")
        owner = {
            "user_id": principal_for(request).user_id,
            "session_id": session_id,
            "response_id": response_id,
        }
        # The owner is part of the record key, so other callers see nothing.
        if not await ctx.response_events.exists(**owner):
            raise HTTPException(status_code=404, detail="Response not found")
        return StreamingResponse(
            _replayed_frames(ctx.response_events, owner, after, ctx.request_timeout),
            media_type="text/event-stream",
        )

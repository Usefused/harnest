"""Optional /live WebSocket transport route module (lazy-imports runtime_live)."""

from __future__ import annotations

import asyncio
from functools import partial
from typing import Any, Mapping

from fastapi import HTTPException
from starlette.websockets import WebSocket, WebSocketDisconnect

from ..assets import AssetScope
from ..runtime_auth import principal_for
from ..runtime_invocation import resolved_transport_input
from .context import MAX_LIVE_FRAMES, HttpContext


async def _handle_live_frame(
    websocket: WebSocket,
    frame: Any,
    session: Any,
    *,
    ctx: HttpContext,
    user_id: str,
    agent_principal: Any,
    validated_live_frame: Any,
    serve_live_frame: Any,
) -> bool:
    """Validate and execute one WebSocket frame; return False when the session closes."""

    if frame == {"type": "session.close"}:
        await websocket.close(code=1000)
        return False
    validated_frame, error = validated_live_frame(
        frame,
        ctx.max_request_bytes,
        ctx.driver.info.input_schema,
    )
    if error is not None:
        await websocket.send_json({"type": "error", "error": error})
        return True
    try:
        resolved_input = await resolved_transport_input(
            validated_frame["input"],
            ctx.driver.info.input_schema,
            ctx.assets,
            AssetScope(user_id=user_id, session_id=session.id),
            stores=ctx.asset_stores,
        )
    except HTTPException:
        await websocket.send_json({"type": "error", "error": "Invalid content input"})
        return True
    await serve_live_frame(
        websocket,
        {**validated_frame, "input": resolved_input},
        session,
        invocation=partial(ctx.streaming_invocation, agent_principal=agent_principal),
        semaphore=ctx.semaphore,
        driver=ctx.driver,
        approval_store=ctx.approvals,
        client_tool_store=ctx.client_tools,
        response_statuses=ctx.coordinator.response_statuses,
        external_continuations=ctx.external_continuations,
        request_timeout=ctx.request_timeout,
    )
    return True


async def _serve_live_websocket(websocket: WebSocket, ctx: HttpContext) -> None:
    """Serve live frames through the coordinator's shared request contract."""

    from ..runtime_live import (
        LiveSessionClosed,
        live_session,
        serve_live_frame,
        validated_live_frame,
    )

    try:
        agent_principal = await ctx.coordinator.builtin_agent_principal(websocket)
    except HTTPException:
        # Closing before accept rejects the handshake with HTTP 403, so a
        # refused client never holds an open socket or creates a session.
        await websocket.close(code=1008)
        return
    await websocket.accept()
    try:
        user_id = principal_for(websocket).user_id
        session = await live_session(
            websocket,
            lambda payload: ctx.coordinator.resolve_session(
                user_id=user_id,
                session_id=payload.get("sessionId"),
            ),
        )
        if session is None:
            return
        for _ in range(MAX_LIVE_FRAMES):
            frame = await websocket.receive_json()
            keep_open = await _handle_live_frame(
                websocket,
                frame,
                session,
                ctx=ctx,
                user_id=user_id,
                agent_principal=agent_principal,
                validated_live_frame=validated_live_frame,
                serve_live_frame=serve_live_frame,
            )
            if not keep_open:
                return
        # Close after MAX_LIVE_FRAMES when the client tries to send another frame.
        await websocket.receive_json()
        await websocket.close(code=1008, reason="Frame limit exceeded")
    except (asyncio.CancelledError, LiveSessionClosed, WebSocketDisconnect):
        pass


class LiveRoutes:
    """Mount the /live WebSocket transport only when explicitly opted in."""

    name = "live"

    def is_enabled(self, ctx: HttpContext) -> bool:
        """Enable WebSocket live routing only when ``live_enabled`` is True."""

        return ctx.live_enabled

    def endpoints(self, ctx: HttpContext) -> Mapping[str, str]:
        """Advertise /live on /agent when the live transport is mounted."""

        del ctx
        return {"live": "/live"}

    def metadata(self, ctx: HttpContext) -> Mapping[str, Any]:
        """Expose no extra top-level metadata on /agent."""

        del ctx
        return {}

    def mount(self, router: Any, ctx: HttpContext) -> None:
        """Register the /live WebSocket route lazily."""

        async def live(websocket: WebSocket) -> None:
            """Bind one incoming WebSocket connection to the shared live handler."""

            await _serve_live_websocket(websocket, ctx)

        router.add_api_websocket_route("/live", live)

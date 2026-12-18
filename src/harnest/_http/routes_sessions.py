"""Core session CRUD, pagination, and transcript HTTP routes."""

from __future__ import annotations

from typing import Any, Mapping
import uuid

from fastapi import HTTPException, Query
from starlette.requests import Request
from starlette.responses import Response

from ..runtime_auth import principal_for
from ..runtime_contract import SessionConflictError
from ..runtime_session_wire import (
    decode_session_cursor,
    encode_session_cursor,
    paginate_session_messages,
    session_message_payload,
    session_payload,
)
from ..session import (
    _forward_create_session,
    _has_reserved_state_key,
    _validate_ttl_seconds,
)
from .context import (
    MAX_SESSION_PAGE_SIZE,
    MAX_TRANSCRIPT_PAGE_SIZE,
    HttpContext,
)


def _parse_create_session_payload(
    payload: Mapping[str, Any],
) -> tuple[str, dict[str, Any], Any, float | None, bool]:
    """Validate POST /sessions body fields, rejecting reserved keys and invalid types."""

    allowed = {"id", "state", "plugins", "ttlSeconds", "hidden"}
    # Reject unknown top-level keys strictly so typos fail fast.
    if not set(payload) <= allowed:
        raise HTTPException(status_code=400, detail="Invalid session request")
    session_id = payload.get("id", uuid.uuid4().hex)
    state = payload.get("state", {})
    plugins = payload.get("plugins", ())
    if not isinstance(session_id, str) or not session_id.strip():
        raise HTTPException(status_code=400, detail="id must be non-empty")
    if not isinstance(state, dict):
        raise HTTPException(status_code=400, detail="state must be an object")
    # Block untrusted clients from injecting reserved Harnest internal keys.
    if _has_reserved_state_key(state):
        raise HTTPException(status_code=400, detail="state contains a reserved key")
    ttl_seconds = _parse_session_ttl(payload.get("ttlSeconds"))
    hidden = payload.get("hidden", False)
    if not isinstance(hidden, bool):
        raise HTTPException(status_code=400, detail="hidden must be a boolean")
    return session_id, state, plugins, ttl_seconds, hidden


def _parse_session_ttl(raw_ttl: Any) -> float | None:
    """Validate an optional session TTL scalar with HTTP 400 on malformed input."""

    if raw_ttl is None:
        return None
    try:
        return _validate_ttl_seconds(raw_ttl, name="ttlSeconds")
    except ValueError as exc:
        raise HTTPException(
            status_code=400, detail="ttlSeconds must be a positive number"
        ) from exc


async def _create_session_record(
    ctx: HttpContext,
    payload: Mapping[str, Any],
    *,
    user_id: str,
    session_id: str,
    state: dict[str, Any],
    plugins: Any,
    ttl_seconds: float | None,
    hidden: bool,
) -> Any:
    """Forward session creation, importing dynamic plugin support only when requested."""

    if "plugins" in payload:
        from ..dynamic_agent_plugins import (
            DynamicAgentPluginError,
            forward_session_plugins,
        )

        try:
            return await forward_session_plugins(
                ctx.driver,
                session_id=session_id,
                user_id=user_id,
                state=state,
                plugins=plugins,
                ttl_seconds=ttl_seconds,
                hidden=hidden,
            )
        except DynamicAgentPluginError as exc:
            raise HTTPException(status_code=400, detail=str(exc)) from exc
    return await _forward_create_session(
        ctx.driver,
        session_id=session_id,
        user_id=user_id,
        state=state,
        ttl_seconds=ttl_seconds,
        hidden=hidden,
    )


class SessionsRoutes:
    """Mount core session lifecycle and paginated transcript endpoints."""

    name = "sessions"

    def is_enabled(self, ctx: HttpContext) -> bool:
        """Keep session routes always mounted as part of the core HTTP kernel."""

        del ctx
        return True

    def endpoints(self, ctx: HttpContext) -> Mapping[str, str]:
        """Advertise core session collection and transcript endpoints."""

        del ctx
        return {
            "sessions": "/sessions",
            "sessionMessages": "/sessions/{sessionId}/messages",
        }

    def metadata(self, ctx: HttpContext) -> Mapping[str, Any]:
        """Expose no extra top-level metadata on /agent."""

        del ctx
        return {}

    def mount(self, router: Any, ctx: HttpContext) -> None:
        """Register /sessions CRUD, pagination, and transcript routes."""

        @router.post("/sessions", status_code=201)
        async def create_session(request: Request) -> dict[str, Any]:
            """Create one caller-owned session with optional plugins, TTL, and visibility."""

            payload = await ctx.read_json(request)
            session_id, state, plugins, ttl_seconds, hidden = (
                _parse_create_session_payload(payload)
            )
            try:
                session = await _create_session_record(
                    ctx,
                    payload,
                    user_id=principal_for(request).user_id,
                    session_id=session_id,
                    state=state,
                    plugins=plugins,
                    ttl_seconds=ttl_seconds,
                    hidden=hidden,
                )
            except SessionConflictError as exc:
                raise HTTPException(
                    status_code=409, detail="Session already exists"
                ) from exc
            return session_payload(session)

        @router.get("/sessions")
        async def list_sessions(
            request: Request,
            limit: int | None = Query(
                default=None, ge=1, le=MAX_SESSION_PAGE_SIZE
            ),
            cursor: str | None = None,
        ) -> dict[str, Any]:
            """Return one bounded user-scoped session keyset page."""

            user_id = principal_for(request).user_id
            try:
                after = (
                    None
                    if cursor is None
                    else decode_session_cursor(cursor, user_id=user_id)
                )
            except ValueError as exc:
                raise HTTPException(
                    status_code=400, detail="Invalid session cursor"
                ) from exc
            page_size = limit or MAX_SESSION_PAGE_SIZE
            sessions = await ctx.driver.list_sessions(
                user_id=user_id,
                after=after,
                limit=page_size + 1,
            )
            page = tuple(sessions[:page_size])
            next_cursor = None
            # Emit a continuation cursor only when an extra lookahead row exists.
            if len(sessions) > page_size:
                next_cursor = encode_session_cursor(
                    after=page[-1].id, user_id=user_id
                )
            return {
                "sessions": [session_payload(session) for session in page],
                "nextCursor": next_cursor,
            }

        @router.get("/sessions/{session_id}")
        async def get_session(session_id: str, request: Request) -> dict[str, Any]:
            """Return a session only when it belongs to the active principal."""

            session = await ctx.driver.get_session(
                session_id=session_id,
                user_id=principal_for(request).user_id,
            )
            if session is None:
                raise HTTPException(status_code=404, detail="Session not found")
            return session_payload(session)

        @router.get("/sessions/{session_id}/messages")
        async def get_session_messages(
            session_id: str,
            request: Request,
            limit: int | None = Query(
                default=None, ge=1, le=MAX_TRANSCRIPT_PAGE_SIZE
            ),
            cursor: str | None = None,
        ) -> dict[str, Any]:
            """Return one bounded, cursor-based transcript page."""

            principal = principal_for(request)
            messages = await ctx.driver.get_session_messages(
                session_id=session_id,
                user_id=principal.user_id,
            )
            if messages is None:
                raise HTTPException(status_code=404, detail="Session not found")
            try:
                page, next_cursor = paginate_session_messages(
                    messages,
                    limit=limit or MAX_TRANSCRIPT_PAGE_SIZE,
                    cursor=cursor,
                    session_id=session_id,
                    user_id=principal.user_id,
                )
            except ValueError as exc:
                raise HTTPException(
                    status_code=400, detail="Invalid transcript cursor"
                ) from exc
            return {
                "sessionId": session_id,
                "userId": principal.user_id,
                "messages": [session_message_payload(message) for message in page],
                "nextCursor": next_cursor,
            }

        @router.patch("/sessions/{session_id}")
        async def update_session(session_id: str, request: Request) -> dict[str, Any]:
            """Apply one state delta within the caller's session scope."""

            payload = await ctx.read_json(request)
            if set(payload) != {"stateDelta"} or not isinstance(
                payload.get("stateDelta"), dict
            ):
                raise HTTPException(status_code=400, detail="Expected stateDelta object")
            # Reject untrusted writes to reserved Harnest internal keys.
            if _has_reserved_state_key(payload["stateDelta"]):
                raise HTTPException(
                    status_code=400, detail="state contains a reserved key"
                )
            session = await ctx.driver.update_session(
                session_id=session_id,
                user_id=principal_for(request).user_id,
                state_delta=payload["stateDelta"],
            )
            if session is None:
                raise HTTPException(status_code=404, detail="Session not found")
            return session_payload(session)

        @router.delete("/sessions/{session_id}", status_code=204)
        async def delete_session(session_id: str, request: Request) -> Response:
            """Delete a caller-owned session, its local receipts, and scoped assets."""

            user_id = principal_for(request).user_id
            try:
                deleted = await ctx.driver.delete_session(
                    session_id=session_id, user_id=user_id
                )
            except SessionConflictError as exc:
                raise HTTPException(status_code=409, detail="Session is busy") from exc
            if not deleted:
                raise HTTPException(status_code=404, detail="Session not found")
            ctx.coordinator.response_statuses.discard_session(
                user_id=user_id, session_id=session_id
            )
            # A poll can otherwise repopulate the local receipt from a cached
            # continuation result even after its durable checkpoint is gone.
            if ctx.external_continuations is not None:
                ctx.external_continuations.discard_session(
                    user_id=user_id, session_id=session_id
                )
            # Skip creating a default asset store on session delete when no assets exist.
            if ctx.has_assets:
                from ..assets import AssetScope

                await ctx.assets.delete_scope(scope=AssetScope(user_id, session_id))
            return Response(status_code=204)

"""Expose owner-scoped feedback and language-independent form metadata over HTTP."""

from __future__ import annotations

from collections.abc import Awaitable, Callable
import re
from typing import Any, Literal, TypeVar

from fastapi import Header, HTTPException, Query, Request, Response
from pydantic import BaseModel, ConfigDict, Field, ValidationError

from .feedback import (
    Feedback,
    FeedbackInbox,
    FeedbackKey,
    FeedbackQuery,
    FeedbackRejected,
    FeedbackState,
    Reason,
    StaleFeedback,
    Vote,
)
from .feedback_runtime import FeedbackRuntime
from .logging import get_logger
from .runtime_auth import ANONYMOUS_USER_ID, principal_for

_AUDIT = get_logger("feedback.audit")
_State = TypeVar("_State")
_PATH = "/responses/{response_id}/feedback"


class _Choice(BaseModel):
    label: str
    reasons: tuple[Reason, ...]
    requireReason: bool


class _Form(BaseModel):
    prompt: str
    positive: _Choice
    negative: _Choice
    maxCommentLength: int
    maxCorrectionLength: int
    playground: bool

    @classmethod
    def public(cls, policy: Feedback) -> _Form:
        """Expose only display defaults and constraints, with zero disabling text."""
        return cls(
            prompt=policy.prompt,
            positive=_Choice(
                label=policy.positive_label,
                reasons=policy.positive_reasons,
                requireReason=policy.require_reason_on_positive,
            ),
            negative=_Choice(
                label=policy.negative_label,
                reasons=policy.negative_reasons,
                requireReason=policy.require_reason_on_negative,
            ),
            maxCommentLength=policy.max_comment_length if policy.allow_comments else 0,
            maxCorrectionLength=policy.max_correction_length
            if policy.allow_corrections
            else 0,
            playground=policy.playground,
        )

    def validate_vote(self, body: dict[str, Any]) -> Vote:
        """Apply the exact constraints advertised for the selected rating."""
        try:
            vote = Vote.model_validate(body)
        except ValidationError:
            raise HTTPException(422, "Invalid feedback fields") from None
        choice = self.positive if vote.rating == "positive" else self.negative
        if vote.reason is None and choice.requireReason:
            raise HTTPException(422, "A reason is required")
        if vote.reason is not None and vote.reason not in {
            item.code for item in choice.reasons
        }:
            raise HTTPException(422, "Unknown reason for this rating")
        self._validate_text(body)
        return vote

    def _validate_text(self, body: dict[str, Any]) -> None:
        """Allow generated clients to round-trip absent fields as JSON null."""
        for name, limit in (
            ("comment", self.maxCommentLength),
            ("correction", self.maxCorrectionLength),
        ):
            if body.get(name) is not None and len(body[name]) > limit:
                raise HTTPException(422, f"Invalid {name} for this form")


class _Result(BaseModel):
    form: _Form
    vote: Vote | None
    revision: int
    expiresAt: int


def _key(
    runtime: FeedbackRuntime, request: Request, response_id: str, session: str
) -> FeedbackKey:
    """Bind caller identity at the authenticated boundary for every method."""
    _same_origin(request)
    key = runtime.key(response_id, principal_for(request).user_id, session)
    if not key:
        raise HTTPException(404, "Response not found")
    return key


def _same_origin(request: Request) -> None:
    """Apply the same browser boundary to owner and reviewer actions."""
    origin = request.headers.get("origin")
    if origin and origin != f"{request.url.scheme}://{request.url.netloc}":
        raise HTTPException(403, "Cross-origin feedback is unavailable")


def _revision(tag: str | None) -> int | None:
    """Accept the server's strong revision tag for conditional mutation."""
    if tag is None:
        return None
    if not re.fullmatch(r'"[0-9]{1,19}"', tag):
        raise HTTPException(412, "Refresh feedback before editing")
    return int(tag[1:-1])


async def _perform(operation: str, action: Awaitable[_State]) -> _State:
    """Keep store errors private and emit an audit signal after commit."""
    try:
        state = await action
    except FeedbackRejected:
        raise HTTPException(422, "Feedback rejected by policy") from None
    except KeyError:
        raise HTTPException(404, "Response not found") from None
    except StaleFeedback:
        raise HTTPException(412, "Refresh feedback before editing") from None
    except Exception:
        _AUDIT.warning(operation, operation=operation, trigger="http", outcome="failed")
        raise HTTPException(503, "Feedback temporarily unavailable") from None
    if operation != "feedback.read":
        _AUDIT.info(operation, operation=operation, trigger="http", outcome="committed")
    return state


def _result(response: Response, form: _Form, state: FeedbackState) -> _Result:
    """Never allow caches to share user feedback between credentials."""
    response.headers["Cache-Control"] = "no-store"
    response.headers["ETag"] = f'"{state.revision}"'
    return _Result(
        form=form, vote=state.vote, revision=state.revision, expiresAt=state.expires_at
    )


def mount_feedback(
    router: Any,
    runtime: FeedbackRuntime | None,
    read_json: Callable[[Request], Awaitable[dict[str, Any]]],
) -> None:
    """Register the same bounded JSON contract on both server hosts."""
    if runtime is None:
        return
    form = _Form.public(runtime.policy)
    if isinstance(runtime.store, FeedbackInbox):
        _mount_inbox(router, runtime, runtime.store, read_json)

    @router.get("/sessions/{session_id}/feedback", tags=["Feedback"])
    async def read_page(
        session_id: str,
        request: Request,
        response: Response,
        ids: list[str] = Query(alias="responseId", min_length=1, max_length=50),
    ) -> dict[str, _Result]:
        """Read up to 50 owned responses for a restored transcript in one call."""
        key = _key(runtime, request, ids[0], session_id)
        states = await _perform(
            "feedback.read", runtime.store.read_many(key.agent, key.owner, tuple(ids))
        )
        response.headers["Cache-Control"] = "no-store"
        return {
            rid: _Result(
                form=form,
                vote=state.vote,
                revision=state.revision,
                expiresAt=state.expires_at,
            )
            for rid, state in states.items()
        }

    @router.get(_PATH, tags=["Feedback"])
    async def read_feedback(
        response_id: str,
        request: Request,
        response: Response,
        session: str = Query(alias="sessionId", min_length=1),
    ) -> _Result:
        """Read form defaults, Unix expiry and the current caller's vote."""
        key = _key(runtime, request, response_id, session)
        state = await _perform("feedback.read", runtime.store.read(key))
        return _result(response, form, state)

    @router.put(
        _PATH,
        tags=["Feedback"],
        openapi_extra={
            "requestBody": {
                "required": True,
                "content": {"application/json": {"schema": Vote.model_json_schema()}},
            }
        },
    )
    async def put_feedback(
        response_id: str,
        request: Request,
        response: Response,
        session: str = Query(alias="sessionId", min_length=1),
        if_match: str | None = Header(None),
    ) -> _Result:
        """Replace a vote using stable codes. Omitted optional fields are cleared."""
        key = _key(runtime, request, response_id, session)
        vote = form.validate_vote(await read_json(request))
        state = await _perform(
            "feedback.put", runtime.hooks.mutate(key, vote, _revision(if_match))
        )
        return _result(response, form, state)

    @router.delete(_PATH, tags=["Feedback"], status_code=204)
    async def withdraw_feedback(
        response_id: str,
        request: Request,
        session: str = Query(alias="sessionId", min_length=1),
        if_match: str | None = Header(None),
    ) -> Response:
        """Withdraw the caller's vote and remove any associated text."""
        key = _key(runtime, request, response_id, session)
        state = await _perform(
            "feedback.delete", runtime.hooks.mutate(key, None, _revision(if_match))
        )
        return Response(status_code=204, headers={"ETag": f'"{state.revision}"'})


class _Review(BaseModel):
    model_config = ConfigDict(strict=True, extra="forbid")
    revision: int = Field(ge=1, le=2**63 - 1)
    reviewed: bool


class _Row(BaseModel):
    responseId: str
    revision: int
    updatedAt: int
    reviewed: bool
    vote: Vote


class _Inbox(BaseModel):
    items: list[_Row]
    nextCursor: str | None
    eligible: int
    positive: int
    negative: int
    pending: int


def _audience(runtime: FeedbackRuntime, request: Request) -> str:
    """Only a trusted boolean claim grants review of authenticated agent traffic."""
    _same_origin(request)
    principal = principal_for(request)
    if principal.user_id == ANONYMOUS_USER_ID:
        browser = runtime.browser_audience()
        if browser:
            return browser
    elif principal.claims.get("harnest:feedback:review") is True:
        return ""
    raise HTTPException(403, "Feedback reviewer permission required")


def _cursor(value: str | None) -> tuple[int, str] | None:
    """Validate the page boundary independently of the authenticated scope."""
    if value is None:
        return None
    if not re.fullmatch(r"[0-9]{1,18}:[A-Za-z0-9._~-]{1,256}", value):
        raise HTTPException(422, "Invalid feedback cursor")
    timestamp, response = value.split(":", 1)
    return int(timestamp), response


def _mount_inbox(
    router: Any,
    runtime: FeedbackRuntime,
    store: FeedbackInbox,
    read_json: Callable[[Request], Awaitable[dict[str, Any]]],
) -> None:
    """Expose reviewer tools only for stores implementing the inbox contract."""
    path = "/feedback/inbox"

    @router.head(path, tags=["Feedback"], status_code=204)
    async def access(request: Request) -> Response:
        """Allow clients to discover access without retrieving any votes."""
        _audience(runtime, request)
        return Response(status_code=204, headers={"Cache-Control": "no-store"})

    @router.get(path, tags=["Feedback"])
    async def inbox(
        request: Request,
        response: Response,
        rating: Literal["positive", "negative"] | None = None,
        reason: str | None = Query(None, pattern=r"^[a-z][a-z0-9_-]{0,63}$"),
        reviewed: bool | None = None,
        since: int | None = Query(None, ge=0, le=2**63 - 1),
        until: int | None = Query(None, ge=0, le=2**63 - 1),
        cursor: str | None = None,
        limit: int = Query(25, ge=1, le=100),
    ) -> _Inbox:
        """Filter votes within a completion window and return cohort totals."""
        audience = _audience(runtime, request)
        if since is not None and until is not None and since >= until:
            raise HTTPException(422, "Invalid completion window")
        page = await _perform(
            "feedback.read",
            store.inbox(
                FeedbackQuery(
                    runtime.agent,
                    audience,
                    rating,
                    reason,
                    reviewed,
                    since,
                    until,
                    _cursor(cursor),
                    limit,
                )
            ),
        )
        response.headers["Cache-Control"] = "no-store"
        items = [
            _Row(
                responseId=row.response_id,
                revision=row.revision,
                updatedAt=row.updated_at,
                reviewed=row.reviewed,
                vote=row.vote,
            )
            for row in page.items
        ]
        next_cursor = (
            f"{items[-1].updatedAt}:{items[-1].responseId}"
            if page.more and items
            else None
        )
        return _Inbox(
            items=items,
            nextCursor=next_cursor,
            eligible=page.eligible,
            positive=page.positive,
            negative=page.negative,
            pending=page.pending,
        )

    @router.put(
        path + "/{response_id}",
        tags=["Feedback"],
        status_code=204,
        openapi_extra={
            "requestBody": {
                "required": True,
                "content": {
                    "application/json": {"schema": _Review.model_json_schema()}
                },
            }
        },
    )
    async def review(request: Request, response_id: str) -> Response:
        """Acknowledge or reopen a specific vote without modifying user feedback."""
        audience = _audience(runtime, request)
        try:
            change = _Review.model_validate(await read_json(request))
        except ValidationError:
            raise HTTPException(422, "Invalid review fields") from None
        await _perform(
            "feedback.review",
            store.review(
                runtime.agent, audience, response_id, change.revision, change.reviewed
            ),
        )
        return Response(status_code=204, headers={"Cache-Control": "no-store"})

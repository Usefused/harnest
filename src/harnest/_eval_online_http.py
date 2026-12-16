"""Serve payload-free online evaluation summaries to authorized reviewers."""

from __future__ import annotations

from typing import Any
from fastapi import HTTPException, Query, Request, Response

from ._eval_online_runtime import OnlineRuntime
from ._eval_online_types import EvaluationPage, SelectionMode
from .runtime_auth import ANONYMOUS_USER_ID, principal_for


def _authorize(request: Request) -> None:
    """Require a verified review claim even when the public agent card advertises scores."""
    principal = principal_for(request)
    if (
        principal.user_id == ANONYMOUS_USER_ID
        or principal.claims.get("harnest:evals:review") is not True
    ):
        raise HTTPException(403, "Evaluation reviewer permission required")


def mount_online(router: Any, online: OnlineRuntime | None) -> None:
    """Expose aggregate coverage and bounded keyset pages, never capture records."""
    if online is None or not online.stores:
        return
    path = "/evaluations/online"

    @router.head(path, tags=["Evaluations"], status_code=204)
    async def access(request: Request) -> Response:
        """Check authorization without reading production data."""
        _authorize(request)
        return Response(status_code=204, headers={"Cache-Control": "no-store"})

    # Review permission covers the assignment, never its retained customer evidence.
    @router.get(
        path,
        tags=["Evaluations"],
        response_model_exclude={
            "items": {"__all__": {"assignment": {"evidence"}, "capture": True}}
        },
    )
    async def results(
        request: Request,
        response: Response,
        configuration: str | None = Query(None, max_length=96),
        policy_version: str | None = Query(None, max_length=96),
        revision: str | None = Query(None, max_length=96),
        reason: str | None = Query(None, max_length=96),
        mode: SelectionMode | None = None,
        cursor: str | None = Query(None, max_length=280),
        limit: int = Query(25, ge=1, le=100),
    ) -> EvaluationPage:
        """Filter by revision and selection without revealing raw model content."""
        _authorize(request)
        response.headers["Cache-Control"] = "no-store"
        response.headers["X-Harnest-Online-Dropped"] = str(online.dropped)
        counts = online.dispatch.counters()
        if configuration:
            counts = {configuration: counts.get(configuration, {})}
        for key in ("offered", "admitted", "skipped", "failed", "persisted"):
            response.headers[f"X-Harnest-Online-{key}"] = str(
                sum(row.get(key, 0) for row in counts.values())
            )
        try:
            store = (
                online.stores.get(configuration)
                if configuration
                else next(iter(online.stores.values()))
            )
            if store is None:
                raise ValueError("unknown configuration")
            filters = {}
            if configuration:
                filters["configuration"] = configuration
            if policy_version:
                filters["policy_version"] = policy_version
            page = await store.evaluations(
                online.agent,
                revision=revision,
                reason=reason,
                mode=mode,
                cursor=cursor,
                limit=limit,
                **filters,
            )
            return page.model_copy(update={"configurations": tuple(online.stores)})
        except ValueError:
            raise HTTPException(422, "Invalid evaluation query") from None
        except Exception:
            raise HTTPException(503, "Online evaluation unavailable") from None

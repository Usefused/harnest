"""Optional interactive continuation HTTP routes (/approvals and /client-tools)."""

from __future__ import annotations

import asyncio
from typing import TYPE_CHECKING, Any, Mapping

from fastapi import HTTPException
from starlette.requests import Request

from ..runtime_auth import principal_for
from ..runtime_continuation import (
    completed_payload,
    json_client_requires_action,
    json_requires_action,
    next_non_event,
)
from ..runtime_contract import require_customer_facing_output
from .context import HttpContext

if TYPE_CHECKING:
    from ..agent.approval import ApprovalEnforcementError


async def _deny_approval(coordinator: Any, pending: Any) -> dict[str, str]:
    """Cache a denied response so subsequent polls observe the same outcome."""

    await coordinator.record_response(
        {
            "id": pending.call_id,
            "sessionId": pending.session_id,
            "status": "denied",
            "outputText": "",
            "output": [],
            "metadata": {},
            "approvalId": pending.id,
        },
        response_id=pending.call_id,
        user_id=pending.user_id,
        session_id=pending.session_id,
    )
    return {"id": pending.id, "status": "denied"}


async def _unfinished_approval(
    coordinator: Any,
    pending: Any,
    decision: str,
    error: ApprovalEnforcementError | None = None,
) -> dict[str, str]:
    """Report a denial that ended the run, or had no run to continue, as denied."""

    # Defer approval exception import until an approval denial/error path runs.
    if decision == "deny" and error is None:
        return await _deny_approval(coordinator, pending)
    if decision == "deny":
        from ..agent.approval import ApprovalDenied

        if isinstance(error, ApprovalDenied):
            return await _deny_approval(coordinator, pending)
    detail = "Approval execution is unavailable" if error is None else str(error)
    raise HTTPException(status_code=409, detail=detail) from error


async def _record_approval_outcome(
    ctx: HttpContext, pending: Any, kind: str, value: Any
) -> dict[str, Any]:
    """Translate one resumed approval boundary into the public HTTP response shape."""

    if kind == "approval":
        required = json_requires_action(
            value,
            response_id=pending.call_id,
            session_id=pending.session_id,
        )
        required["approvalId"] = value.id
        return await ctx.coordinator.record_response(
            required,
            response_id=pending.call_id,
            user_id=pending.user_id,
            session_id=pending.session_id,
        )
    if kind == "client_tool":
        required = json_client_requires_action(
            value,
            response_id=pending.call_id,
            session_id=pending.session_id,
        )
        return await ctx.coordinator.record_response(
            required,
            response_id=pending.call_id,
            user_id=pending.user_id,
            session_id=pending.session_id,
        )
    if kind == "error":
        raise value
    if kind != "result":
        raise RuntimeError("unexpected approval run notification")
    require_customer_facing_output(value.text, value.result)
    completed = completed_payload(
        response_id=pending.call_id,
        session_id=value.session_id,
        sequence=0,
        events=value.events,
        text=value.text,
        metadata=value.metadata,
        result=value.result,
    )
    completed.pop("type")
    completed.pop("sequence")
    completed["id"] = completed.pop("responseId")
    completed["approvalId"] = pending.id
    return await ctx.coordinator.record_response(
        completed,
        response_id=pending.call_id,
        user_id=pending.user_id,
        session_id=pending.session_id,
    )


async def _resume_local_approval(
    ctx: HttpContext, approval_id: str, decision: str, request: Request
) -> Any:
    """Continue an in-memory approval using the original live coroutine."""

    # Defer approval/SSE imports so servers that never hit /approvals stay lean.
    from ..agent.approval import (
        ApprovalDenied,
        ApprovalEnforcementError,
        ApprovalExpired,
    )
    from ..runtime_sse import commit_approval_decision, resume_approval_run

    pending = commit_approval_decision(
        ctx.approvals,
        approval_id,
        user_id=principal_for(request).user_id,
        decision=decision,
    )
    approval_run = ctx.approvals.run_for(pending)
    if approval_run is None:
        return await _unfinished_approval(ctx.coordinator, pending, decision)
    try:
        kind, value = await resume_approval_run(
            ctx.approvals,
            pending,
            approval_run,
            semaphore=ctx.semaphore,
            request_timeout=ctx.request_timeout,
            decision=decision,
        )
        return await _record_approval_outcome(ctx, pending, kind, value)
    except asyncio.CancelledError:
        ctx.approvals.cancel_run(approval_run)
        raise
    except (ApprovalDenied, ApprovalExpired, ApprovalEnforcementError) as exc:
        return await _unfinished_approval(ctx.coordinator, pending, decision, exc)
    except asyncio.TimeoutError as exc:
        ctx.approvals.cancel_run(approval_run)
        raise HTTPException(status_code=504, detail="Response timed out") from exc


async def _resume_local_client_tool(
    ctx: HttpContext, tool_request_id: str, output: Any, request: Request
) -> Any:
    """Deliver a client-tool result to an in-memory suspended run."""

    # Defer client-tool/SSE imports so servers that never hit /client-tools stay lean.
    from ..client_tool import ClientToolError
    from ..runtime_sse import resumed_action_payload

    try:
        pending = await ctx.client_tools.submit(
            tool_request_id,
            user_id=principal_for(request).user_id,
            output=output,
        )
    except KeyError as exc:
        raise HTTPException(
            status_code=404, detail="Client tool request not found"
        ) from exc
    except ClientToolError as exc:
        raise HTTPException(status_code=409, detail=str(exc)) from exc
    try:
        deadline = asyncio.get_running_loop().time() + ctx.request_timeout
        async with ctx.semaphore:
            kind, value = await next_non_event(pending.run, deadline=deadline)
        result = resumed_action_payload(
            kind,
            value,
            response_id=pending.call_id,
            session_id=pending.session_id,
            client_tool_id=pending.id,
        )
        return await ctx.coordinator.record_response(
            result,
            response_id=pending.call_id,
            user_id=pending.user_id,
            session_id=pending.session_id,
        )
    except asyncio.TimeoutError as exc:
        ctx.approvals.cancel_run(pending.run)
        raise HTTPException(status_code=504, detail="Response timed out") from exc


class ContinuationsRoutes:
    """Mount interactive approval decision and client-tool result endpoints."""

    name = "continuations"

    def is_enabled(self, ctx: HttpContext) -> bool:
        """Mount continuation routes only when interactive continuations are enabled."""

        return ctx.continuations_enabled

    def endpoints(self, ctx: HttpContext) -> Mapping[str, str]:
        """Advertise interactive approval and client-tool resume paths."""

        del ctx
        return {
            "approvals": "/approvals/{approvalId}",
            "clientTools": "/client-tools/{requestId}",
        }

    def metadata(self, ctx: HttpContext) -> Mapping[str, Any]:
        """Expose no extra top-level metadata on /agent."""

        del ctx
        return {}

    def mount(self, router: Any, ctx: HttpContext) -> None:
        """Register /client-tools/{tool_request_id} and /approvals/{approval_id}."""

        @router.post("/client-tools/{tool_request_id}")
        async def submit_client_tool(tool_request_id: str, request: Request) -> Any:
            """Resume the suspended run owning one client-tool request."""

            payload = await ctx.read_json(request)
            if set(payload) != {"output"}:
                raise HTTPException(
                    status_code=400, detail="Expected client tool output"
                )
            # Route durable IDs lazily so non-durable servers never import durable actions.
            if tool_request_id.startswith("dur_"):
                from .. import runtime_durable_actions as actions

                return await actions.answer(
                    ctx.coordinator,
                    principal_for(request).user_id,
                    tool_request_id,
                    payload["output"],
                    "client_tool",
                )
            return await _resume_local_client_tool(
                ctx, tool_request_id, payload["output"], request
            )

        @router.post("/approvals/{approval_id}")
        async def decide_approval(approval_id: str, request: Request) -> Any:
            """Record one approval decision and resume its exact suspended run."""

            from ..runtime_sse import parse_approval_decision

            payload = await ctx.read_json(request)
            decision = parse_approval_decision(payload)
            # Route durable IDs lazily so non-durable servers never import durable actions.
            if approval_id.startswith("dur_"):
                from .. import runtime_durable_actions as actions

                return await actions.answer(
                    ctx.coordinator,
                    principal_for(request).user_id,
                    approval_id,
                    decision,
                    "approval",
                )
            return await _resume_local_approval(ctx, approval_id, decision, request)

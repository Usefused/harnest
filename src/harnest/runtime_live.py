"""WebSocket framing and continuation handling for the neutral live API."""

from __future__ import annotations

import asyncio
from dataclasses import dataclass, field
import json
from typing import Any, Mapping
import uuid

from pydantic import ValidationError
from starlette.exceptions import HTTPException
from starlette.websockets import WebSocketDisconnect

from .agent.approval import (
    ApprovalDenied,
    ApprovalEnforcementError,
    ApprovalRun,
    InMemoryApprovalStore,
    PendingApproval,
)
from .client_tool import (
    ClientToolError,
    InMemoryClientToolStore,
)
from .logging import get_logger
from .runtime_continuation import (
    client_requires_action_payload,
    completed_payload,
    external_in_progress_payload,
    next_run_boundary,
    requires_action_payload,
    start_approval_run,
)
from .runtime_contract import (
    InvocationResult,
    RuntimeDriver,
    RuntimeEvent,
    SessionRecord,
    require_customer_facing_output,
)
from .runtime_sse import approval_payload, client_tool_payload, stream_frame
from .response_status import InMemoryResponseStatusStore
from .server_config import format_byte_size


_AUDIT = get_logger("live.audit")


class LiveResponseCancelled(RuntimeError):
    """Stop one active live response without closing its caller-owned socket."""


class LiveSessionClosed(RuntimeError):
    """Stop one active response because its caller closed the live session."""


class LiveProtocolError(RuntimeError):
    """Reject a frame that cannot apply to the active live response."""


@dataclass(frozen=True, slots=True)
class _DurableLiveResult:
    """Carry a persisted durable completion payload back through the live loop."""

    durable: Any


@dataclass(slots=True)
class LiveStreamState:
    """Retain sequence progress so mid-stream errors keep the wire contract."""

    events: list[RuntimeEvent] = field(default_factory=list)
    sequence: int = 1
    pending_approval: Any | None = field(default=None, repr=False)
    approval_decision_received: bool = field(default=False, repr=False)
    pending_client_tool: Any | None = field(default=None, repr=False)
    client_tool_result_received: bool = field(default=False, repr=False)
    pending_external: Any | None = field(default=None, repr=False)


def _is_durable_action(pending: Any) -> bool:
    """Report whether a pending approval or client tool is backed by durable storage."""

    action_id = getattr(pending, "id", None)
    return isinstance(action_id, str) and action_id.startswith("dur_")


def _durable_runtime(external_continuations: Any | None) -> Any | None:
    """Resolve the process-local durable run owner when durability is attached."""

    runtime = getattr(external_continuations, "run_owner", None)
    # Require durable records before routing any dur_ action away from memory stores.
    if runtime is None or getattr(runtime, "_records", None) is None:
        return None
    return runtime


async def _deliver_durable_live_action(
    external_continuations: Any | None,
    *,
    user_id: str,
    action_id: str,
    value: Any,
    action: str,
) -> tuple[Any, Any]:
    """Commit one owner-scoped durable approval or client-tool answer from a live socket."""

    from ._wake import deliver

    runtime = _durable_runtime(external_continuations)
    if runtime is None:
        if action == "client_tool":
            raise ClientToolError("Client tool request not found")
        raise KeyError("approval not found")
    try:
        row = await deliver(
            runtime._records,
            runtime._application_id,
            user_id,
            "",
            action_id,
            value,
            action=action,
        )
    except ValueError as exc:
        raise ClientToolError("Invalid client tool result") from exc
    if row is None:
        if action == "client_tool":
            raise ClientToolError("Client tool request is no longer pending")
        raise ApprovalEnforcementError("approval is no longer pending")
    return runtime, row


async def _read_durable_wait_boundary(
    runtime: Any, scope: Any, action_id: str
) -> tuple[str, Any] | None:
    """Load the public prompt for a newly parked durable approval or client tool."""

    from ._record_checkpoints import digest
    from ._wake import boundary

    lookup = digest(scope.application_id, scope.user_id, action_id)
    ref = await runtime._records.get_record("wait_lookup", lookup)
    if ref is None:
        return None
    row = await runtime._records.get_record(ref.value["kind"], ref.value["key"])
    if (
        row is None
        or row.value["session"] != scope.session_id
        or row.value["run"] != scope.run_id
    ):
        return None
    # A consumed wait belongs to a run that is already transitioning back to running.
    if "payload" in row.value:
        return None
    return boundary(row.value)


async def _read_durable_live_boundary(
    runtime: Any, scope: Any, *, answered_id: str
) -> tuple[str, Any] | None:
    """Inspect a resumed durable checkpoint for the next live boundary or terminal state."""

    from .checkpoint import get_durable_run_result
    from .external_continuation import PendingExternalContinuation

    run = await runtime._checkpoints.get_run(scope=scope)
    if run is None:
        return ("error", RuntimeError("Durable response not found"))
    if run.status == "running":
        return None
    if run.status == "waiting":
        return await _read_waiting_durable_boundary(
            runtime, scope, run.pending_action, answered_id=answered_id,
            pending_external_cls=PendingExternalContinuation,
        )
    if run.status == "completed":
        durable = await get_durable_run_result(runtime._checkpoints, scope=scope)
        if durable is None:
            return ("error", RuntimeError("Durable response unavailable"))
        return ("durable_result", _DurableLiveResult(durable))
    if run.status == "cancelled":
        return ("error", LiveResponseCancelled())
    return ("error", RuntimeError("Invocation failed"))


async def _read_waiting_durable_boundary(
    runtime: Any,
    scope: Any,
    pending_action: Any,
    *,
    answered_id: str,
    pending_external_cls: Any,
) -> tuple[str, Any] | None:
    """Translate a waiting durable checkpoint into a live suspension or wake retry."""

    if pending_action is None:
        return None
    # If recovery has not claimed the answered wait yet, wake again before re-polling.
    if pending_action.action_id == answered_id:
        await runtime.wake_due()
        return None
    if pending_action.type == "external_continuation":
        return (
            "external_continuation",
            pending_external_cls(pending_action.action_id, pending_action.capability),
        )
    return await _read_durable_wait_boundary(runtime, scope, pending_action.action_id)


async def _poll_durable_live_boundary(
    runtime: Any, scope: Any, *, answered_id: str, deadline: float
) -> tuple[str, Any]:
    """Wait until a resumed durable run reaches its next wait or terminal state."""

    while True:
        boundary = await _read_durable_live_boundary(
            runtime, scope, answered_id=answered_id
        )
        if boundary is not None:
            return boundary
        if asyncio.get_running_loop().time() >= deadline:
            raise asyncio.TimeoutError
        await asyncio.sleep(0.02)


async def _await_durable_live_boundary(
    run: ApprovalRun,
    runtime: Any,
    *,
    user_id: str,
    session_id: str,
    response_id: str,
    action_id: str,
    action: str,
    row: Any,
    deadline: float,
) -> None:
    """Wake a parked durable run and forward its next boundary onto the live queue."""

    from ._wake import rejected
    from .checkpoint import RunScope

    try:
        await runtime.wake_due()
        # An end_run denial closes the durable wait without re-entering the framework.
        if action == "approval" and rejected(row.value):
            run.notifications.put_nowait(("error", ApprovalDenied("approval was denied")))
            return
        scope = RunScope(runtime._application_id, user_id, session_id, response_id)
        boundary = await _poll_durable_live_boundary(
            runtime, scope, answered_id=action_id, deadline=deadline
        )
        run.notifications.put_nowait(boundary)
    except asyncio.CancelledError:
        raise
    except BaseException as exc:
        run.notifications.put_nowait(("error", exc))


def _start_durable_live_resume(
    run: ApprovalRun,
    runtime: Any,
    *,
    user_id: str,
    session_id: str,
    response_id: str,
    action_id: str,
    action: str,
    row: Any,
    deadline: float,
) -> None:
    """Attach durable resume tracking to run.task so socket cancellation cleans it up."""

    run.task = asyncio.create_task(
        _await_durable_live_boundary(
            run,
            runtime,
            user_id=user_id,
            session_id=session_id,
            response_id=response_id,
            action_id=action_id,
            action=action,
            row=row,
            deadline=deadline,
        )
    )


def _durable_completed_payload(
    durable: Any,
    *,
    response_id: str,
    session_id: str,
    sequence: int,
    request_id: str | None,
) -> dict[str, Any]:
    """Adapt a persisted DurableRunResult to the live response.completed wire frame."""

    completed = durable.completed_payload(response_id, session_id)
    completed.pop("id", None)
    completed["type"] = "response.completed"
    completed["sequence"] = sequence
    completed["responseId"] = response_id
    if request_id is not None:
        completed["requestId"] = request_id
    return completed


async def _consume_live_run(
    websocket: Any,
    run: ApprovalRun,
    state: LiveStreamState,
    *,
    inbound_frames: asyncio.Queue[Any],
    client_tools: InMemoryClientToolStore,
    response_statuses: InMemoryResponseStatusStore,
    external_continuations: Any | None,
    deadline: float,
    request_timeout: float,
    response_id: str,
    session_id: str,
    request_id: str | None,
) -> InvocationResult | _DurableLiveResult | None:
    """Forward run boundaries until the live response completes or suspends."""

    active_deadline = deadline
    while True:
        kind, value = await _next_live_boundary(
            run, _live_boundary_deadline(state, active_deadline)
        )
        active_deadline = _advance_live_deadline(
            state,
            boundary_kind=kind,
            current=active_deadline,
            request_timeout=request_timeout,
        )
        _clear_resolved_approval(state, boundary_kind=kind)
        if kind == "event":
            await _forward_live_event(
                websocket,
                value,
                state,
                response_id=response_id,
                session_id=session_id,
                request_id=request_id,
            )
            continue
        if kind == "approval":
            await _send_pending_approval(
                websocket,
                value,
                state,
                response_statuses=response_statuses,
                response_id=response_id,
                session_id=session_id,
                request_id=request_id,
                user_id=run.user_id,
            )
            continue
        if kind == "external_continuation":
            state.pending_external = value
            status = external_in_progress_payload(
                value,
                response_id=response_id,
                session_id=session_id,
                sequence=state.sequence,
                request_id=request_id,
            )
            response_statuses.record(
                response_id=response_id,
                user_id=run.user_id,
                session_id=session_id,
                payload=status,
            )
            await websocket.send_json(status)
            state.sequence += 1
            continue
        if kind == "client_tool":
            await _consume_client_tool(
                websocket,
                value,
                state,
                run=run,
                inbound_frames=inbound_frames,
                client_tools=client_tools,
                response_statuses=response_statuses,
                external_continuations=external_continuations,
                deadline=active_deadline,
                response_id=response_id,
                session_id=session_id,
                request_id=request_id,
            )
            state.sequence += 1
            continue
        if kind == "error":
            raise value
        if kind in {"result", "durable_result"}:
            return value
        raise RuntimeError("unexpected approval run notification")


def _live_boundary_deadline(
    state: LiveStreamState, deadline: float
) -> float | None:
    """Suspend transport timeout while external work owns forward progress."""

    return None if state.pending_external is not None else deadline


def _advance_live_deadline(
    state: LiveStreamState,
    *,
    boundary_kind: str,
    current: float,
    request_timeout: float,
) -> float:
    """Give resumed work a fresh timeout after an unbounded external wait."""

    if state.pending_external is None or boundary_kind == "external_continuation":
        return current
    state.pending_external = None
    return asyncio.get_running_loop().time() + request_timeout


async def _next_live_boundary(
    run: ApprovalRun, deadline: float | None
) -> tuple[str, Any]:
    """Wait only for the invocation's remaining transport timeout."""

    if deadline is None:
        return await run.notifications.get()
    remaining = deadline - asyncio.get_running_loop().time()
    if remaining <= 0:
        raise asyncio.TimeoutError
    return await next_run_boundary(run, timeout=remaining)


def _clear_resolved_approval(
    state: LiveStreamState, *, boundary_kind: str
) -> None:
    """Release stale approval routing once resumed execution advances."""

    if boundary_kind != "approval" and state.pending_approval is not None:
        state.pending_approval = None
        state.approval_decision_received = False


async def _forward_live_event(
    websocket: Any,
    event: RuntimeEvent,
    state: LiveStreamState,
    *,
    response_id: str,
    session_id: str,
    request_id: str | None,
) -> None:
    """Send one public incremental event and advance its wire sequence."""

    state.events.append(event)
    normalized = stream_frame(
        event,
        sequence=state.sequence,
        response_id=response_id,
        session_id=session_id,
        request_id=request_id,
    )
    if normalized is not None:
        await websocket.send_json(normalized[1])
        state.sequence += 1


async def _send_pending_approval(
    websocket: Any,
    pending: PendingApproval,
    state: LiveStreamState,
    *,
    response_statuses: InMemoryResponseStatusStore,
    response_id: str,
    session_id: str,
    request_id: str | None,
    user_id: str,
) -> None:
    """Publish one approval suspension and retain its pollable status."""

    state.pending_approval = pending
    state.approval_decision_received = False
    await _send_live_suspension(
        websocket,
        "approval",
        pending,
        response_id=response_id,
        session_id=session_id,
        sequence=state.sequence,
        request_id=request_id,
    )
    response_statuses.record(
        response_id=response_id,
        user_id=user_id,
        session_id=session_id,
        payload=requires_action_payload(
            pending,
            response_id=response_id,
            session_id=session_id,
            sequence=state.sequence + 1,
            request_id=request_id,
        ),
    )
    state.sequence += 2


async def _consume_client_tool(
    websocket: Any,
    pending: Any,
    state: LiveStreamState,
    *,
    run: ApprovalRun,
    inbound_frames: asyncio.Queue[Any],
    client_tools: InMemoryClientToolStore,
    response_statuses: InMemoryResponseStatusStore,
    external_continuations: Any | None,
    deadline: float,
    response_id: str,
    session_id: str,
    request_id: str | None,
) -> None:
    """Publish and resolve one caller-owned client tool on the live socket."""

    state.pending_client_tool = pending
    state.client_tool_result_received = False
    response_statuses.record(
        response_id=response_id,
        user_id=run.user_id,
        session_id=session_id,
        payload=client_requires_action_payload(
            pending,
            response_id=response_id,
            session_id=session_id,
            sequence=state.sequence,
        ),
    )
    try:
        await websocket.send_json(
            client_tool_payload(
                pending,
                response_id=response_id,
                session_id=session_id,
                sequence=state.sequence,
                request_id=request_id,
            )
        )
        received, output = await _client_tool_result(
            pending, inbound_frames, deadline=deadline
        )
        if received:
            if _is_durable_action(pending):
                runtime, row = await _deliver_durable_live_action(
                    external_continuations,
                    user_id=run.user_id,
                    action_id=pending.id,
                    value=output,
                    action="client_tool",
                )
                _start_durable_live_resume(
                    run,
                    runtime,
                    user_id=run.user_id,
                    session_id=session_id,
                    response_id=response_id,
                    action_id=pending.id,
                    action="client_tool",
                    row=row,
                    deadline=deadline,
                )
            else:
                await client_tools.submit(
                    pending.id, user_id=pending.user_id, output=output
                )
    finally:
        state.pending_client_tool = None
        state.client_tool_result_received = False
        _discard_stale_client_results(inbound_frames)


async def _client_tool_result(
    pending: Any,
    inbound_frames: asyncio.Queue[Any],
    *,
    deadline: float,
) -> tuple[bool, Any]:
    """Wait for this socket's client result, or stop once the tool has ended.

    The tool's own ``timeout_seconds``, a cancelled run, or a result submitted
    over HTTP finishes ``pending.future`` without a frame from this socket. The
    run then reports what happened through its notifications, so the transport
    must go back to reading them instead of staying silent until the request
    deadline.
    """

    remaining = deadline - asyncio.get_running_loop().time()
    if remaining <= 0:
        raise asyncio.TimeoutError
    # Durable client tools have no in-memory future; wait directly for the socket frame.
    if _is_durable_action(pending):
        return True, await asyncio.wait_for(inbound_frames.get(), timeout=remaining)
    receive = asyncio.create_task(inbound_frames.get())
    try:
        done, _ = await asyncio.wait(
            {receive, pending.future},
            timeout=remaining,
            return_when=asyncio.FIRST_COMPLETED,
        )
    finally:
        if not receive.done():
            await _settle_cancelled_task(receive)
    if pending.future.done():
        # The run's outcome wins over a frame that raced the tool's end; that
        # frame belongs to a request the store has already closed.
        return False, None
    if receive in done:
        return True, receive.result()
    raise asyncio.TimeoutError


def _discard_stale_client_results(inbound_frames: asyncio.Queue[Any]) -> None:
    """Drop results queued for an ended tool so none reach the next client tool."""

    while not inbound_frames.empty():
        inbound_frames.get_nowait()


async def _send_live_suspension(
    websocket: Any,
    kind: str,
    value: Any,
    *,
    response_id: str,
    session_id: str,
    sequence: int,
    request_id: str | None,
) -> None:
    """Render terminal live boundaries while keeping the consume loop bounded."""

    if kind == "external_continuation":
        await websocket.send_json(
            external_in_progress_payload(
                value,
                response_id=response_id,
                session_id=session_id,
                sequence=sequence,
                request_id=request_id,
            )
        )
        return
    await websocket.send_json(
        approval_payload(
            value,
            response_id=response_id,
            session_id=session_id,
            sequence=sequence,
            request_id=request_id,
        )
    )
    await websocket.send_json(
        requires_action_payload(
            value,
            response_id=response_id,
            session_id=session_id,
            sequence=sequence + 1,
            request_id=request_id,
        )
    )


def _live_client_tool_result(frame: Any, request_id: str) -> Any:
    """Validate that a browser result answers the currently pending tool."""

    if (
        not isinstance(frame, dict)
        or set(frame) != {"type", "requestId", "output"}
        or frame.get("type") != "client_tool.result"
        or frame.get("requestId") != request_id
    ):
        raise ClientToolError(
            "Expected client_tool.result for the pending client tool request"
        )
    return frame["output"]


def _live_approval_decision(
    frame: Any, *, response_id: str, approval_id: str
) -> str:
    """Validate a decision against both active response and approval identities."""

    if (
        not isinstance(frame, dict)
        or set(frame) != {"type", "responseId", "approvalId", "decision"}
        or frame.get("type") != "approval.decision"
        or frame.get("responseId") != response_id
        or frame.get("approvalId") != approval_id
        or frame.get("decision") not in {"approve", "deny"}
    ):
        raise LiveProtocolError("Invalid approval.decision frame")
    return frame["decision"]


def _approval_resolved_payload(
    *,
    response_id: str,
    session_id: str,
    approval_id: str,
    decision: str,
    sequence: int,
) -> dict[str, Any]:
    """Acknowledge a committed decision before resumed execution emits output."""

    return {
        "type": "approval.resolved",
        "sequence": sequence,
        "responseId": response_id,
        "sessionId": session_id,
        "approvalId": approval_id,
        "decision": decision,
    }


def _cancelled_payload(
    *,
    response_id: str,
    session_id: str,
    sequence: int,
    metadata: Mapping[str, Any],
    request_id: str | None,
) -> dict[str, Any]:
    """Return a terminal cancellation without claiming partial text was committed."""

    payload: dict[str, Any] = {
        "type": "response.completed",
        "sequence": sequence,
        "responseId": response_id,
        "sessionId": session_id,
        "status": "cancelled",
        "outputText": "",
        "output": [],
        "metadata": dict(metadata),
    }
    if request_id is not None:
        payload["requestId"] = request_id
    return payload


def _record_live_cancellation(
    statuses: InMemoryResponseStatusStore,
    *,
    response_id: str,
    session: SessionRecord,
    state: LiveStreamState,
    metadata: Mapping[str, Any],
    request_id: str | None,
) -> dict[str, Any]:
    """Publish one terminal cancellation for polling and optional live delivery."""

    cancelled = _cancelled_payload(
        response_id=response_id,
        session_id=session.id,
        sequence=state.sequence,
        metadata=metadata,
        request_id=request_id,
    )
    statuses.record(
        response_id=response_id,
        user_id=session.user_id,
        session_id=session.id,
        payload=cancelled,
    )
    return cancelled


def _record_transport_loss(
    statuses: InMemoryResponseStatusStore,
    *,
    response_id: str,
    session: SessionRecord,
    state: LiveStreamState,
    metadata: Mapping[str, Any],
    request_id: str | None,
) -> None:
    """Keep durable external waits pollable after their live socket disappears."""

    if state.pending_external is not None:
        return
    _record_live_cancellation(
        statuses,
        response_id=response_id,
        session=session,
        state=state,
        metadata=metadata,
        request_id=request_id,
    )


def _route_live_approval(
    frame: Any,
    *,
    approval: Any,
    response_id: str,
    state: LiveStreamState,
    approval_store: InMemoryApprovalStore,
    user_id: str,
) -> tuple[Any, str]:
    """Validate and stage one pending live approval decision for memory or durable delivery."""

    if state.approval_decision_received:
        raise ApprovalEnforcementError("approval decision was already submitted")
    decision = _live_approval_decision(
        frame, response_id=response_id, approval_id=approval.id
    )
    # Durable approvals are delivered asynchronously through durable storage.
    committed = (
        approval
        if _is_durable_action(approval)
        else approval_store.decide(
            approval.id,
            user_id=user_id,
            decision=decision,
            deliver=False,
        )
    )
    state.approval_decision_received = True
    return committed, decision


def _route_active_frame(
    frame: Any,
    *,
    response_id: str,
    state: LiveStreamState,
    inbound_frames: asyncio.Queue[Any],
    approval_store: InMemoryApprovalStore,
    user_id: str,
) -> tuple[Any, str] | None:
    """Route one active-response frame without allowing stale cancellation."""

    if frame == {"type": "session.close"}:
        raise LiveSessionClosed
    if isinstance(frame, dict) and frame.get("type") == "response.cancel":
        if (
            set(frame) != {"type", "responseId"}
            or frame.get("responseId") != response_id
        ):
            _audit_live_cancel("failed")
            raise LiveProtocolError("Invalid response.cancel frame")
        raise LiveResponseCancelled
    approval = state.pending_approval
    if approval is not None:
        return _route_live_approval(
            frame,
            approval=approval,
            response_id=response_id,
            state=state,
            approval_store=approval_store,
            user_id=user_id,
        )
    pending = state.pending_client_tool
    if pending is None:
        raise LiveProtocolError(
            "Only response.cancel is accepted while no action is pending"
        )
    if state.client_tool_result_received:
        raise ClientToolError("client tool result was already submitted")
    output = _live_client_tool_result(frame, pending.id)
    # Reserve the single inbound slot before the consumer resumes so duplicate
    # submissions cannot race validation and attach to a later client tool.
    state.client_tool_result_received = True
    inbound_frames.put_nowait(output)
    return None


async def _settle_cancelled_task(task: asyncio.Task[Any]) -> None:
    """Cancel and consume one transport-owned task without hiding its cleanup."""

    if not task.done():
        task.cancel()
    await asyncio.gather(task, return_exceptions=True)


async def _commit_live_approval(
    websocket: Any,
    *,
    pending: Any,
    decision: str,
    approval_run: ApprovalRun,
    approval_store: InMemoryApprovalStore,
    response_statuses: InMemoryResponseStatusStore,
    external_continuations: Any | None,
    state: LiveStreamState,
    response_id: str,
    user_id: str,
    session_id: str,
    metadata: Mapping[str, Any],
    request_id: str | None,
    deadline: float,
) -> None:
    """Acknowledge a live approval decision and deliver it to memory or durable state."""

    durable_delivery: tuple[Any, Any] | None = None
    if _is_durable_action(pending):
        durable_delivery = await _deliver_durable_live_action(
            external_continuations,
            user_id=user_id,
            action_id=pending.id,
            value=decision,
            action="approval",
        )
    await websocket.send_json(
        _approval_resolved_payload(
            response_id=response_id,
            session_id=session_id,
            approval_id=pending.id,
            decision=decision,
            sequence=state.sequence,
        )
    )
    state.sequence += 1
    response_statuses.begin(
        response_id=response_id,
        user_id=user_id,
        session_id=session_id,
        metadata=metadata,
        request_id=request_id,
    )
    state.pending_approval = None
    state.approval_decision_received = False
    # Delivery happens after the acknowledgement so resumed output
    # cannot overtake confirmation on the shared socket.
    if durable_delivery is not None:
        runtime, row = durable_delivery
        _start_durable_live_resume(
            approval_run,
            runtime,
            user_id=user_id,
            session_id=session_id,
            response_id=response_id,
            action_id=pending.id,
            action="approval",
            row=row,
            deadline=deadline,
        )
    else:
        approval_store.deliver_decision(pending, decision)  # type: ignore[arg-type]


async def _drive_live_response(
    websocket: Any,
    execution: asyncio.Task[None],
    *,
    approval_run: ApprovalRun,
    response_id: str,
    state: LiveStreamState,
    inbound_frames: asyncio.Queue[Any],
    approval_store: InMemoryApprovalStore,
    response_statuses: InMemoryResponseStatusStore,
    external_continuations: Any | None,
    user_id: str,
    session_id: str,
    metadata: Mapping[str, Any],
    request_id: str | None,
    deadline: float,
) -> None:
    """Keep receiving control frames while one response owns the send stream."""

    receive = asyncio.create_task(websocket.receive_json())
    try:
        while True:
            done, _ = await asyncio.wait(
                {execution, receive}, return_when=asyncio.FIRST_COMPLETED
            )
            if execution in done:
                await execution
                return
            frame = receive.result()
            approval = _route_active_frame(
                frame,
                response_id=response_id,
                state=state,
                inbound_frames=inbound_frames,
                approval_store=approval_store,
                user_id=user_id,
            )
            if approval is not None:
                pending, decision = approval
                await _commit_live_approval(
                    websocket,
                    pending=pending,
                    decision=decision,
                    approval_run=approval_run,
                    approval_store=approval_store,
                    response_statuses=response_statuses,
                    external_continuations=external_continuations,
                    state=state,
                    response_id=response_id,
                    user_id=user_id,
                    session_id=session_id,
                    metadata=metadata,
                    request_id=request_id,
                    deadline=deadline,
                )
            receive = asyncio.create_task(websocket.receive_json())
    finally:
        await _settle_cancelled_task(receive)


async def _cancel_live_execution(
    store: InMemoryApprovalStore,
    run: ApprovalRun,
    execution: asyncio.Task[None],
) -> None:
    """Cancel both transport and framework tasks before acknowledging the user."""

    store.cancel_run(run)
    await _settle_cancelled_task(execution)
    if run.task is not None:
        await _settle_cancelled_task(run.task)


async def _cancel_live_continuation(
    runtime: Any | None,
    *,
    response_id: str,
    user_id: str,
    session_id: str,
) -> None:
    """Commit cancellation through durable ownership before ending live work."""

    if runtime is None:
        return
    cancel = getattr(runtime, "cancel_response_wait", None)
    if not callable(cancel):
        raise LiveProtocolError("External continuation cannot be cancelled")
    cancelled = await cancel(
        response_id=response_id,
        user_id=user_id,
        session_id=session_id,
    )
    if not cancelled:
        raise LiveProtocolError("External continuation is no longer cancellable")


def _audit_live_cancel(outcome: str) -> None:
    """Record user cancellation without response, session, prompt, or output data."""

    _AUDIT.info(
        "live.response_cancel",
        operation="response.cancel",
        trigger="user",
        outcome=outcome,
        action="live_response",
    )


async def live_session(websocket: Any, response_session: Any) -> SessionRecord | None:
    """Authorize the first live frame and establish its caller-owned session."""

    envelope = await websocket.receive_json()
    if (
        not isinstance(envelope, dict)
        or not set(envelope) <= {"type", "sessionId"}
        or envelope.get("type") != "connect"
    ):
        await websocket.send_json(
            {"type": "error", "error": "First frame must be a connect request"}
        )
        await websocket.close(code=1008)
        return None
    try:
        session = await response_session(envelope)
    except HTTPException as exc:
        await websocket.send_json({"type": "error", "error": exc.detail})
        await websocket.close(code=1008)
        return None
    await websocket.send_json({"type": "session.connected", "sessionId": session.id})
    return session


def validated_live_frame(
    frame: Any,
    max_request_bytes: int,
    input_schema: Any = None,
) -> tuple[Mapping[str, Any] | None, str | None]:
    """Validate and normalize one WebSocket request with the HTTP input contract."""

    if (
        not isinstance(frame, dict)
        or not set(frame) <= {"type", "input", "requestId", "metadata"}
        or frame.get("type") != "response.create"
    ):
        return None, "Invalid live input frame"
    normalized_input = _validated_live_input(frame.get("input"), input_schema)
    if normalized_input is None:
        return None, "Invalid live input frame"
    encoded_input = json.dumps(normalized_input, ensure_ascii=False).encode("utf-8")
    if len(encoded_input) > max_request_bytes:
        return None, f"Input exceeds {format_byte_size(max_request_bytes)}"
    if not isinstance(frame.get("metadata", {}), dict):
        return None, "metadata must be an object"
    request_id = frame.get("requestId")
    if request_id is not None and not isinstance(request_id, str):
        return None, "requestId must be a string"
    return {**frame, "input": normalized_input}, None


def _validated_live_input(value: Any, input_schema: Any) -> Any | None:
    """Apply the configured input model without exposing validation details."""

    if input_schema is None:
        return value if isinstance(value, str) and value.strip() else None
    try:
        return input_schema.model_validate(value).model_dump(
            mode="json", by_alias=True
        )
    except (ValidationError, ValueError, TypeError):
        return None


async def _execute_live_response(
    websocket: Any,
    run: ApprovalRun,
    state: LiveStreamState,
    *,
    inbound_frames: asyncio.Queue[Any],
    semaphore: asyncio.Semaphore,
    client_tools: InMemoryClientToolStore,
    response_statuses: InMemoryResponseStatusStore,
    external_continuations: Any | None,
    deadline: float,
    request_timeout: float,
    response_id: str,
    session_id: str,
    request_id: str | None,
    metadata: Mapping[str, Any],
) -> None:
    """Run and publish one response while the caller independently reads controls."""

    try:
        async with semaphore:
            run.activation.set()
            result = await _consume_live_run(
                websocket,
                run,
                state,
                inbound_frames=inbound_frames,
                client_tools=client_tools,
                response_statuses=response_statuses,
                external_continuations=external_continuations,
                deadline=deadline,
                request_timeout=request_timeout,
                response_id=response_id,
                session_id=session_id,
                request_id=request_id,
            )
            if result is None:
                return
    except ApprovalDenied:
        denied = {
            "type": "response.completed",
            "sequence": state.sequence,
            "responseId": response_id,
            "sessionId": session_id,
            "status": "denied",
            "outputText": "",
            "output": [],
            "metadata": dict(metadata),
        }
        response_statuses.record(
            response_id=response_id,
            user_id=run.user_id,
            session_id=session_id,
            payload=denied,
        )
        await websocket.send_json(denied)
        return
    if isinstance(result, _DurableLiveResult):
        require_customer_facing_output(result.durable.text, result.durable.result)
        completed = _durable_completed_payload(
            result.durable,
            response_id=response_id,
            session_id=session_id,
            sequence=state.sequence,
            request_id=request_id,
        )
    else:
        require_customer_facing_output(result.text, result.result)
        completed = completed_payload(
            response_id=response_id,
            session_id=session_id,
            sequence=state.sequence,
            events=state.events,
            text=result.text,
            metadata=metadata,
            result=result.result,
            request_id=request_id,
        )
    await response_statuses.publish(
        response_id=response_id,
        user_id=run.user_id,
        session_id=session_id,
        payload=completed,
    )
    await websocket.send_json(completed)


async def serve_live_frame(
    websocket: Any,
    frame: Mapping[str, Any],
    session: SessionRecord,
    *,
    invocation: Any,
    semaphore: asyncio.Semaphore,
    driver: RuntimeDriver,
    approval_store: InMemoryApprovalStore,
    client_tool_store: InMemoryClientToolStore,
    response_statuses: InMemoryResponseStatusStore,
    external_continuations: Any | None = None,
    request_timeout: float,
) -> None:
    """Execute one validated live request and preserve continuation semantics."""

    response_id = f"resp_{uuid.uuid4().hex}"
    request_id = frame.get("requestId")
    metadata = frame.get("metadata", {})
    response_statuses.begin(
        response_id=response_id,
        user_id=session.user_id,
        session_id=session.id,
        metadata=metadata,
        transport="live",
        request_id=request_id,
    )
    await websocket.send_json(
        {
            "type": "response.created",
            "sequence": 0,
            "responseId": response_id,
            "sessionId": session.id,
            "requestId": request_id,
            "metadata": metadata,
        }
    )
    run = invocation(
        frame["input"],
        session.id,
        response_id,
        metadata,
        session.user_id,
        transport="live",
    )
    state = LiveStreamState()
    approval_run = start_approval_run(
        approval_store,
        client_tool_store,
        driver,
        run,
        stream=True,
        response_statuses=response_statuses,
        external_continuations=external_continuations,
    )
    deadline = asyncio.get_running_loop().time() + request_timeout
    inbound_frames: asyncio.Queue[Any] = asyncio.Queue(maxsize=1)
    execution = asyncio.create_task(
        _execute_live_response(
            websocket,
            approval_run,
            state,
            inbound_frames=inbound_frames,
            semaphore=semaphore,
            client_tools=client_tool_store,
            response_statuses=response_statuses,
            external_continuations=external_continuations,
            deadline=deadline,
            request_timeout=request_timeout,
            response_id=response_id,
            session_id=session.id,
            request_id=request_id,
            metadata=metadata,
        )
    )
    try:
        await _drive_live_response(
            websocket,
            execution,
            approval_run=approval_run,
            response_id=response_id,
            state=state,
            inbound_frames=inbound_frames,
            approval_store=approval_store,
            response_statuses=response_statuses,
            external_continuations=external_continuations,
            user_id=session.user_id,
            session_id=session.id,
            metadata=metadata,
            request_id=request_id,
            deadline=deadline,
        )
    except LiveResponseCancelled:
        if state.pending_external is not None:
            await _cancel_live_continuation(
                external_continuations,
                response_id=response_id,
                user_id=session.user_id,
                session_id=session.id,
            )
        await _cancel_live_execution(approval_store, approval_run, execution)
        _audit_live_cancel("committed")
        cancelled = _record_live_cancellation(
            response_statuses,
            response_id=response_id,
            session=session,
            state=state,
            metadata=metadata,
            request_id=request_id,
        )
        await websocket.send_json(cancelled)
    except LiveSessionClosed:
        if state.pending_external is not None:
            await _cancel_live_continuation(
                external_continuations,
                response_id=response_id,
                user_id=session.user_id,
                session_id=session.id,
            )
        await _cancel_live_execution(approval_store, approval_run, execution)
        _record_live_cancellation(
            response_statuses,
            response_id=response_id,
            session=session,
            state=state,
            metadata=metadata,
            request_id=request_id,
        )
        await websocket.close(code=1000)
        raise
    except asyncio.CancelledError:
        # ASGI servers cancel the connection task during disconnect/shutdown.
        # An external wait remains pollable and may resume on another replica;
        # only process-local work becomes a terminal transport cancellation.
        await _cancel_live_execution(approval_store, approval_run, execution)
        _record_transport_loss(
            response_statuses,
            response_id=response_id,
            session=session,
            state=state,
            metadata=metadata,
            request_id=request_id,
        )
        return
    except WebSocketDisconnect:
        await _cancel_live_execution(approval_store, approval_run, execution)
        _record_transport_loss(
            response_statuses,
            response_id=response_id,
            session=session,
            state=state,
            metadata=metadata,
            request_id=request_id,
        )
        raise
    except Exception as exc:
        # A terminal protocol or execution error cannot leave model/tool work
        # detached from the socket that owns its response.
        await _cancel_live_execution(approval_store, approval_run, execution)
        response_statuses.record(
            response_id=response_id,
            user_id=session.user_id,
            session_id=session.id,
            payload={
                "id": response_id,
                "sessionId": session.id,
                "status": "failed",
                "error": {"code": "invocation_failed"},
                "outputText": "",
                "output": [],
                "metadata": metadata,
            },
        )
        await websocket.send_json(
            {
                "type": "error",
                "sequence": state.sequence,
                "responseId": response_id,
                "sessionId": session.id,
                "requestId": request_id,
                "error": (
                    "Response timed out"
                    if isinstance(exc, asyncio.TimeoutError)
                    else str(exc)
                ),
            }
        )


__all__ = [
    "LiveSessionClosed",
    "live_session",
    "serve_live_frame",
    "validated_live_frame",
]

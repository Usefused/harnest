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
    PendingClientTool,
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


@dataclass(slots=True)
class LiveStreamState:
    """Retain sequence progress so mid-stream errors keep the wire contract."""

    events: list[RuntimeEvent] = field(default_factory=list)
    sequence: int = 1
    pending_approval: PendingApproval | None = field(default=None, repr=False)
    approval_decision_received: bool = field(default=False, repr=False)
    pending_client_tool: PendingClientTool | None = field(default=None, repr=False)
    client_tool_result_received: bool = field(default=False, repr=False)
    pending_external: Any | None = field(default=None, repr=False)


async def _consume_live_run(
    websocket: Any,
    run: ApprovalRun,
    state: LiveStreamState,
    *,
    inbound_frames: asyncio.Queue[Any],
    client_tools: InMemoryClientToolStore,
    response_statuses: InMemoryResponseStatusStore,
    deadline: float,
    request_timeout: float,
    response_id: str,
    session_id: str,
    request_id: str | None,
) -> InvocationResult | None:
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
                inbound_frames=inbound_frames,
                client_tools=client_tools,
                response_statuses=response_statuses,
                deadline=active_deadline,
                response_id=response_id,
                session_id=session_id,
                request_id=request_id,
            )
            state.sequence += 1
            continue
        if kind == "error":
            raise value
        if kind == "result":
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
    pending: PendingClientTool,
    state: LiveStreamState,
    *,
    inbound_frames: asyncio.Queue[Any],
    client_tools: InMemoryClientToolStore,
    response_statuses: InMemoryResponseStatusStore,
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
        user_id=pending.user_id,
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
            await client_tools.submit(
                pending.id, user_id=pending.user_id, output=output
            )
    finally:
        state.pending_client_tool = None
        state.client_tool_result_received = False
        _discard_stale_client_results(inbound_frames)


async def _client_tool_result(
    pending: PendingClientTool,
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


def _route_active_frame(
    frame: Any,
    *,
    response_id: str,
    state: LiveStreamState,
    inbound_frames: asyncio.Queue[Any],
    approval_store: InMemoryApprovalStore,
    user_id: str,
) -> tuple[PendingApproval, str] | None:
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
        if state.approval_decision_received:
            raise ApprovalEnforcementError("approval decision was already submitted")
        decision = _live_approval_decision(
            frame, response_id=response_id, approval_id=approval.id
        )
        committed = approval_store.decide(
            approval.id,
            user_id=user_id,
            decision=decision,
            deliver=False,
        )
        state.approval_decision_received = True
        return committed, decision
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


async def _drive_live_response(
    websocket: Any,
    execution: asyncio.Task[None],
    *,
    response_id: str,
    state: LiveStreamState,
    inbound_frames: asyncio.Queue[Any],
    approval_store: InMemoryApprovalStore,
    response_statuses: InMemoryResponseStatusStore,
    user_id: str,
    session_id: str,
    metadata: Mapping[str, Any],
    request_id: str | None,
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
                approval_store.deliver_decision(pending, decision)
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
            response_id=response_id,
            state=state,
            inbound_frames=inbound_frames,
            approval_store=approval_store,
            response_statuses=response_statuses,
            user_id=session.user_id,
            session_id=session.id,
            metadata=metadata,
            request_id=request_id,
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

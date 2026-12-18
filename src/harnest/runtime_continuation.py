"""Shared approval, client-tool, and response continuation primitives."""

from __future__ import annotations

import asyncio
from collections.abc import Iterator, Mapping, Sequence
from contextlib import aclosing, contextmanager, nullcontext
from contextvars import ContextVar, copy_context
import sys
from typing import TYPE_CHECKING, Any

from .runtime_auth import _principal_handoff
from .response_status import InMemoryResponseStatusStore
from .session import _SESSION_DISCARD
from .runtime_contract import (
    InvocationRequest,
    InvocationResult,
    RuntimeDriver,
    RuntimeEvent,
)
from .output import (
    _agent_metadata_from_runtime_event,
    _aggregate_token_usage,
)

if TYPE_CHECKING:
    from ._wake import Action as DurableAction
    from .agent.approval import ApprovalRun, InMemoryApprovalStore, PendingApproval
    from .client_tool import InMemoryClientToolStore, PendingClientTool
    from .external_continuation import PendingExternalContinuation


def _is_loaded_exception(
    exc: BaseException, module_name: str, class_name: str
) -> bool:
    """Match an optional exception class without importing its module when absent."""

    module = sys.modules.get(module_name)
    if module is None:
        return False
    cls = getattr(module, class_name, None)
    return isinstance(cls, type) and isinstance(exc, cls)


def _contains_loaded_exception(
    exc: BaseException, module_name: str, class_name: str
) -> bool:
    """Match an optional exception directly or inside an exception group."""

    if _is_loaded_exception(exc, module_name, class_name):
        return True
    # Parallel tool runs can surface expirations inside a task-group exception group.
    if isinstance(exc, BaseExceptionGroup):
        return any(
            _contains_loaded_exception(sub, module_name, class_name)
            for sub in exc.exceptions
        )
    return False


def _expired_action_payload(
    request: InvocationRequest, exc: BaseException
) -> dict[str, Any] | None:
    """Build a terminal receipt only for expired approvals or timed-out client tools."""

    # Approval timeouts default to deny, so closing an expired prompt records denied.
    if _contains_loaded_exception(exc, "harnest.agent.approval", "ApprovalExpired"):
        return {
            "id": request.invocation_id,
            "sessionId": request.session_id,
            "status": "denied",
            "outputText": "",
            "output": [],
            "metadata": dict(request.metadata),
        }
    # A timed-out client tool cannot resume its suspended turn, so close it as failed.
    if _contains_loaded_exception(
        exc, "harnest.client_tool", "ClientToolError"
    ) and isinstance(exc.__cause__, asyncio.TimeoutError):
        return {
            "id": request.invocation_id,
            "sessionId": request.session_id,
            "status": "failed",
            "error": {"code": "invocation_failed"},
            "outputText": "",
            "output": [],
            "metadata": dict(request.metadata),
        }
    return None


async def _close_expired_action_status(
    response_statuses: InMemoryResponseStatusStore | None,
    request: InvocationRequest,
    exc: BaseException,
) -> None:
    """Close a detached requires_action receipt after its approval or tool expires."""

    # Live sockets stay attached to run.notifications and publish their own terminal state.
    if response_statuses is None or request.transport == "live":
        return
    payload = _expired_action_payload(request, exc)
    if payload is None:
        return
    try:
        current = response_statuses.get(
            response_id=request.invocation_id,
            user_id=request.user_id,
            session_id=request.session_id,
        )
    except KeyError:
        return
    # Never overwrite a receipt that already moved past its suspended action.
    if current.get("status") != "requires_action":
        return
    try:
        await response_statuses.publish(
            response_id=request.invocation_id,
            user_id=request.user_id,
            session_id=request.session_id,
            payload=payload,
            require_existing=True,
        )
    except KeyError:
        # Session deletion can remove the receipt before expiration finishes unwinding.
        return


def _parked_wait_boundary(exc: BaseException) -> tuple[str, Any]:
    """Build the boundary tuple for a Parked wait from the already-loaded _wake module."""

    from ._wake import boundary as wait_boundary

    return wait_boundary(getattr(exc, "wait"))


_ACTIVE_WAIT_RUN: ContextVar[ApprovalRun | None] = ContextVar(
    "harnest_active_wait_run", default=None
)


def public_output_item(event: RuntimeEvent) -> dict[str, Any]:
    """Convert one internal event into its stable public output representation."""

    event_type = event.get("type")
    if event_type == "message":
        return {
            "type": "message",
            "role": event.get("role", "assistant"),
            "content": [{"type": "output_text", "text": event.get("text", "")}],
            **_public_event_agent(event),
        }
    if event_type == "thinking":
        return {
            "type": "thinking",
            "content": [
                {"type": "thinking_text", "text": event.get("text", "")}
            ],
            **_public_event_agent(event),
        }
    if event_type == "agent_activity":
        return {
            "type": "agent_activity",
            **_public_activity_fields(event),
        }
    if event_type == "decision_result":
        return {"type": "decision_result", **_public_event_agent(event), "value": event.get("value")}
    if event_type == "agent_metadata":
        return {
            "type": "agent_metadata",
            **_public_event_agent(event),
            **_agent_metadata_from_runtime_event(event).as_dict(),
        }
    # Tool and state items share one shallow shape, so their builders are
    # looked up rather than adding another branch to this dispatch.
    builder = _SIMPLE_OUTPUT_ITEM_BUILDERS.get(event_type)
    if builder is not None:
        return builder(event)
    if event_type == "graph_output":
        return {"type": "output", "value": event.get("output")}
    if event_type == "output":
        return {"type": "output", "value": event.get("value")}
    raise ValueError(f"unsupported runtime event type: {event_type!r}")


def _tool_call_output_item(event: RuntimeEvent) -> dict[str, Any]:
    """Project one completed tool call for the final output list."""

    return {
        "type": "tool_call",
        "id": event.get("id"),
        "name": event.get("name"),
        "arguments": event.get("arguments"),
        **_public_event_agent(event),
    }


def _tool_result_output_item(event: RuntimeEvent) -> dict[str, Any]:
    """Project one tool result for the final output list."""

    return {
        "type": "tool_result",
        "callId": event.get("id", event.get("callId")),
        "name": event.get("name"),
        "output": event.get("result", event.get("output")),
        **_public_event_agent(event),
    }


def _state_delta_output_item(event: RuntimeEvent) -> dict[str, Any]:
    """Project one authored state patch for the final output list."""

    return {
        "type": "state_delta",
        "delta": event.get("delta"),
        **_public_event_agent(event),
    }


def _ui_output_item(event: RuntimeEvent) -> dict[str, Any]:
    """Expose only the authored display event, independent of native transport metadata."""
    return {"type": "ui_event", "name": event.get("name"), "value": event.get("value"), **_public_event_agent(event)}


_SIMPLE_OUTPUT_ITEM_BUILDERS = {
    "ui_event": _ui_output_item,
    "tool_call": _tool_call_output_item,
    "tool_result": _tool_result_output_item,
    "state_delta": _state_delta_output_item,
}


def _public_event_agent(event: Mapping[str, Any]) -> dict[str, str]:
    """Return a validated optional agent attribution for public output."""

    agent = event.get("agent")
    return {"agent": agent} if isinstance(agent, str) and agent else {}


def _public_activity_fields(event: Mapping[str, Any]) -> dict[str, Any]:
    """Project lifecycle fields while excluding native framework metadata."""

    fields: dict[str, Any] = {
        **_public_event_agent(event),
        "activity": event.get("activity"),
    }
    for key in ("target", "code"):
        value = event.get(key)
        if isinstance(value, str) and value:
            fields[key] = value
    return fields


def public_output(events: Sequence[RuntimeEvent]) -> list[dict[str, Any]]:
    """Render events and fold only adjacent text from the same attributed agent."""

    output: list[dict[str, Any]] = []
    for event in events:
        item = public_output_item(event)
        if output and _foldable_messages(output[-1], item):
            output[-1]["content"][0]["text"] += item["content"][0]["text"]
        else:
            output.append(item)
    return output


def _foldable_messages(previous: Mapping[str, Any], current: Mapping[str, Any]) -> bool:
    """Keep streamed chunks together without erasing agent or role boundaries."""

    return bool(
        previous.get("type") == current.get("type") == "message"
        and previous.get("role") == current.get("role")
        and previous.get("agent") == current.get("agent")
    )


def completed_payload(
    *,
    response_id: str,
    session_id: str,
    sequence: int,
    events: Sequence[RuntimeEvent],
    text: str,
    metadata: Mapping[str, Any],
    result: Any = None,
    request_id: str | None = None,
) -> dict[str, Any]:
    """Build the response-completed wire payload shared by all transports."""

    payload: dict[str, Any] = {
        "type": "response.completed",
        "sequence": sequence,
        "responseId": response_id,
        "sessionId": session_id,
        "status": "completed",
        "outputText": text,
        "output": public_output(events),
        "metadata": dict(metadata),
    }
    if request_id is not None:
        payload["requestId"] = request_id
    usage = _aggregate_token_usage(events)
    if usage is not None:
        payload["usage"] = usage.as_dict()
    if result is not None:
        payload["result"] = result
    return payload


def requires_action_payload(
    pending: PendingApproval | DurableAction,
    *,
    response_id: str,
    session_id: str,
    sequence: int,
    request_id: str | None = None,
) -> dict[str, Any]:
    """Build the stable human-approval completion payload."""

    payload: dict[str, Any] = {
        "type": "response.completed",
        "sequence": sequence,
        "responseId": response_id,
        "sessionId": session_id,
        "status": "requires_action",
        "requiredAction": {"type": "human_approval", **pending.public()},
        "outputText": "",
        "output": [],
        "metadata": {},
    }
    if request_id is not None:
        payload["requestId"] = request_id
    return payload


def client_requires_action_payload(
    pending: PendingClientTool | DurableAction,
    *,
    response_id: str,
    session_id: str,
    sequence: int,
) -> dict[str, Any]:
    """Build the stable client-tool completion payload."""

    return {
        "type": "response.completed",
        "sequence": sequence,
        "responseId": response_id,
        "sessionId": session_id,
        "status": "requires_action",
        "requiredAction": {"type": "client_tool", **pending.public()},
        "outputText": "",
        "output": [],
        "metadata": {},
    }


def external_in_progress_payload(
    pending: PendingExternalContinuation,
    *,
    response_id: str,
    session_id: str,
    sequence: int,
    request_id: str | None = None,
) -> dict[str, Any]:
    """Build the opaque external-wait payload shared by every transport."""

    payload: dict[str, Any] = {
        "type": "response.in_progress",
        "sequence": sequence,
        "responseId": response_id,
        "sessionId": session_id,
        "status": "in_progress",
        "pendingAction": pending.public(),
        "outputText": "",
        "output": [],
        "metadata": {},
    }
    if request_id is not None:
        payload["requestId"] = request_id
    return payload


def final_event_result(events: Sequence[RuntimeEvent]) -> Any:
    """Read the portable result carried by the final output event."""

    for event in reversed(events):
        event_type = event.get("type")
        if event_type not in {"graph_output", "output"}:
            continue
        if "result" in event:
            return event["result"]
        return (
            event.get("output")
            if event_type == "graph_output"
            else event.get("value")
        )
    return None


async def collect_stream(
    driver: RuntimeDriver, request: InvocationRequest, run: ApprovalRun
) -> InvocationResult:
    """Collect a driver stream while exposing each event to continuation logic."""

    events: list[RuntimeEvent] = []
    async with aclosing(driver.stream(request)) as source:
        async for event in source:
            events.append(event)
            run.notifications.put_nowait(("event", event))
    text = "".join(
        str(event.get("text", ""))
        for event in events
        if event.get("type") == "message"
    )
    return InvocationResult(
        text=text,
        events=tuple(events),
        result=final_event_result(events),
        session_id=request.session_id,
        metadata=dict(request.metadata),
    )


def start_approval_run(
    store: InMemoryApprovalStore,
    client_tools: InMemoryClientToolStore,
    driver: RuntimeDriver,
    request: InvocationRequest,
    *,
    stream: bool,
    response_statuses: InMemoryResponseStatusStore | None = None,
    external_continuations: Any | None = None,
    inherit_waits: bool = False,
) -> ApprovalRun:
    """Start a run with its transport's receipt cleanup bound to the execution task."""

    run = store.create_run(
        user_id=request.user_id,
        session_id=request.session_id,
        call_id=request.invocation_id,
    )

    async def execute() -> None:
        """Wait for the concurrency gate before entering scoped continuations."""

        await run.activation.wait()
        try:
            continuation_scope = (
                nullcontext()
                if external_continuations is None
                else external_continuations.execution(run, request)
            )
            with continuation_scope, _run_wait_scope(
                store, client_tools, run, inherit_waits=inherit_waits,
            ):
                result = (
                    await collect_stream(driver, request, run)
                    if stream
                    else await driver.invoke(request)
                )
        except BaseException as exc:
            # Match durable wait/suspension exceptions only if their modules are loaded.
            if _is_loaded_exception(exc, "harnest._wake", "Parked"):
                # The parent tool owns a nested agent's persisted wait.
                if inherit_waits:
                    run.notifications.put_nowait(("error", exc))
                else:
                    run.notifications.put_nowait(_parked_wait_boundary(exc))
            elif _is_loaded_exception(
                exc, "harnest.durable", "FrameworkDurableSuspended"
            ):
                # The framework adapter raises only after its native checkpoint is
                # committed. Arming here closes the callback-before-checkpoint race
                # without retaining the suspended Python coroutine.
                if external_continuations is None:
                    run.notifications.put_nowait(
                        ("error", RuntimeError("durable suspension is unavailable"))
                    )
                else:
                    try:
                        await external_continuations.arm(
                            response_id=request.invocation_id,
                            user_id=request.user_id,
                            session_id=request.session_id,
                        )
                    except BaseException as arm_exc:
                        run.notifications.put_nowait(("error", arm_exc))
            else:
                run.notifications.put_nowait(("error", exc))
                await _close_expired_action_status(response_statuses, request, exc)
        else:
            run.notifications.put_nowait(("result", result))

    # Acquired leases capture this callback so a peer can revoke parked
    # receipts after the original HTTP request has returned.
    context = copy_context()
    if response_statuses is not None:
        context.run(_SESSION_DISCARD.set, response_statuses.discard_session)
    run.task = asyncio.create_task(execute(), context=context)
    return run


@contextmanager
def _run_wait_scope(
    store: InMemoryApprovalStore,
    client_tools: InMemoryClientToolStore,
    run: ApprovalRun,
    *,
    inherit_waits: bool,
) -> Iterator[None]:
    """Keep child results private while the caller owns interactive continuations."""

    parent = _ACTIVE_WAIT_RUN.get() if inherit_waits else None
    # A different user's run can never lend interactive execution authority.
    if parent is not None and parent.user_id == run.user_id:
        # Copied contexts must not revive a continuation whose owner finished.
        if parent.task is None or parent.task.done():
            raise RuntimeError("the calling continuation has ended")
        # Retain the parent's stores, response identity, and refreshed auth
        # channel. A child's timeout must not revoke these shared resources.
        yield
        return
    from .agent.approval import ApprovalExecution, approval_execution
    from .client_tool import ClientToolExecution, client_tool_execution

    execution = ClientToolExecution(client_tools, run)
    token = _ACTIVE_WAIT_RUN.set(run)
    try:
        # Client tools wrap approvals: an approved tool may request client work.
        with client_tool_execution(execution), _principal_handoff(run.user_id) as authority:
            run._authority = authority
            with approval_execution(ApprovalExecution(
                user_id=run.user_id, session_id=run.session_id,
                call_id=run.call_id, store=store, run=run,
            )):
                yield
    finally:
        _ACTIVE_WAIT_RUN.reset(token)
        # Only the owner clears media; borrowed bytes can outlive a child turn.
        execution.transient_media.clear()


@contextmanager
def recovered_wait_scope(request: InvocationRequest) -> Iterator[None]:
    """Rebuild the root call context so descendants inherit its authority on replay."""

    from .agent.approval import InMemoryApprovalStore
    from .client_tool import InMemoryClientToolStore

    store = InMemoryApprovalStore()
    run = store.create_run(user_id=request.user_id, session_id=request.session_id, call_id=request.invocation_id)
    run.task = asyncio.current_task()
    with _run_wait_scope(store, InMemoryClientToolStore(), run, inherit_waits=False):
        yield


async def next_run_boundary(run: ApprovalRun, *, timeout: float) -> tuple[str, Any]:
    """Wait for the next result, suspension, event, or failure boundary."""

    return await asyncio.wait_for(run.notifications.get(), timeout=timeout)


async def next_non_event(run: ApprovalRun, *, deadline: float) -> tuple[str, Any]:
    """Skip already-streamed events while retaining one absolute timeout."""

    while True:
        remaining = deadline - asyncio.get_running_loop().time()
        if remaining <= 0:
            raise asyncio.TimeoutError
        kind, value = await next_run_boundary(run, timeout=remaining)
        if kind != "event":
            return kind, value


def json_requires_action(
    pending: PendingApproval | DurableAction, *, response_id: str, session_id: str
) -> dict[str, Any]:
    """Adapt a human-approval completion to the non-streaming JSON contract."""

    required = requires_action_payload(
        pending,
        response_id=response_id,
        session_id=session_id,
        sequence=0,
    )
    required.pop("type")
    required.pop("sequence")
    required["id"] = required.pop("responseId")
    return required


def json_client_requires_action(
    pending: PendingClientTool | DurableAction, *, response_id: str, session_id: str
) -> dict[str, Any]:
    """Adapt a client-tool completion to the non-streaming JSON contract."""

    required = client_requires_action_payload(
        pending,
        response_id=response_id,
        session_id=session_id,
        sequence=0,
    )
    required.pop("type")
    required.pop("sequence")
    required["id"] = required.pop("responseId")
    return required

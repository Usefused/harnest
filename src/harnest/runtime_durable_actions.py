"""Owner-authorized HTTP actions and payload-free journal inspection for durable runs."""

from __future__ import annotations

from typing import Any
from starlette.exceptions import HTTPException

from ._journal import prefix
from ._record_checkpoints import digest
from ._wake import boundary, deliver, discard_waits, rejected
from .checkpoint import CheckpointConflictError, RunScope
from .runtime_continuation import json_client_requires_action, json_requires_action


def owner(coordinator: Any) -> Any:
    """Find the process-local consumer through the existing continuation binding."""
    return getattr(coordinator.external_continuations, "run_owner", None)


async def pending(
    coordinator: Any, user: str, session: str, identity: str
) -> dict[str, Any] | None:
    """Report the scoped run while an answer moves from a prompt to replay."""
    runtime = owner(coordinator)
    if runtime is None or runtime._records is None:
        return None
    scope = RunScope(runtime._application_id, user, session, identity)
    run = await runtime._checkpoints.get_run(scope=scope)
    if run is None:
        return None
    if run.status != "running":
        action = run.pending_action
        if (
            action is None
            or action.type == "external_continuation"
            or not action.action_id.startswith("dur_")
        ):
            return None
        prompt = await _prompt(runtime, scope, action.action_id)
        if prompt is not None:
            return prompt
    # Recovery consumes the prompt before switching the checkpoint to running.
    # Keep this receipt transient so the next poll can observe a new wait or result.
    return {
        "id": identity,
        "sessionId": session,
        "status": "in_progress",
        "outputText": "",
        "output": [],
        "metadata": {},
    }


async def has_boundary(coordinator: Any, user: str, session: str, identity: str) -> bool:
    """Tell whether another read of this run will find it working or finished."""
    runtime = owner(coordinator)
    if runtime is None or runtime._records is None:
        return False
    run = await runtime._checkpoints.get_run(
        scope=RunScope(runtime._application_id, user, session, identity)
    )
    return run is not None and run.status != "waiting"


async def stopped_elsewhere(coordinator: Any, user: str, session: str, identity: str) -> bool:
    """Tell a run that its user stopped through another server from one that failed here."""
    runtime = owner(coordinator)
    if runtime is None or runtime._records is None:
        return False
    return await runtime.was_cancelled(RunScope(runtime._application_id, user, session, identity))


async def cancel(coordinator: Any, user: str, session: str, identity: str) -> dict[str, Any]:
    """Stop one response for its user, on whichever server it runs or waits."""
    runtime = owner(coordinator)
    if runtime is None or runtime._records is None:
        raise HTTPException(404, "Response not found")
    scope = RunScope(runtime._application_id, user, session, identity)
    stream = runtime.kept_stream(scope)
    # Commit first: from here on, no server can save another step or result.
    if not await _commit_cancelled(runtime, scope) and stream is None:
        raise HTTPException(404, "Response not found")
    await discard_waits(
        runtime._records, scope.application_id, prefix(scope.application_id, user, session, identity),
        task=False,
    )
    if stream is not None:
        await stream.cancel()
    else:
        await runtime.revoke_owner(scope)
    await runtime._publish_terminal(scope)
    receipt = {
        "id": identity, "sessionId": session, "status": "cancelled",
        "outputText": "", "output": [], "metadata": {},
    }
    return await coordinator.record_response(
        receipt, response_id=identity, user_id=user, session_id=session
    )


async def _commit_cancelled(runtime: Any, scope: RunScope) -> bool:
    """Move an unfinished run to its final state, or report that there is none."""
    while True:
        run = await runtime._checkpoints.get_run(scope=scope)
        if run is None:
            return False
        if run.status not in {"running", "waiting"}:
            raise HTTPException(409, "Response has already ended")
        try:
            await runtime._checkpoints.transition(
                scope=scope, expected_status=run.status, status="cancelled"
            )
            return True
        except CheckpointConflictError:
            # It went from working to waiting, or ended. Decide again from its new state.
            continue


async def _prompt(runtime: Any, scope: RunScope, action_id: str) -> dict[str, Any] | None:
    """Resolve only the live prompt for the same session and response."""
    session, identity = scope.session_id, scope.run_id
    lookup = digest(scope.application_id, scope.user_id, action_id)
    ref = await runtime._records.get_record("wait_lookup", lookup)
    if not ref:
        return None
    row = await runtime._records.get_record(ref.value["kind"], ref.value["key"])
    if not row or row.value["session"] != session or row.value["run"] != identity:
        return None
    # A different worker can claim the answer before this request wakes the run.
    if "payload" in row.value:
        return None
    kind, item = boundary(row.value)
    render = json_requires_action if kind == "approval" else json_client_requires_action
    return render(item, response_id=identity, session_id=session)


async def answer(
    coordinator: Any, user: str, identity: str, value: Any, action: str
) -> dict[str, Any]:
    """Redeem an opaque approval or client ID exactly once and return the next boundary."""
    runtime = owner(coordinator)
    if runtime is None or runtime._records is None:
        raise HTTPException(404, "Action not found")
    try:
        row = await deliver(
            runtime._records, runtime._application_id, user, "", identity, value, action=action
        )
    except ValueError:
        raise HTTPException(409, "Invalid client tool result") from None
    if row is None:
        raise HTTPException(404, "Action not found")
    await runtime.wake_due()
    if action == "approval" and rejected(row.value):
        response, session = row.value["run"], row.value["session"]
        await coordinator.record_response(
            {
                "id": response,
                "sessionId": session,
                "status": "denied",
                "approvalId": identity,
                "output": [],
                "outputText": "",
                "metadata": {},
            },
            response_id=response,
            user_id=user,
            session_id=session,
        )
        return {"id": identity, "status": "denied"}
    return await coordinator.poll_json(
        user_id=user, session_id=row.value["session"], response_id=row.value["run"]
    )


def _standalone_calls(coordinator: Any) -> Any:
    """A probe for an unknown response cannot start a journal."""
    lookup = getattr(coordinator.driver, "_marked_calls", None)
    return lookup() if lookup else None


async def signal(
    coordinator: Any, user: str, session: str | None, identity: str, name: str, value: Any
) -> dict[str, str]:
    """Route an authenticated signal to the one authority that owns the wait."""
    runtime = owner(coordinator)
    if runtime is not None and runtime._records is not None:
        row = await deliver(
            runtime._records, runtime._application_id, user, identity, name, value, session=session
        )
        accepted = row is not None
    else:
        scoped = _standalone_calls(coordinator)
        accepted = scoped is not None and await scoped.signal(user, identity, name, value, session)
    if not accepted:
        raise HTTPException(404, "Signal not found")
    return {"id": identity, "status": "accepted"}


async def steps(
    coordinator: Any, user: str, session: str, identity: str, cursor: str | None
) -> dict[str, Any]:
    """Only expose completed step names and timestamps within an owned invocation."""
    runtime = owner(coordinator)
    if runtime is None or runtime._records is None:
        scoped = _standalone_calls(coordinator)
        records = scoped.records if scoped else None
        if records is None or not await scoped.owns_response(user, session, identity):
            raise HTTPException(404, "Response not found")
        app = scoped.name
    else:
        app, records = runtime._application_id, runtime._records
        if not await runtime._checkpoints.get_run(scope=RunScope(app, user, session, identity)):
            raise HTTPException(404, "Response not found")
    key = prefix(app, user, session, identity)
    if cursor and not cursor.startswith(key):
        raise HTTPException(400, "Invalid step cursor")
    page = await records.list_records("step", key, limit=100, cursor=cursor)
    return {
        "steps": [
            {"name": r.value["name"], "completedAt": r.value["completedAt"]} for r in page.records
        ],
        "nextCursor": page.next_cursor,
    }

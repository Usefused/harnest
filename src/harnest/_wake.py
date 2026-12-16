"""Persisted timers, owner-scoped signal delivery and interactive action replay."""

from __future__ import annotations

from contextlib import contextmanager
from collections.abc import Iterator
from contextvars import ContextVar
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
import math
import time
from typing import Any
import uuid

from ._durability_records import DurableRecords
from ._durability_types import Record
from ._journal import current, Execution
from ._json import json_value
from ._runtime_events import publish
from ._record_checkpoints import digest
from .checkpoint import PendingAction, RunScope


class Parked(BaseException):
    """Stop this Python frame after the durable boundary is committed."""

    def __init__(self, wait: dict[str, Any]) -> None:
        """Keep private wait data out of exceptions and traces."""
        super().__init__("durable wait")
        self.wait = wait


@dataclass
class Action:
    """Expose only fields used by existing response and event encoders."""

    fields: dict[str, Any]

    def public(self) -> dict[str, Any]:
        """Keep untrusted payloads separate from internal wake metadata."""
        return self.fields

    @property
    def id(self) -> str:
        """Correlate client action responses with their opaque ID."""
        return self.fields["id"]


def boundary(wait: dict[str, Any]) -> tuple[str, Any]:
    """Reuse the established continuation, approval and client response shapes."""
    from .external_continuation import PendingExternalContinuation

    if wait["type"] in {"approval", "client_tool"}:
        return wait["type"], Action(wait["public"])
    return "external_continuation", PendingExternalContinuation(wait["id"], wait["type"])


def delay(duration: timedelta | float) -> float:
    """Accept a finite positive interval in seconds or as a timedelta."""
    seconds = duration.total_seconds() if isinstance(duration, timedelta) else duration
    if type(seconds) not in (int, float) or not math.isfinite(seconds) or seconds <= 0:
        raise ValueError("wait duration must be positive and finite")
    return float(seconds)


def timer_kind(app: str, task: bool) -> str:
    """Partition timer claims by application before leasing any work."""
    return ("task_wait." if task else "run_wait.") + digest(app)[:48]


def _active() -> Execution:
    """Fail closed outside a leased invocation or job."""
    active = current()
    if active is None:
        raise RuntimeError("durable waits require a Harnest run or task")
    active.records.require_tier(2, "durable waits")
    return active


def interactive() -> bool:
    """Preserve live interactive behavior for local development and transient media."""
    from .checkpoint import MemoryStore
    from .durability import MemoryDurabilityStore

    active = current()
    if not active or active.task or active.records.tier < 2:
        return False
    store = active.records.store
    return (
        not isinstance(store, (MemoryStore, MemoryDurabilityStore))
        and getattr(getattr(store, "spec", None), "store", None) != "memory"
    )


async def wait(
    kind: str,
    name: str,
    seconds: float | None,
    *,
    public: dict[str, Any] | None = None,
    binding: str = "",
    schema: Any = None,
) -> Any:
    """Fast-forward a completed boundary or release execution until a timer or signal."""
    if not isinstance(name, str) or not name.strip() or len(name) > 256:
        raise ValueError("wait name must be nonempty and at most 256 characters")
    active = _active()
    key = active.position("wait", kind + "." + name)
    stored = await active.records.get_record("wait_result", key)
    if stored is not None:
        return _result(stored.value, binding)
    if active.parked is not None:
        raise Parked(active.parked)
    data = await _prepare(active, key, kind, name, seconds, public, binding, schema)
    if not active.task:
        await _suspend_run(active, data)
        # A local worker must see the waiting checkpoint before it claims the timer.
        announce(active.records, data)
    active.parked = data
    raise Parked(data)


def announce(records: DurableRecords, data: dict[str, Any]) -> None:
    """Arm a deadline once a parked run or task has released its execution slot."""
    if data["deadline"] is not None:
        kind = timer_kind(data["app"], data["task"])
        publish(records.store, ("timer", kind), due_at=data["deadline"])


def _result(value: dict[str, Any], binding: str) -> Any:
    """Reject replay with changed approval arguments or an expired challenge."""
    if value["binding"] != binding:
        raise RuntimeError("durable wait no longer matches its original request")
    if value["expired"]:
        raise TimeoutError("durable wait expired")
    return value["payload"]


async def _prepare(
    active: Execution,
    key: str,
    kind: str,
    name: str,
    seconds: float | None,
    public: dict[str, Any] | None,
    binding: str,
    schema: Any,
) -> dict[str, Any]:
    """Write the timer before publishing a waiting status, tolerating early signals."""
    app = active.application.name
    due = None if seconds is None else time.time() + delay(seconds)
    identity = "dur_" + uuid.uuid4().hex
    fields = dict(public or {}, id=identity, callId=active.identity)
    if due is not None:
        fields["expiresAt"] = datetime.fromtimestamp(due, tz=timezone.utc).isoformat()
    data = {
        "id": identity,
        "type": kind,
        "name": name,
        "key": key,
        "binding": binding,
        "app": app,
        "user": active.user,
        "session": active.session,
        "run": active.identity,
        "task": active.task,
        "public": fields,
        "deadline": due,
        "schema": schema,
    }
    if not active.task:
        from .runtime_run_ownership import _run_value

        data["owner"] = _run_value(app, active.request)
        if data["owner"]["request"] is None:
            raise ValueError("durable waits require a replayable request")
    timer = timer_kind(app, active.task)
    row = await active.records.put_record(timer, key, data, due_at=due, if_absent=True)
    if row is None:
        row = await active.records.get_record(timer, key)
        if not row or row.value["binding"] != binding:
            raise RuntimeError("conflicting durable wait")
    await _index(active, row)
    return row.value


async def _index(active: Execution, row: Record) -> None:
    """Make signal names and random action IDs addressable without scanning payloads."""
    value = row.value
    if value["type"] == "sleep":
        return
    if value["type"] == "signal":
        lookup = digest(value["app"], value["user"], value["run"], value["name"])
    else:
        lookup = digest(value["app"], value["user"], value["id"])
    ref = {"kind": row.kind, "key": row.key}
    await active.records.put_record("wait_lookup", lookup, ref, expires_at=value["deadline"])


async def _suspend_run(active: Execution, data: dict[str, Any]) -> None:
    """The checkpoint transition releases the session without completing the turn."""
    scope = RunScope(active.application.name, active.user, active.session, active.identity)
    kind = {"approval": "human_approval", "client_tool": "client_tool"}.get(
        data["type"], "external_continuation"
    )
    await active.application.checkpointer.transition(
        scope=scope,
        expected_status="running",
        status="waiting",
        pending_action=PendingAction(kind, data["id"], data["type"]),
    )


async def deliver(
    records: DurableRecords,
    app: str,
    user: str,
    run: str,
    name: str,
    payload: Any,
    *,
    session: str | None = None,
    action: str | None = None,
) -> Record | None:
    """A versioned write records one authenticated answer and makes its wait due."""
    lookup = digest(app, user, name) if action else digest(app, user, run, name)
    alias = await records.get_record("wait_lookup", lookup)
    if not alias:
        return None
    row = await records.get_record(alias.value["kind"], alias.value["key"])
    if not row or not _matches(row.value, app, user, run, session, name, action):
        return None
    now = time.time()
    if "payload" in row.value or (row.value["deadline"] or math.inf) <= now:
        return None
    if row.value["schema"]:
        import jsonschema

        try:
            jsonschema.validate(payload, row.value["schema"])
        except jsonschema.ValidationError:
            raise ValueError("invalid client tool result") from None
    return await _answer(records, row, payload, now)


async def _answer(records: DurableRecords, row: Record, payload: Any, now: float) -> Record | None:
    """Notify only the winner of a racing signal or approval write."""
    saved = await records.put_record(
        row.kind,
        row.key,
        {**row.value, "payload": json_value(payload)},
        expected_version=row.version,
        due_at=now,
    )
    if saved is not None:
        publish(records.store, ("timer", row.kind))
    return saved


async def retry_timer(records: DurableRecords, timer: Record, now: float) -> None:
    """Release an early signal for a short retry while its owner finishes parking."""
    retry = await records.put_record(
        timer.kind, timer.key, timer.value, due_at=now + 0.2, expected_version=timer.version
    )
    if retry is not None:
        publish(records.store, ("timer", timer.kind), due_at=retry.due_at)


def _matches(
    data: dict[str, Any],
    app: str,
    user: str,
    run: str,
    session: str | None,
    name: str,
    action: str | None,
) -> bool:
    """Never allow a plain signal to authorize an approval or provide client output."""
    if (data["app"], data["user"], data["type"]) != (app, user, action or "signal"):
        return False
    if action:
        return data["id"] == name
    return (
        data["run"] == run
        and data["name"] == name
        and (session is None or data["session"] == session)
    )


def rejected(data: dict[str, Any]) -> bool:
    """Stop before re-entering a tool after denial or an expired challenge."""
    if data["type"] == "approval":
        return data.get("payload") != "approve"
    return data["type"] == "client_tool" and "payload" not in data


async def record_answer(records: DurableRecords, row: Record) -> None:
    """Persist the wake result before making the owner runnable."""
    data = row.value
    result = {
        "payload": data.get("payload"),
        "binding": data["binding"],
        "expired": data["type"] != "sleep" and "payload" not in data,
    }
    await records.put_record("wait_result", row.key, result, if_absent=True)


async def discard_waits(records: DurableRecords, app: str, key: str, *, task: bool) -> None:
    """Remove outstanding timers and unbounded signal aliases after cancellation."""
    kind = timer_kind(app, task)
    cursor = None
    while True:
        page = await records.list_records(kind, key, limit=100, cursor=cursor)
        for row in page.records:
            await consume(records, row)
        cursor = page.next_cursor
        if not cursor:
            return


async def consume(records: DurableRecords, row: Record) -> None:
    """Remove only the timer and alias that still point at this exact position."""
    data = row.value
    if data["type"] != "sleep":
        parts = (data["run"], data["name"]) if data["type"] == "signal" else (data["id"],)
        lookup = digest(data["app"], data["user"], *parts)
        alias = await records.get_record("wait_lookup", lookup)
        if alias and alias.value["key"] == row.key:
            await records.delete_record(alias.kind, alias.key, expected_version=alias.version)
    await records.delete_record(row.kind, row.key, expected_version=row.version)


_SIGNAL_OWNER: ContextVar[tuple[DurableRecords, str, str] | None] = ContextVar(
    "signal_owner", default=None
)


@contextmanager
def signal_scope(records: DurableRecords, application_id: str, user_id: str) -> Iterator[None]:
    """Bind a channel actor without granting a full run or task execution."""
    token = _SIGNAL_OWNER.set((records, application_id, user_id))
    try:
        yield
    finally:
        _SIGNAL_OWNER.reset(token)


async def signal(run_id: str, name: str, payload: Any = None) -> bool:
    """Signal an existing run or task belonging to the current application and user."""
    scope = _SIGNAL_OWNER.get()
    if scope is not None and current() is None:
        return await deliver(*scope, run_id, name, payload) is not None
    active = _active()
    return (
        await deliver(active.records, active.application.name, active.user, run_id, name, payload)
        is not None
    )

"""Local task and cron scheduling without durable records, leases or replay."""

from __future__ import annotations

import asyncio
from collections import deque
from collections.abc import Iterator, Sequence
from dataclasses import fields, replace
import heapq
from typing import Any, TYPE_CHECKING

from ._cron_storage import CronRecord, CronStoreConflictError, cron_fingerprint
from ._runtime_events import publish
from ._task_storage import TaskRecord, TaskStoreConflictError, task_fingerprint
from ._work_validation import (
    _advance_cron,
    _cron_outcome,
    _copy_value,
    _cron_identity,
    _finish,
    _matches_occurrence,
    _terminal,
    _validate_cron_update,
    _validate_limit,
    _validate_occurrence_task,
    validate_groups,
)

if TYPE_CHECKING:
    from .task import CompiledTask


class LocalWork:
    """Keep job handles and schedules only for the lifetime of one runtime."""

    def __init__(self, tasks: Sequence[CompiledTask], retention: int) -> None:
        """Use one transaction lock for schedule handoff and task admission."""
        self.controls = {t.name: t.definition.controls for t in tasks}
        validate_groups(self.controls.values())
        self._starts: dict[tuple[str | None, str], deque[float]] = {}
        self._retention = retention
        self._next_rate: float | None = None
        self._lock = asyncio.Lock()
        self._tasks: dict[tuple[str, str], TaskRecord] = {}
        # Completed handles remain queryable, but never participate in admission.
        self._active: set[tuple[str, str]] = set()
        self._held: set[tuple[str, str]] = set()
        self._results: dict[tuple[str, str], asyncio.Event] = {}
        self._expiries: list[tuple[float, tuple[str, str]]] = []
        self._task_fingerprints: dict[tuple[str, str], str] = {}
        self._idempotency: dict[tuple[str, str, str, str], tuple[str, str]] = {}
        self._crons: dict[tuple[str, str], CronRecord] = {}
        self._cron_keys: dict[tuple[str, str, str], tuple[str, str]] = {}

    async def start(self) -> None:
        """Satisfy lifecycle ownership without opening external resources."""

    async def close(self) -> None:
        """Drop queued inputs and results when the local worker stops."""
        self._tasks.clear()
        self._active.clear()
        self._held.clear()
        for event in self._results.values():
            event.set()
        self._results.clear()
        self._expiries.clear()
        self._task_fingerprints.clear()
        self._idempotency.clear()
        self._crons.clear()
        self._cron_keys.clear()
        self._starts.clear()

    async def enqueue_task(self, record: TaskRecord) -> TaskRecord:
        """Commit an isolated task snapshot and its deduplication identity."""

        async with self._lock:
            return _copy_record(self._enqueue(record))

    def _enqueue(self, record: TaskRecord) -> TaskRecord:
        """Apply enqueue inside the caller's existing transaction lock."""

        key = (record.application_id, record.job_id)
        identity = _task_identity(record)
        target = self._idempotency.get(identity, key)
        fingerprint = (
            task_fingerprint(record) if record.idempotency_key is not None else ""
        )
        existing = self._tasks.get(target)
        if existing is not None:
            if (
                existing.user_id != record.user_id
                or self._task_fingerprints.get(target) != fingerprint
            ):
                raise TaskStoreConflictError("task identity has a different definition")
            return existing
        # An idempotency key must not allow overwriting an independently owned ID.
        if key in self._tasks:
            raise TaskStoreConflictError("task ID already exists")
        self._tasks[key] = _copy_record(record)
        self._active.add(key)
        if record.idempotency_key is not None:
            self._task_fingerprints[key] = fingerprint
            self._idempotency[identity] = key
        publish(self, ("task", record.application_id))
        return self._tasks[key]

    def hold(self, record: TaskRecord) -> None:
        """Delay admission until the submitting tool yields or returns its session."""
        if record.status == "pending":
            self._held.add((record.application_id, record.job_id))

    def release(self, record: TaskRecord) -> None:
        """Wake the queue once the session can be acquired or borrowed."""
        key = (record.application_id, record.job_id)
        if key in self._held:
            self._held.remove(key)
            publish(self, ("task", record.application_id))

    async def wait_for_result(self, record: TaskRecord) -> None:
        """Register before releasing admission so a fast completion cannot be missed."""
        key = (record.application_id, record.job_id)
        if key in self._active:
            ready = self._results.setdefault(key, asyncio.Event())
            self.release(record)
            await ready.wait()

    async def get_task(
        self, *, application_id: str, job_id: str, user_id: str | None = None
    ) -> TaskRecord | None:
        """Read one detached snapshot through the caller's ownership scope."""

        async with self._lock:
            record = self._tasks.get((application_id, job_id))
            if record is None or (user_id is not None and record.user_id != user_id):
                return None
            return _copy_record(record)

    async def list_task_metadata(
        self,
        *,
        application_id: str,
        user_id: str,
        after: str | None = None,
        limit: int = 100,
    ) -> dict[str, Any]:
        """Return a bounded owner-scoped metadata page without copying private payloads."""
        from .task_inspection import task_metadata, task_page, validate_page

        validate_page(limit)
        async with self._lock:
            records = sorted(
                (
                    item
                    for item in self._tasks.values()
                    if item.application_id == application_id
                    and item.user_id == user_id
                    and (after is None or item.job_id > after)
                ),
                key=lambda item: item.job_id,
            )
            return task_page([task_metadata(item) for item in records[:limit]], limit)

    def _admit(self, record: TaskRecord, now: float) -> bool:
        """Share limits across a named group while unrelated jobs remain runnable."""
        control = self.controls[record.task_name]
        group = control.concurrency_key
        if group and self._running(group) >= control.concurrency_limit:
            return False
        return self._rate_allowed(record, now)

    def _running(self, group: str) -> int:
        """Count only jobs admitted into the shared concurrency group."""
        return sum(
            item.status == "running"
            and self.controls[item.task_name].concurrency_key == group
            for item in self._active_jobs()
        )

    def _rate_allowed(self, record: TaskRecord, now: float) -> bool:
        """Remember admission timestamps locally until the rolling window closes."""
        control = self.controls[record.task_name]
        group = control.concurrency_key
        if control.rate_limit is None:
            return True
        starts = self._starts.setdefault(
            (group, "" if group else record.task_name), deque()
        )
        while starts and starts[0] <= now:
            starts.popleft()
        if len(starts) >= control.rate_limit:
            if self._next_rate is None or starts[0] < self._next_rate:
                self._next_rate = starts[0]
            return False
        starts.append(now + control.period_seconds)
        return True

    def _active_jobs(self) -> Iterator[TaskRecord]:
        """Exclude retained terminal results from scheduling and rate checks."""
        return (self._tasks[key] for key in self._active)

    def _retire(self, key: tuple[str, str], now: float) -> None:
        """Keep a terminal result out of future scans until its retention expires."""
        self._active.remove(key)
        self._held.discard(key)
        if ready := self._results.pop(key, None):
            ready.set()
        heapq.heappush(self._expiries, (now + self._retention, key))

    def _forget_finished(self, now: float) -> None:
        """Discard completed handles and their deduplication keys together."""
        while self._expiries and self._expiries[0][0] <= now:
            _, key = heapq.heappop(self._expiries)
            item = self._tasks.pop(key)
            if item.idempotency_key is not None:
                del self._task_fingerprints[key]
                del self._idempotency[_task_identity(item)]

    def next_delay(self, now: float, cron: bool) -> float | None:
        """Sleep until the next local deadline without polling for remote work."""
        deadlines = self._job_deadlines(now)
        if cron:
            deadlines.extend(
                c.next_run_at for c in self._crons.values() if c.status == "active"
            )
        if self._next_rate is not None:
            deadlines.append(self._next_rate)
        return max(0.0, min(deadlines) - now) if deadlines else None

    def _job_deadlines(self, now: float) -> list[float]:
        """A due but blocked job wakes on capacity release or the rate deadline."""
        deadlines = [
            t.scheduled_at
            for t in self._active_jobs()
            if t.status == "pending" and t.scheduled_at > now
        ]
        if self._expiries:
            deadlines.append(self._expiries[0][0])
        return deadlines

    async def claim_tasks(
        self,
        *,
        application_id: str,
        queues: tuple[str, ...],
        now: float,
        lease_seconds: float,
        limit: int = 1,
    ) -> tuple[TaskRecord, ...]:
        """Start due jobs directly. A local attempt cannot move to another process."""
        async with self._lock:
            self._forget_finished(now)
            self._next_rate = None
            candidates = sorted(
                (
                    item
                    for item in self._active_jobs()
                    if item.application_id == application_id
                    and (application_id, item.job_id) not in self._held
                    and item.queue in queues
                    and item.status == "pending"
                    and item.scheduled_at <= now
                ),
                key=lambda item: (
                    -self.controls[item.task_name].priority,
                    item.scheduled_at,
                    item.job_id,
                ),
            )
            claimed = []
            for item in candidates:
                if not self._admit(item, now):
                    continue
                running = replace(
                    item, status="running", attempt=item.attempt + 1, updated_at=now
                )
                self._tasks[(application_id, item.job_id)] = running
                claimed.append(_copy_record(running))
                if len(claimed) == limit:
                    break
            return tuple(claimed)

    async def finish_task(
        self,
        *,
        application_id: str,
        job_id: str,
        lease_token: str | None,
        now: float,
        status: str,
        result: Any = None,
        failure_code: str | None = None,
        retry_at: float | None = None,
    ) -> bool:
        """Ignore late results from a cancelled attempt."""
        async with self._lock:
            key = (application_id, job_id)
            record = self._tasks.get(key)
            if record is None or record.status != "running":
                return False
            finished = _finish(record, status, now, result, failure_code, retry_at)
            self._tasks[key] = finished
            if finished.status in {"completed", "failed"}:
                self._retire(key, now)
                self._record_cron_outcome(finished)
            return True

    def _record_cron_outcome(self, task: TaskRecord) -> None:
        """Update the schedule streak in the same lock as terminal task state."""

        if task.cron_schedule_id is None:
            return
        key = (task.application_id, task.cron_schedule_id)
        record = self._crons.get(key)
        if record is None or record.user_id != task.user_id:
            return
        self._crons[key] = _cron_outcome(record, task)

    async def cancel_task(
        self, *, application_id: str, user_id: str, job_id: str, now: float
    ) -> bool:
        """Cancel one owner's active work and revoke any in-flight attempt."""

        async with self._lock:
            key = (application_id, job_id)
            record = self._tasks.get(key)
            if (
                record is None
                or record.user_id != user_id
                or record.status not in {"pending", "running"}
            ):
                return False
            self._tasks[key] = _terminal(
                record, "cancelled", now, failure_code="task_cancelled"
            )
            self._retire(key, now)
            publish(self, ("task", application_id))
            return True

    async def create_cron(self, record: CronRecord) -> CronRecord:
        """Create a schedule or return an exact keyed retry without reactivation."""

        async with self._lock:
            key = (record.application_id, record.schedule_id)
            identity = (record.application_id, record.user_id, record.key)
            target = self._cron_keys.get(identity, key)
            existing = self._crons.get(target)
            if existing is not None:
                if _cron_identity(existing) != _cron_identity(
                    record
                ) or cron_fingerprint(existing) != cron_fingerprint(record):
                    raise CronStoreConflictError(
                        "cron identity has a different definition"
                    )
                return _copy_record(existing)
            self._crons[key] = _copy_record(record)
            self._cron_keys[identity] = key
            publish(self, ("cron", record.application_id))
            return _copy_record(record)

    async def get_cron(
        self, *, application_id: str, user_id: str, schedule_id: str
    ) -> CronRecord | None:
        """Read a detached schedule through both ownership predicates."""

        async with self._lock:
            record = self._crons.get((application_id, schedule_id))
            if record is None or record.user_id != user_id:
                return None
            return _copy_record(record)

    async def list_crons(
        self,
        *,
        application_id: str,
        user_id: str,
        after: str | None = None,
        limit: int = 100,
    ) -> tuple[CronRecord, ...]:
        """Return one bounded page from this in-memory reference collection."""

        _validate_limit(limit)
        async with self._lock:
            records = sorted(
                (
                    item
                    for item in self._crons.values()
                    if item.application_id == application_id
                    and item.user_id == user_id
                    and item.schedule_id > (after or "")
                ),
                key=lambda item: item.schedule_id,
            )
            return tuple(_copy_record(item) for item in records[:limit])

    async def list_cron_metadata(
        self,
        *,
        application_id: str,
        user_id: str,
        after: str | None = None,
        limit: int = 100,
    ) -> dict[str, Any]:
        """Project an owner-scoped schedule page without copying task arguments."""
        from .task_inspection import CRON_FIELDS, cron_page, validate_page

        validate_page(limit)
        async with self._lock:
            records = sorted(
                (
                    item
                    for item in self._crons.values()
                    if item.application_id == application_id
                    and item.user_id == user_id
                    and item.schedule_id > (after or "")
                ),
                key=lambda item: item.schedule_id,
            )
            return cron_page(
                [
                    {name: getattr(item, name) for name in CRON_FIELDS}
                    for item in records[:limit]
                ],
                limit,
            )

    async def update_cron(
        self, record: CronRecord, *, expected_revision: int
    ) -> CronRecord:
        """Replace allowed fields only at the current scoped revision."""

        async with self._lock:
            key = (record.application_id, record.schedule_id)
            existing = self._crons.get(key)
            _validate_cron_update(existing, record, expected_revision)
            if existing.status == "cancelled":
                return _copy_record(existing)
            updated = replace(record, revision=existing.revision + 1)
            self._crons[key] = _copy_record(updated)
            publish(self, ("cron", record.application_id))
            return _copy_record(updated)

    async def delete_cron(
        self, *, application_id: str, user_id: str, schedule_id: str
    ) -> bool:
        """Remove one owner's schedule and its reusable authored key."""

        async with self._lock:
            key = (application_id, schedule_id)
            record = self._crons.get(key)
            if record is None or record.user_id != user_id:
                return False
            del self._crons[key]
            del self._cron_keys[_cron_identity(record)]
            return True

    async def list_due_crons(
        self,
        *,
        application_id: str,
        now: float,
        after: tuple[float, str] | None = None,
        limit: int = 100,
    ) -> tuple[CronRecord, ...]:
        """Read active due schedules with a stable timestamp-and-ID cursor."""

        _validate_limit(limit)
        async with self._lock:
            records = sorted(
                (
                    item
                    for item in self._crons.values()
                    if _cron_is_due(item, application_id, now, after)
                ),
                key=lambda item: (item.next_run_at, item.schedule_id),
            )
            return tuple(_copy_record(item) for item in records[:limit])

    async def commit_cron_occurrence(
        self,
        *,
        application_id: str,
        user_id: str,
        schedule_id: str,
        expected_revision: int,
        due_at: float,
        next_run_at: float,
        task: TaskRecord,
    ) -> TaskRecord | None:
        """Use one lock for revision check, task insert and schedule advancement."""

        if next_run_at <= due_at:
            raise ValueError("cron next_run_at must advance")
        async with self._lock:
            key = (application_id, schedule_id)
            record = self._crons.get(key)
            if not _matches_occurrence(record, user_id, expected_revision, due_at):
                return None
            _validate_occurrence_task(record, task)
            queued = self._enqueue(task)
            self._crons[key] = _advance_cron(record, task, next_run_at)
            return _copy_record(queued)


def _task_identity(record: TaskRecord) -> tuple[str, str, str, str]:
    """Scope submitted idempotency keys to the owner and authored task."""

    return (
        record.application_id,
        record.user_id,
        record.task_name,
        record.idempotency_key or "",
    )


def _copy_record(record: Any) -> Any:
    """Avoid sharing caller-owned mutable containers with persisted records."""

    return replace(
        record,
        **{
            item.name: _copy_value(getattr(record, item.name))
            for item in fields(record)
        },
    )


def _cron_is_due(
    record: CronRecord,
    application_id: str,
    now: float,
    after: tuple[float, str] | None,
) -> bool:
    """Apply active and cursor predicates for the in-memory due query."""

    return (
        record.application_id == application_id
        and record.status == "active"
        and record.next_run_at <= now
        and (after is None or (record.next_run_at, record.schedule_id) > after)
    )

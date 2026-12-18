"""Provider-neutral cron policy and atomic occurrence dispatch."""

from __future__ import annotations

from dataclasses import replace
import time
from typing import Any, Mapping
import uuid

from . import context
from .cron import (
    CronConflictError, CronJob, CronNotFoundError, CronRuntimeError, CronUnavailableError,
    _UNSET, _require_croniter, _validate_positive_limit, _validate_schedule, _validate_task_call,
    _registration_for,
)
from ._cron_storage import CronRecord, CronStoreConflictError
from .logging import get_logger
from ._mixed_work import work_id
from .task import CompiledTask, safe_task_arguments


_AUDIT = get_logger("cron.audit")
# Bound CAS retries on status transitions when a worker commits an occurrence outcome concurrently.
_STATUS_UPDATE_ATTEMPTS = 4


def next_occurrence(expression: str, after: float) -> float:
    """Calculate the next UTC occurrence independently of the database driver."""

    _validate_schedule(expression)
    croniter = _require_croniter()
    return float(croniter(expression, after).get_next(float))


class StoredCronRuntime:
    """Enforce authoring policy while providers own atomic durable transitions."""

    def __init__(
        self, manager: Any, store: Any, *, enabled: bool, owner: str | None = None,
        trigger: str = "agent", tasks: Mapping[str, CompiledTask] | None = None,
    ) -> None:
        """Limit a dispatch worker to its queue while administration spans all tasks."""

        self._user_id = owner
        self._trigger = trigger
        self._manager = manager
        self._store = store
        self._enabled = enabled
        self._application = manager.application
        self._tasks = tasks if tasks is not None else {t.name: t for t in self._application.tasks}

    def _owner(self) -> str:
        """Require a serving runtime and current user before any authored query."""

        self._manager._require_ready()
        if not self._enabled or self._store is None:
            raise CronUnavailableError("use harnest serve with cron scheduling enabled")
        return self._user_id if self._user_id is not None else context.current().user_id

    def _audit(self, operation: str, outcome: str) -> None:
        """Attribute direct user administration separately from agent tool execution."""
        _audit(operation, outcome, trigger=self._trigger)

    def _job(self, record: CronRecord) -> CronJob:
        """Return a scoped handle without exposing provider records to tools."""

        return CronJob(
            id=record.schedule_id, key=record.key, expression=record.expression,
            task_name=record.task_name, arguments=record.arguments,
            status=record.status, timezone=record.timezone, _runtime=self,
            max_runs=record.max_runs,
            max_consecutive_failures=record.max_consecutive_failures,
            run_count=record.run_count,
            consecutive_failures=record.consecutive_failures,
        )

    async def _record(self, schedule_id: str) -> CronRecord | None:
        """Fetch one schedule with both application and user predicates."""

        owner = self._owner()
        return await _provider_call(self._store.get_cron(
            application_id=self._application.name, user_id=owner,
            schedule_id=schedule_id,
        ))

    async def _required(self, schedule_id: str) -> CronRecord:
        """Give absent and inaccessible records the same public error."""

        record = await self._record(schedule_id)
        if record is None:
            raise CronNotFoundError("cron job was not found")
        return record

    async def create_dynamic_schedule(
        self, *, key: str, expression: str, task: Any, arguments: Mapping[str, Any],
        max_runs: int | None = None, max_consecutive_failures: int | None = None,
    ) -> CronJob:
        """Validate a deployed target and persist its user-owned, idempotent schedule."""

        owner = self._owner()
        _validate_positive_limit("max_runs", max_runs)
        _validate_positive_limit("max_consecutive_failures", max_consecutive_failures)
        compiled = self._resolve_target(task)
        _validate_task_call(compiled.authored, arguments)
        now = time.time()
        record = CronRecord(
            schedule_id=work_id(self._store, compiled.name, f"cron_{uuid.uuid4().hex}"), application_id=self._application.name,
            user_id=owner, key=key, expression=expression, task_name=compiled.name,
            arguments=safe_task_arguments(arguments), next_run_at=next_occurrence(expression, now),
            created_at=now, updated_at=now,
            max_runs=max_runs, max_consecutive_failures=max_consecutive_failures,
        )
        return self._job(await self._mutation("create", self._store.create_cron(record)))

    def _resolve_target(self, task: Any) -> CompiledTask:
        """Resolve names only to this application's compiler-discovered cron functions."""

        if not isinstance(task, str):
            return self._manager._compiled_for(task)
        compiled = self._tasks.get(f"harnest.{self._application.name}.tasks.cron.{task}")
        # Never import code or register work from a user-supplied string. Only
        # deployed cron functions may be selected through the named API.
        if compiled is None or _registration_for(compiled.authored) is None:
            raise ValueError(f"cron function {task!r} is not registered in this application")
        return compiled

    async def get_dynamic_schedule(self, schedule_id: str) -> CronJob | None:
        """Read an immutable snapshot of one owned job."""

        record = await self._record(schedule_id)
        return None if record is None else self._job(record)

    async def list_dynamic_schedules(self, *, after: str | None, limit: int) -> tuple[CronJob, ...]:
        """Delegate ordering, owner filtering, and pagination to the provider."""

        owner = self._owner()
        records = await _provider_call(self._store.list_crons(
            application_id=self._application.name, user_id=owner, after=after, limit=limit,
        ))
        return tuple(self._job(record) for record in records)

    async def update_dynamic_schedule(
        self, schedule_id: str, *, expression: str | None, arguments: Any = _UNSET, expected_revision: int | None = None
    ) -> CronJob:
        """Apply a revision-checked edit and recalculate its future UTC occurrence."""

        current = await self._required(schedule_id)
        if expected_revision is not None and current.revision != expected_revision:
            raise CronConflictError("cron schedule changed; refresh before editing")
        if current.status == "cancelled":
            raise CronConflictError("cancelled cron jobs cannot be updated")
        compiled = self._tasks.get(current.task_name)
        if compiled is None:
            raise CronConflictError("cron target is unavailable in this deployment")
        values = safe_task_arguments(current.arguments if arguments is _UNSET else arguments)
        _validate_task_call(compiled.authored, values)
        now = time.time()
        expression = current.expression if expression is None else expression
        _validate_schedule(expression)
        record = replace(
            current, expression=expression, arguments=values, updated_at=now,
            next_run_at=(current.next_run_at if expression == current.expression else next_occurrence(expression, now)),
        )
        return self._job(await self._save("update", record))

    async def set_dynamic_schedule_status(self, schedule_id: str, status: str) -> CronJob:
        """Pause, resume, or terminally cancel one owner-scoped schedule."""

        # Reject invalid target states before touching durable storage.
        if status not in {"active", "paused", "cancelled"}:
            raise ValueError("invalid cron status")
        for attempt in range(_STATUS_UPDATE_ATTEMPTS):
            current = await self._required(schedule_id)
            record = _next_status_record(current, status)
            # Idempotent transitions succeed without writing or emitting duplicate conflicts.
            if record is None:
                return self._job(current)
            try:
                saved = await _provider_call(self._store.update_cron(record, expected_revision=record.revision))
            except CronConflictError:
                # Worker occurrence commits and outcomes bump revision concurrently; retry on fresh state before failing.
                if attempt + 1 < _STATUS_UPDATE_ATTEMPTS:
                    continue
                self._audit(status, "failed")
                raise
            except Exception:
                self._audit(status, "failed")
                raise
            self._audit(status, "committed")
            return self._job(saved)
        raise CronConflictError("cron definition or revision conflicts with stored state")

    async def delete_dynamic_schedule(self, schedule_id: str) -> bool:
        """Delete one owned schedule without cancelling already committed jobs."""

        owner = self._owner()
        try:
            changed = await _provider_call(self._store.delete_cron(
                application_id=self._application.name, user_id=owner, schedule_id=schedule_id,
            ))
        except Exception:
            self._audit("delete", "failed")
            raise
        self._audit("delete", "committed" if changed else "unchanged")
        return changed

    async def _save(self, operation: str, record: CronRecord) -> CronRecord:
        """Keep optimistic concurrency and audit handling consistent for mutations."""

        return await self._mutation(operation, self._store.update_cron(record, expected_revision=record.revision))

    async def _mutation(self, operation: str, call: Any) -> CronRecord:
        """Translate provider conflicts without exposing private values."""

        try:
            result = await _provider_call(call)
        except Exception:
            self._audit(operation, "failed")
            raise
        self._audit(operation, "committed")
        return result

    async def dispatch(self, now: float) -> None:
        """Drain a bounded due page; persisted next-run cursors survive restarts."""

        if not self._enabled or self._store is None:
            return
        records = await self._store.list_due_crons(application_id=self._application.name, now=now, limit=100)
        for record in records:
            await self._dispatch_record(record)

    async def _dispatch_record(self, record: CronRecord) -> None:
        """Commit an occurrence and advance its schedule in the same provider operation."""

        compiled = self._tasks.get(record.task_name)
        if compiled is None or not _valid_call(compiled, record.arguments):
            try:
                await self._save("reconcile", replace(record, status="paused", updated_at=time.time()))
            except CronConflictError:
                pass
            return
        task = self._manager._cron_task_record(compiled, record)
        try:
            result = await self._store.commit_cron_occurrence(
                application_id=record.application_id, user_id=record.user_id,
                schedule_id=record.schedule_id, expected_revision=record.revision,
                due_at=record.next_run_at, next_run_at=next_occurrence(record.expression, record.next_run_at), task=task,
            )
        except Exception:
            self._audit("enqueue", "failed")
            raise
        if result is not None:
            self._audit("enqueue", "committed")


def _next_status_record(current: CronRecord, status: str) -> CronRecord | None:
    """Validate a status transition against fresh state and build the updated record, or None if unchanged."""

    # Terminal cancellation cannot be reversed even after a concurrent refresh.
    if current.status == "cancelled" and status != "cancelled":
        raise CronConflictError("cancelled cron jobs cannot be resumed or paused")
    # Re-verify run and failure limits against fresh state on every retry attempt.
    if status == "active" and _limit_reached(current):
        raise CronConflictError("cron schedule has reached its run or failure limit")
    # Idempotent transitions need no storage write.
    if current.status == status:
        return None
    now = time.time()
    return replace(
        current, status=status, updated_at=now,
        next_run_at=(next_occurrence(current.expression, now) if status == "active" else current.next_run_at),
    )


def _limit_reached(record: CronRecord) -> bool:
    """Refuse resumed schedules whose durable limits have already been spent."""

    return ((record.max_runs is not None and record.run_count >= record.max_runs)
            or (record.max_consecutive_failures is not None
                and record.consecutive_failures >= record.max_consecutive_failures))


def _valid_call(compiled: Any, arguments: Mapping[str, Any]) -> bool:
    """Pause persisted schedules when their authored target signature changes."""

    try:
        _validate_task_call(compiled.authored, arguments)
    except TypeError:
        return False
    return True


def _audit(operation: str, outcome: str, *, trigger: str = "agent") -> None:
    """Emit provider-independent mutation signals without customer payloads."""

    trigger = "cron" if operation in {"enqueue", "reconcile"} else trigger
    _AUDIT.info(f"task.cron.{operation}", operation=operation, trigger=trigger, outcome=outcome)


async def _provider_call(call: Any) -> Any:
    """Prevent database diagnostics and private parameters escaping through tools."""

    try:
        return await call
    except CronStoreConflictError:
        raise CronConflictError("cron definition or revision conflicts with stored state") from None
    except KeyError:
        raise CronNotFoundError("cron job was not found") from None
    except Exception:
        raise CronRuntimeError("cron storage operation failed") from None

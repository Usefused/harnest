"""Shared task lease, retry and cron handoff invariants."""

from __future__ import annotations

from collections.abc import Iterable, Mapping
from dataclasses import replace
from typing import Any

from ._claim_controls import ClaimControls
from ._task_storage import TaskRecord
from ._cron_storage import CronRecord, CronStoreConflictError


def _cron_identity(record: CronRecord) -> tuple[str, str, str]:
    """Return the immutable authored schedule key scope."""

    return record.application_id, record.user_id, record.key


def _copy_value(value: Any) -> Any:
    """Detach JSON containers, including read-only runtime mappings."""

    if isinstance(value, Mapping):
        return {key: _copy_value(item) for key, item in value.items()}
    if isinstance(value, list):
        return [_copy_value(item) for item in value]
    if isinstance(value, tuple):
        return tuple(_copy_value(item) for item in value)
    return value


def _owns_lease(record: TaskRecord | None, token: str, now: float) -> bool:
    """Reject stale attempts even before another worker reclaims the job."""

    return (
        record is not None
        and record.status == "running"
        and record.lease_token == token
        and record.lease_expires_at is not None
        and record.lease_expires_at > now
    )


def _terminal(
    record: TaskRecord,
    status: str,
    now: float,
    *,
    result: Any = None,
    failure_code: str | None = None,
) -> TaskRecord:
    """Retain recoverable outcome while erasing execution inputs and authority."""

    return replace(
        record,
        status=status,
        result=_copy_value(result),
        failure_code=failure_code,
        arguments={},
        invocation=None,
        agent_permissions=None,
        lease_token=None,
        lease_expires_at=None,
        updated_at=now,
    )


def _finish(
    record: TaskRecord,
    status: str,
    now: float,
    result: Any,
    failure_code: str | None,
    retry_at: float | None,
) -> TaskRecord:
    """Apply shared retry limits before choosing payload retention policy."""

    if status != "pending":
        return _terminal(record, status, now, result=result, failure_code=failure_code)
    if record.attempt > record.max_retries:
        return _terminal(record, "failed", now, failure_code="task_failed")
    return replace(
        record,
        status="pending",
        scheduled_at=retry_at,
        lease_token=None,
        lease_expires_at=None,
        updated_at=now,
    )


def _validate_limit(limit: int) -> None:
    """Reject unbounded or ambiguous page and claim sizes."""

    if type(limit) is not int or not 1 <= limit <= 1000:
        raise ValueError("limit must be an integer from 1 to 1000")


def _validate_claim_options(now: float, lease_seconds: float, limit: int) -> None:
    """Require forward-moving execution leases and a bounded claim batch."""

    import math

    _validate_limit(limit)
    if not math.isfinite(now) or not math.isfinite(lease_seconds) or lease_seconds <= 0:
        raise ValueError("lease requires finite now and positive lease_seconds")


def _validate_finish(status: str, now: float, retry_at: float | None) -> None:
    """Prevent invalid outcome states from entering the reference store."""

    if status not in {"pending", "completed", "failed"}:
        raise ValueError("finish status must be pending, completed or failed")
    if status == "pending" and (retry_at is None or retry_at < now):
        raise ValueError("retry requires retry_at >= now")


def _validate_cron_update(
    existing: CronRecord | None, incoming: CronRecord, expected_revision: int
) -> None:
    """Enforce owner, immutable identity, revision and terminal cancellation."""

    if existing is None or existing.user_id != incoming.user_id:
        raise KeyError(incoming.schedule_id)
    if (
        _cron_identity(existing) != _cron_identity(incoming)
        or existing.task_name != incoming.task_name
    ):
        raise CronStoreConflictError("cron identity is immutable")
    if existing.revision != expected_revision:
        raise CronStoreConflictError("cron revision changed")
    if existing.status == "cancelled" and incoming != existing:
        raise CronStoreConflictError("cancelled cron cannot change")


def _matches_occurrence(
    record: CronRecord | None, user_id: str, revision: int, due_at: float
) -> bool:
    """Recheck the complete claimed schedule identity before enqueueing."""

    return (
        record is not None
        and record.user_id == user_id
        and record.status == "active"
        and record.revision == revision
        and record.next_run_at == due_at
        and (record.max_runs is None or record.run_count < record.max_runs)
        and (
            record.max_consecutive_failures is None
            or record.consecutive_failures < record.max_consecutive_failures
        )
    )


def _advance_cron(record: CronRecord, task: TaskRecord, next_run_at: float) -> CronRecord:
    """Count a committed occurrence and stop scheduling when its run limit is met."""
    runs = record.run_count + 1
    capped = record.max_runs is not None and runs >= record.max_runs
    return replace(
        record, next_run_at=next_run_at, revision=record.revision + 1,
        updated_at=task.created_at, run_count=runs,
        status="cancelled" if capped else record.status,
    )


def _cron_outcome(record: CronRecord, task: TaskRecord) -> CronRecord:
    """Reset or advance the failure streak without reopening a paused schedule."""
    failures = 0 if task.status == "completed" else record.consecutive_failures + 1
    limit = record.max_consecutive_failures
    return replace(
        record, consecutive_failures=failures, revision=record.revision + 1,
        updated_at=task.updated_at,
        status="cancelled" if limit is not None and failures >= limit else record.status,
    )


def _validate_occurrence_task(record: CronRecord, task: TaskRecord) -> None:
    """Keep the atomic handoff within the selected schedule's owner and target."""

    if (record.application_id, record.user_id, record.task_name) != (
        task.application_id,
        task.user_id,
        task.task_name,
    ):
        raise CronStoreConflictError("cron occurrence task has different ownership")
    if record.arguments != task.arguments:
        raise CronStoreConflictError("cron occurrence task has different arguments")
    if task.cron_schedule_id != record.schedule_id:
        raise CronStoreConflictError("cron occurrence task has different schedule")


def validate_groups(controls: Iterable[ClaimControls]) -> None:
    """Reject incompatible policies for the same shared permit pool."""
    groups: dict[str, tuple[int, int | None, float]] = {}
    for control in controls:
        if control.concurrency_key:
            policy = (
                control.concurrency_limit,
                control.rate_limit,
                control.period_seconds,
            )
            if groups.setdefault(control.concurrency_key, policy) != policy:
                raise ValueError(
                    "tasks sharing a concurrency_key need identical limits"
                )

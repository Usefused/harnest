"""Harnest worker persistence using leased records and versioned schedule dispatch."""

from __future__ import annotations

from dataclasses import replace
import struct
from typing import Any

from ._claim_controls import ClaimControls
from ._cron_storage import CronRecord, CronStoreConflictError, cron_fingerprint
from ._durability_records import DurableRecords
from ._durability_types import Record
from ._json import json_value
from ._runtime_events import publish
from ._record_checkpoints import digest
from ._task_storage import TaskRecord, TaskStoreConflictError, task_fingerprint
from ._work_validation import (
    _finish,
    _matches_occurrence,
    _owns_lease,
    _terminal,
    _validate_claim_options,
    _validate_cron_update,
    _validate_finish,
    _validate_limit,
    _validate_occurrence_task,
)


def _job(row: Record) -> TaskRecord:
    """Restore tuple grants without confusing empty grants with unrestricted jobs."""

    fields = dict(row.value["job"])
    if fields["agent_permissions"] is not None:
        fields["agent_permissions"] = tuple(fields["agent_permissions"])
    return TaskRecord(**fields)


def work_source(store: object) -> object:
    """Use provider identity across independent task, cron and signal gateways."""
    return store.records.store if isinstance(store, RecordWork) else store


def _queue(application: str, queue: str) -> str:
    """Scope claims at the datastore, before any lease can be acquired."""

    return "task." + digest(application, queue)[:48]


def _owner(application: str, user: str) -> str:
    """Partition inspection pages without embedding user identities in indexes."""

    return digest(application, user) + "/"


def _due_key(app: str, timestamp: float, identity: str) -> str:
    """Sort nonnegative epoch seconds lexically with an ID tie breaker."""

    return digest(app) + "/" + struct.pack(">d", timestamp).hex() + "/" + identity


def _schedule(row: Record) -> CronRecord:
    """Read schedule fields separately from an undelivered occurrence."""

    return CronRecord(**row.value["schedule"])


class RecordWork:
    """Adapt the shared durability gateway to the task and schedule workers."""

    def __init__(self, records: DurableRecords, tasks: Any = (), retention: int = 604800) -> None:
        """Borrow the registry's provider and codec."""

        self.records = records
        self.retention = retention
        self.controls = {
            t.name: (t.queue, t.definition.controls)
            for t in tasks
            if t.definition.controls.required
        }
        if self.controls:
            self.records.require_tier(3, "concurrency_key, rate_limit and priority")
            self._validate_groups()

    def _validate_groups(self) -> None:
        """Reject incompatible policies for the same shared permit pool."""
        groups: dict[str, tuple[int, int | None, float]] = {}
        for _, control in self.controls.values():
            if control.concurrency_key:
                policy = (control.concurrency_limit, control.rate_limit, control.period_seconds)
                if groups.setdefault(control.concurrency_key, policy) != policy:
                    raise ValueError("tasks sharing a concurrency_key need identical limits")

    def _lanes(self, app: str, queues: tuple[str, ...]) -> list[tuple[str, ClaimControls]]:
        """Poll higher-priority lanes first without decrypting or scanning job payloads."""
        lanes = [(_queue(app, queue), ClaimControls()) for queue in queues]
        for name, (queue, control) in self.controls.items():
            if queue in queues:
                group = digest(app, control.concurrency_key) if control.concurrency_key else None
                lanes.append(
                    (_queue(app, queue + "/" + name), replace(control, concurrency_key=group))
                )
        return sorted(lanes, key=lambda item: -item[1].priority)

    async def _permit(self, row: Record, now: float, expiry: float | None) -> bool:
        """Keep admission capacity fenced by the worker's current lease token."""
        job = _job(row)
        if job.task_name not in self.controls or not row.lease_token:
            return True
        controls = dict(self._lanes(job.application_id, (job.queue,)))[row.kind]
        store: Any = self.records.store
        return await store.update_claim_permit(
            row.kind, controls=controls, lease_token=row.lease_token, now=now, expires_at=expiry
        )

    async def start(self) -> None:
        """The registry starts the underlying provider once."""

    async def close(self) -> None:
        """The registry closes storage after all workers stop."""

    async def _alias(self, kind: str, key: str, identity: str) -> str:
        """Deduplicate concurrent submissions before materializing the winning ID."""

        row = await self.records.put_record(kind, key, identity, if_absent=True)
        if row is None:
            row = await self.records.get_record(kind, key)
        if row is None:
            raise RuntimeError("identity removed during submission")
        return row.value

    async def enqueue_task(self, record: TaskRecord) -> TaskRecord:
        """Store the immutable enqueue fingerprint alongside the mutable job."""

        app, user = record.application_id, record.user_id
        if record.idempotency_key is not None:
            alias = digest(app, user, record.task_name, record.idempotency_key)
            identity = await self._alias("task_key", alias, record.job_id)
            record = replace(record, job_id=identity)
        key = digest(app, record.job_id)
        lane = (
            record.queue + "/" + record.task_name
            if record.task_name in self.controls
            else record.queue
        )
        kind = _queue(app, lane)
        if await self._alias("task_location", key, kind) != kind:
            raise TaskStoreConflictError("task queue changed")
        fingerprint = task_fingerprint(record)
        row = await self.records.put_record(
            kind,
            key,
            {"job": json_value(record), "fingerprint": fingerprint},
            if_absent=True,
            due_at=record.scheduled_at,
        )
        created = row is not None
        if not row:
            row = await self.records.get_record(kind, key)
        if not row or row.value["fingerprint"] != fingerprint or _job(row).user_id != user:
            raise TaskStoreConflictError("task identity has a different definition")
        await self.records.put_record(
            "task_owner",
            _owner(app, user) + record.job_id,
            {"kind": kind, "key": key},
            if_absent=True,
        )
        if created:
            publish(self.records.store, ("task", app), due_at=record.scheduled_at)
        return _job(row)

    async def _job_row(self, app: str, identity: str) -> Record | None:
        """Resolve a job without requiring its caller to know the worker queue."""

        key = digest(app, identity)
        location = await self.records.get_record("task_location", key)
        return await self.records.get_record(location.value, key) if location else None

    async def get_task(
        self, *, application_id: str, job_id: str, user_id: str | None = None
    ) -> TaskRecord | None:
        """Enforce the owner when reading from a user-facing handle."""

        row = await self._job_row(application_id, job_id)
        if row is None or (user_id is not None and _job(row).user_id != user_id):
            return None
        return _job(row)

    async def _save(self, row: Record, job: TaskRecord) -> bool:
        """Fence attempts by the storage version, including any intervening reclaim."""

        due = job.scheduled_at if job.status in {"pending", "running"} else None
        deadline = self._terminal_deadline(job)
        saved = await self.records.put_record(
            row.kind,
            row.key,
            {**row.value, "job": json_value(job)},
            expected_version=row.version,
            due_at=due,
            lease_token=job.lease_token,
            lease_expires_at=job.lease_expires_at,
            expires_at=deadline,
        )
        if saved is None:
            return False
        if deadline:
            await self._expire_job(row, job, deadline)
        if not job.lease_token:
            await self._permit(row, job.updated_at, None)
        if job.cron_schedule_id and job.status in {"completed", "failed"}:
            await self._outcome(job)
        if job.status == "pending":
            publish(self.records.store, ("task", job.application_id), due_at=due)
        return True

    async def _expire_job(self, row: Record, job: TaskRecord, deadline: float) -> None:
        """Age out owner and idempotency indexes together with private job results."""
        from ._journal import prefix, retain_results

        app, user = job.application_id, job.user_id
        aliases = [("task_owner", _owner(app, user) + job.job_id), ("task_location", row.key)]
        if job.idempotency_key is not None:
            aliases.append(("task_key", digest(app, user, job.task_name, job.idempotency_key)))
        for kind, key in aliases:
            alias = await self.records.get_record(kind, key)
            if alias:
                await self.records.put_record(
                    kind, key, alias.value, expected_version=alias.version, expires_at=deadline
                )
        session = (_job(row).invocation or {}).get("session_id", "")
        key = prefix(app, user, session, job.job_id, True)
        if job.status == "cancelled":
            from ._wake import discard_waits

            await discard_waits(self.records, app, key, task=True)
        await retain_results(self.records, key, deadline)

    def _terminal_deadline(self, job: TaskRecord) -> float | None:
        """Expire finished job results independently of authored scheduling time."""
        import time

        return (
            time.time() + self.retention
            if job.status in {"completed", "failed", "cancelled"}
            else None
        )

    async def suspend_task(self, job: TaskRecord) -> None:
        """Release a task without charging its next claim against the retry budget."""
        import time

        now = time.time()
        row = await self._owned(job.application_id, job.job_id, job.lease_token or "", now)
        if row:
            await self._save(
                row,
                replace(
                    job,
                    status="waiting",
                    attempt=job.attempt - 1,
                    updated_at=now,
                    lease_token=None,
                    lease_expires_at=None,
                ),
            )

    async def wake_tasks(self, application: str, now: float) -> None:
        """Publish the answer before requeueing a suspended job."""
        from ._wake import timer_kind, record_answer, consume, retry_timer

        timers = await self.records.claim_due_records(
            timer_kind(application, True), now=now, lease_seconds=5, limit=100
        )
        for timer in timers:
            row = await self._job_row(application, timer.value["run"])
            if row and _job(row).status == "running":
                await retry_timer(self.records, timer, now)
                continue
            if row and _job(row).status == "waiting":
                await record_answer(self.records, timer)
                if not await self._save(
                    row, replace(_job(row), status="pending", scheduled_at=now)
                ):
                    continue
            await consume(self.records, timer)

    async def claim_tasks(
        self,
        *,
        application_id: str,
        queues: tuple[str, ...],
        now: float,
        lease_seconds: float,
        limit: int = 1,
    ) -> tuple[TaskRecord, ...]:
        """Take only jobs from the application's declared queues."""

        _validate_claim_options(now, lease_seconds, limit)
        claimed = []
        lanes = self._lanes(application_id, queues)
        ordinary = [kind for kind, control in lanes if not control.required]
        for kind, control in lanes:
            options = dict(now=now, lease_seconds=lease_seconds, limit=limit - len(claimed))
            if control.required:
                rows = await self.records.controlled(kind, control, **options)
            elif ordinary:
                rows = await self._claim_ordinary(
                    ordinary, now, lease_seconds, limit - len(claimed)
                )
                ordinary = []
            else:
                continue
            for row in rows:
                job = await self._start_attempt(row, now)
                if job:
                    claimed.append(job)
            if len(claimed) == limit:
                break
        return tuple(claimed)

    async def _claim_ordinary(
        self, kinds: list[str], now: float, seconds: float, limit: int
    ) -> tuple[Record, ...]:
        """Merge queue heads in due order before spending any attempts."""
        if len(kinds) == 1:
            return await self.records.claim_due_records(
                kinds[0], now=now, lease_seconds=seconds, limit=limit
            )
        candidates: list[Record] = []
        for kind in kinds:
            batch = await self.records.claim_due_records(
                kind, now=now, lease_seconds=seconds, limit=limit
            )
            for row in batch:
                job = _job(row)
                if job.attempt > job.max_retries:
                    await self._save(row, _terminal(job, "failed", now, failure_code="task_failed"))
                else:
                    candidates.append(row)
            candidates.sort(key=lambda item: (item.due_at, _job(item).job_id))
            # Keep only a bounded top page. A competing cancellation or takeover
            # wins against releasing the temporary lease via expected_version.
            for row in candidates[limit:]:
                await self.records.put_record(
                    row.kind, row.key, row.value, expected_version=row.version, due_at=row.due_at
                )
            del candidates[limit:]
        return tuple(candidates)

    async def _start_attempt(self, row: Record, now: float) -> TaskRecord | None:
        """Publish a running attempt only while the claim remains current."""
        job = _job(row)
        if job.attempt > job.max_retries:
            await self._save(row, _terminal(job, "failed", now, failure_code="task_failed"))
            return None
        attempt = replace(
            job,
            status="running",
            attempt=job.attempt + 1,
            updated_at=now,
            lease_token=row.lease_token,
            lease_expires_at=row.lease_expires_at,
        )
        return attempt if await self._save(row, attempt) else None

    async def _owned(self, app: str, identity: str, token: str, now: float) -> Record | None:
        """A claim immediately invalidates the old token, even before attempt publication."""

        row = await self._job_row(app, identity)
        if row and row.lease_token == token and _owns_lease(_job(row), token, now):
            return row
        return None

    async def renew_task_lease(
        self,
        *,
        application_id: str,
        job_id: str,
        lease_token: str,
        now: float,
        lease_seconds: float,
    ) -> bool:
        """Renew only the current unexpired attempt."""

        _validate_claim_options(now, lease_seconds, 1)
        row = await self._owned(application_id, job_id, lease_token, now)
        if row and not await self._permit(row, now, now + lease_seconds):
            return False
        return bool(
            row
            and await self._save(
                row, replace(_job(row), updated_at=now, lease_expires_at=now + lease_seconds)
            )
        )

    async def finish_task(
        self,
        *,
        application_id: str,
        job_id: str,
        lease_token: str,
        now: float,
        status: str,
        result: Any = None,
        failure_code: str | None = None,
        retry_at: float | None = None,
    ) -> bool:
        """Scrub terminal input or reschedule an owned retry."""

        _validate_finish(status, now, retry_at)
        row = await self._owned(application_id, job_id, lease_token, now)
        return bool(
            row
            and await self._save(
                row, _finish(_job(row), status, now, result, failure_code, retry_at)
            )
        )

    async def cancel_task(
        self, *, application_id: str, user_id: str, job_id: str, now: float
    ) -> bool:
        """Invalidate a live attempt without exposing other owners' jobs."""

        row = await self._job_row(application_id, job_id)
        if (
            not row
            or _job(row).user_id != user_id
            or _job(row).status not in {"pending", "running", "waiting"}
        ):
            return False
        return await self._save(
            row, _terminal(_job(row), "cancelled", now, failure_code="task_cancelled")
        )

    async def list_task_metadata(
        self, *, application_id: str, user_id: str, after: str | None = None, limit: int = 100
    ) -> dict[str, Any]:
        """Batch the owner page by queue and expose only inspection fields."""

        from .task_inspection import task_metadata, task_page, validate_page

        validate_page(limit)
        prefix = _owner(application_id, user_id)
        page = await self.records.list_records(
            "task_owner", prefix, limit=limit, cursor=prefix + after if after else None
        )
        groups: dict[str, list[str]] = {}
        for row in page.records:
            groups.setdefault(row.value["kind"], []).append(row.value["key"])
        jobs = {}
        for kind, keys in groups.items():
            jobs.update(await self.records.read_many(kind, keys))
        return task_page(
            [
                task_metadata(_job(jobs[row.value["key"]]))
                for row in page.records
                if row.value["key"] in jobs
            ],
            limit,
        )

    async def create_cron(self, record: CronRecord) -> CronRecord:
        """Keep retries bound to the original schedule even after cancellation."""

        app, user = record.application_id, record.user_id
        identity = await self._alias("cron_key", digest(app, user, record.key), record.schedule_id)
        record = replace(record, schedule_id=identity)
        key = _owner(app, user) + identity
        await self.records.put_record("cron", key, {"schedule": json_value(record)}, if_absent=True)
        row = await self.records.get_record("cron", key)
        if (
            not row
            or _schedule(row).key != record.key
            or cron_fingerprint(_schedule(row)) != cron_fingerprint(record)
        ):
            raise CronStoreConflictError("cron identity has a different definition")
        await self._index(_schedule(row))
        return _schedule(row)

    async def _index(self, record: CronRecord, *, committed: bool = True) -> None:
        """Index an active cursor and announce it only after the schedule commits."""

        if record.status == "active":
            key = _due_key(record.application_id, record.next_run_at, record.schedule_id)
            await self.records.put_record(
                "cron_due", key, _owner(record.application_id, record.user_id) + record.schedule_id
            )
            if committed:
                publish(self.records.store, ("cron", record.application_id), due_at=record.next_run_at)

    async def _current(self, key: str) -> Record | None:
        """Drain a committed occurrence before allowing another schedule mutation."""

        row = await self.records.get_record("cron", key)
        while row and "occurrence" in row.value:
            # The cursor and the occurrence commit in one CAS. A crash before
            # enqueue leaves an idempotent handoff for the next reader.
            fields = dict(row.value["occurrence"])
            if fields["agent_permissions"] is not None:
                fields["agent_permissions"] = tuple(fields["agent_permissions"])
            await self.enqueue_task(TaskRecord(**fields))
            await self._index(_schedule(row))
            await self.records.put_record(
                "cron", key, {"schedule": row.value["schedule"]}, expected_version=row.version
            )
            row = await self.records.get_record("cron", key)
        return row

    async def get_cron(
        self, *, application_id: str, user_id: str, schedule_id: str
    ) -> CronRecord | None:
        """Restrict exact lookups to the owner partition."""

        row = await self._current(_owner(application_id, user_id) + schedule_id)
        return _schedule(row) if row else None

    async def list_crons(
        self, *, application_id: str, user_id: str, after: str | None = None, limit: int = 100
    ) -> tuple[CronRecord, ...]:
        """Read a bounded owner page in stable ID order."""

        _validate_limit(limit)
        prefix = _owner(application_id, user_id)
        page = await self.records.list_records(
            "cron", prefix, limit=limit, cursor=prefix + after if after else None
        )
        return tuple(_schedule(row) for row in page.records)

    async def list_cron_metadata(
        self, *, application_id: str, user_id: str, after: str | None = None, limit: int = 100
    ) -> dict[str, Any]:
        """Expose only schedule metadata for administration."""

        from .task_inspection import CRON_FIELDS, cron_page, validate_page

        validate_page(limit)
        items = await self.list_crons(
            application_id=application_id, user_id=user_id, after=after, limit=limit
        )
        return cron_page(
            [{key: getattr(item, key) for key in CRON_FIELDS} for item in items], limit
        )

    async def update_cron(self, record: CronRecord, *, expected_revision: int) -> CronRecord:
        """Recheck ownership and revision before publishing a schedule edit."""

        row = await self._current(
            _owner(record.application_id, record.user_id) + record.schedule_id
        )
        _validate_cron_update(_schedule(row) if row else None, record, expected_revision)
        assert row is not None
        if _schedule(row).status == "cancelled":
            return _schedule(row)
        updated = replace(record, revision=expected_revision + 1)
        await self._index(updated, committed=False)
        if not await self.records.put_record(
            "cron", row.key, {"schedule": json_value(updated)}, expected_version=row.version
        ):
            raise CronStoreConflictError("cron revision changed")
        # A dispatcher may have discarded the prepublished hint while the
        # old revision was visible. Refresh it after the CAS as well.
        await self._index(updated)
        return updated

    async def delete_cron(self, *, application_id: str, user_id: str, schedule_id: str) -> bool:
        """Finish committed handoffs before freeing the authored key."""

        row = await self._current(_owner(application_id, user_id) + schedule_id)
        if not row or not await self.records.delete_record(
            "cron", row.key, expected_version=row.version
        ):
            return False
        await self.records.delete_record(
            "cron_key", digest(application_id, user_id, _schedule(row).key)
        )
        return True

    async def list_due_crons(
        self,
        *,
        application_id: str,
        now: float,
        after: tuple[float, str] | None = None,
        limit: int = 100,
    ) -> tuple[CronRecord, ...]:
        """Walk only due index pages and discard superseded cursor hints."""

        _validate_limit(limit)
        prefix = digest(application_id) + "/"
        cursor = _due_key(application_id, *after) if after else None
        result = []
        while len(result) < limit:
            page = await self.records.list_records(
                "cron_due", prefix, limit=limit - len(result), cursor=cursor
            )
            rows = await self.records.read_many("cron", [item.value for item in page.records])
            for item in page.records:
                if item.key > _due_key(application_id, now, chr(0x10FFFF)):
                    return tuple(result)
                current = await self._due(item, rows.get(item.value))
                if current:
                    result.append(current)
            cursor = page.next_cursor
            if cursor is None:
                break
        return tuple(result)

    async def _due(self, index: Record, row: Record | None) -> CronRecord | None:
        """Reconcile interrupted handoffs and remove stale index generations."""

        if row and "occurrence" in row.value:
            row = await self._current(index.value)
        if row:
            schedule = _schedule(row)
            if schedule.status == "active" and index.key == _due_key(
                schedule.application_id, schedule.next_run_at, schedule.schedule_id
            ):
                return schedule
        await self.records.delete_record(index.kind, index.key, expected_version=index.version)
        return None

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
        """Publish the exact occurrence and next cursor with one conditional write."""

        if next_run_at <= due_at:
            raise ValueError("cron next_run_at must advance")
        key = _owner(application_id, user_id) + schedule_id
        row = await self._current(key)
        if not row or not _matches_occurrence(_schedule(row), user_id, expected_revision, due_at):
            return None
        record = _schedule(row)
        _validate_occurrence_task(record, task)
        existing = await self._job_row(application_id, task.job_id)
        if existing and existing.value["fingerprint"] != task_fingerprint(task):
            raise TaskStoreConflictError("task identity has a different definition")
        runs = record.run_count + 1
        capped = record.max_runs is not None and runs >= record.max_runs
        updated = replace(
            record,
            next_run_at=next_run_at,
            revision=expected_revision + 1,
            run_count=runs,
            updated_at=task.created_at,
            status="cancelled" if capped else "active",
        )
        value = {"schedule": json_value(updated), "occurrence": json_value(task)}
        if not await self.records.put_record("cron", key, value, expected_version=row.version):
            return None
        await self._current(key)
        return task

    async def _outcome(self, job: TaskRecord) -> None:
        """Apply a terminal occurrence to the current schedule's failure streak."""

        key = _owner(job.application_id, job.user_id) + str(job.cron_schedule_id)
        while row := await self._current(key):
            record = _schedule(row)
            failures = 0 if job.status == "completed" else record.consecutive_failures + 1
            capped = (
                record.max_consecutive_failures is not None
                and failures >= record.max_consecutive_failures
            )
            updated = replace(
                record,
                consecutive_failures=failures,
                updated_at=job.updated_at,
                revision=record.revision + 1,
                status="cancelled" if capped else record.status,
            )
            if await self.records.put_record(
                "cron", key, {"schedule": json_value(updated)}, expected_version=row.version
            ):
                return

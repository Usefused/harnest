"""Harnest-owned workers over public database-neutral persistence contracts."""

from __future__ import annotations

import asyncio
from contextlib import nullcontext
from contextvars import Context
from dataclasses import replace
import hashlib
import time
from typing import Any, Mapping
import uuid

from ._cron_storage import CronRecord, CronStoreConflictError
from . import context
from .context import ContextUnavailableError
from .logging import get_logger
from .runtime_cron_store import StoredCronRuntime, next_occurrence
from .runtime_contract import SessionConflictError
from .runtime_task import (
    TaskExecutionRuntime,
    TaskRuntimeError,
    _capture_invocation,
    _capture_agent_permissions,
    _native_idempotency_key,
    _task_result,
    _validated_snapshot,
    _validated_agent_permissions,
)
from .task import (
    TaskHandle,
    bind_task_runtime,
    release_task_runtime,
    safe_task_arguments,
    safe_task_result,
)
from ._task_storage import TaskRecord, TaskStoreConflictError
from ._record_work import RecordWork, work_source
from ._local_work import LocalWork
from ._mixed_work import MixedWork, work_id
from ._runtime_events import Subscription, publish
from ._journal import Execution, current, execution
from ._wake import Parked, announce, timer_kind


_AUDIT = get_logger("task.audit")
_LEASE_SECONDS = 30.0
_MAX_ACTIVE_JOBS = 10


class ProviderTaskRuntimeManager(TaskExecutionRuntime):
    """Run the compiler-selected local or durable queue and its schedules."""

    def __init__(self, application: Any, *, manage_storage: bool = True, **options: Any) -> None:
        """Bind explicit storage and retain ownership of only the worker loop."""

        super().__init__(application, **options)
        self._store = application.runtime_capabilities.task_store
        if self._store is None:
            raise TaskRuntimeError(
                "compiled tasks require a queue. Recompile the application to use the default "
                "queue or configure @lifecycle.storage.durability for persistent storage"
            )
        self._manage_storage = manage_storage
        self._dynamic_cron = StoredCronRuntime(
            self,
            application.runtime_capabilities.cron_store,
            enabled=self._enable_cron,
        )
        if self._crons and application.runtime_capabilities.cron_store is None:
            raise TaskRuntimeError(
                "compiled cron declarations require a task and cron queue"
            )
        self._active_jobs: dict[asyncio.Task[Any], str] = {}
        self._changes: list[tuple[Any, Subscription]] = []
        self._borrowed: dict[str, Any] = {}

    async def _start_locked(self) -> None:
        """Start provider-owned workers only after managed resources are ready."""

        if self._manage_storage:
            await self._store.start()
        # Register before scheduling or accepting work, including delayed first jobs.
        app = self._application.name
        stores = self._store.targets if isinstance(self._store, MixedWork) else (self._store,)
        for store in stores:
            topics = [("task", app), ("cron", app)]
            if isinstance(store, RecordWork):
                topics.append(("timer", timer_kind(app, True)))
            self._changes.append((store, Subscription(work_source(store), *topics)))
        if self._enable_cron:
            await self._register_static_schedules()
        for compiled in self._tasks:
            bind_task_runtime(compiled.authored, self)
        # Lazy startup can happen inside a tool. Background jobs must not inherit
        # that caller's ContextVars or authorization capabilities.
        self._worker = Context().run(
            asyncio.create_task, self._run_worker(), name=f"harnest-tasks-{self._application.name}"
        )
        self._worker.add_done_callback(self._worker_done)

    def _require_ready(self) -> None:
        """Surface worker failure without assuming a database client type."""

        if self._state != "started":
            raise TaskRuntimeError("task runtime is not started")
        if self._worker_failure is not None:
            raise self._worker_failure

    def _audit_runtime(self, operation: str, trigger: str, outcome: str) -> None:
        """Emit payload-safe continuation diagnostics through the worker logger."""

        _audit(operation, trigger, outcome)

    async def defer(
        self,
        task_value: Any,
        arguments: Mapping[str, Any],
        *,
        idempotency_key: str | None,
        schedule_in: float | None,
    ) -> TaskHandle:
        """Persist a scoped job with stable replay identity and private arguments."""

        await self.start()
        compiled = self._compiled_for(task_value)
        snapshot = _capture_invocation()
        if idempotency_key is None:
            idempotency_key = _native_idempotency_key(
                self._application, compiled, arguments, snapshot
            )
        return await self._defer_compiled(
            compiled,
            arguments,
            snapshot,
            _capture_agent_permissions(),
            trigger="agent" if snapshot is not None else "user",
            idempotency_key=idempotency_key,
            schedule_in=schedule_in,
        )

    def _task_record(
        self,
        compiled: Any,
        arguments: Mapping[str, Any],
        snapshot: Mapping[str, Any] | None,
        permissions: Any,
        *,
        trigger: str,
        key: str | None,
        scheduled_at: float,
    ) -> TaskRecord:
        """Derive opaque IDs with owner scope before handing content to storage."""

        owner = self._automation_user_id if snapshot is None else snapshot["user_id"]
        identity = (
            uuid.uuid4().hex
            if key is None
            else hashlib.sha256(
                repr((self._application.name, owner, compiled.name, key)).encode()
            ).hexdigest()
        )
        now = time.time()
        return TaskRecord(
            job_id=work_id(self._store, compiled.name, identity),
            application_id=self._application.name,
            user_id=owner,
            task_name=compiled.name,
            queue=compiled.queue,
            arguments=safe_task_arguments(arguments),
            invocation=None if snapshot is None else dict(snapshot),
            agent_permissions=None if permissions is None else tuple(sorted(permissions)),
            trigger=trigger,
            scheduled_at=scheduled_at,
            max_retries=compiled.max_retries,
            idempotency_key=key,
            created_at=now,
            updated_at=now,
        )

    async def _defer_compiled(
        self,
        compiled: Any,
        arguments: Mapping[str, Any],
        snapshot: Mapping[str, Any] | None,
        agent_permissions: Any = None,
        *,
        trigger: str,
        idempotency_key: str | None,
        schedule_in: float | None,
    ) -> TaskHandle:
        """Atomically enqueue the job and payload through the selected provider."""

        self._require_ready()
        record = self._task_record(
            compiled,
            arguments,
            snapshot,
            agent_permissions,
            trigger=trigger,
            key=idempotency_key,
            scheduled_at=time.time() + (schedule_in or 0),
        )
        store = self._queue(record.job_id)
        try:
            stored = await _provider_call(store.enqueue_task(record))
        except Exception:
            _audit("defer", trigger, "failed")
            raise
        if isinstance(store, LocalWork):
            self._hold_submission(store, stored)
        elif not isinstance(store, RecordWork) and stored.status == "pending":
            # Structural providers have no RecordWork gateway to publish for them.
            publish(store, ("task", self._application.name), due_at=stored.scheduled_at)
        _audit("defer", trigger, "committed")
        return TaskHandle(stored.job_id, compiled.name, self, stored.job_id, trigger)

    def _queue(self, identity: str) -> Any:
        """Use the job's original queue even after the declaration changes."""
        return self._store.queue(identity) if isinstance(self._store, MixedWork) else self._store

    def _hold_submission(self, store: LocalWork, record: TaskRecord) -> None:
        """Only scoped tools can await a job while owning the same session."""
        active = current()
        if active is None or active.scoped is None or active.task:
            return
        store.hold(record)
        active.teardown.append(lambda: store.release(record))

    async def result(self, handle: TaskHandle) -> Any:
        """Let a marked tool await either queue without enabling run recovery."""
        active = current()
        if active is None or not active.scoped or active.task:
            return await super().result(handle)
        record = await self._handle_record(handle)
        if _outcome(record)[0] == "pending":
            await self._await_scoped(record, active)
        return _task_result(await self._read_outcome(handle))

    async def _await_scoped(self, record: TaskRecord, active: Execution) -> None:
        """Lend an exclusive session only while its owning tool awaits this job."""
        from .context_session import current_session_lease

        snapshot = record.invocation or {}
        if snapshot.get("invocation_id") == active.identity:
            lease = current_session_lease(
                store=self._session_store(), user_id=record.user_id,
                session_id=snapshot["session_id"], invocation_id=active.identity,
            )
            if lease is not None:
                self._borrowed[record.job_id] = lease
        active.scoped.announce("task.result")
        store = self._queue(record.job_id)
        try:
            if isinstance(store, LocalWork):
                await store.wait_for_result(record)
            else:
                await self._wait_for_job(store, record)
        except asyncio.CancelledError:
            # No job can keep a borrowed session after the caller unwinds.
            if isinstance(store, LocalWork) and record.job_id in self._borrowed:
                await self._cancel_record(record)
            raise
        finally:
            self._borrowed.pop(record.job_id, None)

    async def _wait_for_job(self, store: Any, record: TaskRecord) -> None:
        """Follow a persisted result even when another replica executes the task."""
        with Subscription(work_source(store), ("result", record.job_id)) as changes:
            while True:
                found = await store.get_task(
                    application_id=record.application_id, user_id=record.user_id, job_id=record.job_id
                )
                if found is None or _outcome(found)[0] != "pending":
                    return
                await changes.wait()

    async def status(self, handle: TaskHandle) -> str:
        """Keep released TaskHandle status names independent of provider states."""

        record = await self._handle_record(handle)
        return {
            "pending": "todo",
            "running": "doing",
            "completed": "succeeded",
            "cancelled": "aborted",
        }.get(record.status, record.status)

    async def _handle_record(self, handle: TaskHandle) -> TaskRecord:
        """Validate runtime and compiled target before reading an opaque job."""

        self._require_handle(handle)
        self._require_ready()
        try:
            user_id = context.current().user_id
        except ContextUnavailableError:
            user_id = None
        record = await _provider_call(
            self._store.get_task(
                application_id=self._application.name,
                job_id=handle._payload_id,
                user_id=user_id,
            )
        )
        if record is None or record.task_name != handle.task_name:
            raise TaskRuntimeError("task job was not found")
        return record

    async def _read_outcome(self, handle: TaskHandle) -> tuple[str, Any]:
        """Bridge persisted task state to the existing continuation machinery."""

        return _outcome(await self._handle_record(handle))

    async def _read_provider_outcome(self, payload_id: str) -> tuple[str, Any] | None:
        """Reconcile opaque task IDs after application or worker restarts."""

        record = await self._store.get_task(
            application_id=self._application.name, job_id=payload_id
        )
        return None if record is None else _outcome(record)

    async def cancel(self, handle: TaskHandle) -> bool:
        """Commit cancellation and revoke worker leases before notifying waiters."""

        record = await self._handle_record(handle)
        changed = await self._cancel_record(record)
        if changed:
            await self._publish_outcome(record.job_id, ("failed", "task_cancelled"))
        return changed

    async def _cancel_record(self, record: TaskRecord) -> bool:
        """Apply cancellation using the stored application's owner predicates."""

        try:
            changed = await _provider_call(
                self._store.cancel_task(
                    application_id=record.application_id,
                    user_id=record.user_id,
                    job_id=record.job_id,
                    now=time.time(),
                )
            )
        except Exception:
            _audit("cancel", record.trigger, "failed")
            raise
        if changed and isinstance(self._queue(record.job_id), LocalWork):
            # Local attempts have no lease heartbeat to observe cancellation.
            for worker, identity in self._active_jobs.items():
                if identity == record.job_id:
                    worker.cancel()
        _audit("cancel", record.trigger, "committed" if changed else "unchanged")
        return changed

    async def _cancel_payload_job(self, payload_id: str) -> bool:
        """Recover an interrupted continuation cancellation through durable state."""

        self._require_ready()
        record = await self._store.get_task(
            application_id=self._application.name, job_id=payload_id
        )
        if record is None:
            return False
        return record.status == "cancelled" or await self._cancel_record(record)

    async def _run_worker(self) -> None:
        """Drain local notifications, checking persisted work on startup and after idle time."""
        if len(self._changes) == 1:
            await self._drain(*self._changes[0])
            return
        # Local submissions must never wake the provider or perform a recovery scan.
        async with asyncio.TaskGroup() as group:
            for store, changes in self._changes:
                group.create_task(self._drain(store, changes))

    async def _drain(self, store: Any, changes: Subscription) -> None:
        """Observe one queue's own notifications and share the process capacity bound."""
        tasks, cron = self._task_by_name, self._dynamic_cron
        if isinstance(self._store, MixedWork):
            # A persisted schedule must stop if its target has become local.
            tasks = self._store.targets[store]
            cron = StoredCronRuntime(self, store, enabled=self._enable_cron, tasks=tasks)
        queues = tuple(sorted({item.queue for item in tasks.values()}))
        reconcile_at = 0.0
        while True:
            if isinstance(store, RecordWork):
                await store.wake_tasks(self._application.name, time.time())
            await cron.dispatch(time.time())
            now = time.time()
            capacity = _MAX_ACTIVE_JOBS - len(self._active_jobs)
            if capacity > 0:
                records = await store.claim_tasks(
                    application_id=self._application.name,
                    queues=queues,
                    now=now,
                    lease_seconds=_LEASE_SECONDS,
                    limit=capacity,
                )
                for record in records:
                    worker = asyncio.create_task(self._run_attempt(record))
                    self._active_jobs[worker] = record.job_id
                    worker.add_done_callback(self._attempt_done)
            if isinstance(store, LocalWork):
                # All writers share the loop. Only job and schedule deadlines need a wake.
                delay = store.next_delay(now, self._enable_cron) if capacity > 0 else None
                await changes.wait(delay)
                continue
            # Completion callbacks handle the common case; this bounded recovery
            # sweep must not query every continuation on each queue poll.
            if time.monotonic() >= reconcile_at:
                await self.reconcile_continuations()
                reconcile_at = time.monotonic() + 5.0
            await changes.wait()

    def _attempt_done(self, worker: asyncio.Task[Any]) -> None:
        """Recompute deadlines when local jobs finish or a provider slot opens."""
        full = len(self._active_jobs) == _MAX_ACTIVE_JOBS
        identity = self._active_jobs.pop(worker, "")
        self._notify_capacity(identity, full)
        if not worker.cancelled() and worker.exception() is not None:
            _audit("execute", "agent", "failed")

    def _notify_capacity(self, identity: str, full: bool) -> None:
        """Notify both admission loops when the shared capacity was exhausted."""
        owner = self._queue(identity)
        controlled = isinstance(owner, RecordWork) and owner.controls
        for store, _ in self._changes:
            if full or (store is owner and (isinstance(owner, LocalWork) or controlled)):
                publish(work_source(store), ("task", self._application.name))

    async def _run_attempt(self, record: TaskRecord) -> None:
        """Give every durable task the same record journal and lease renewal."""
        store = self._queue(record.job_id)
        if isinstance(store, LocalWork):
            with self._session_binding(record):
                await self._execute_record(record)
            return
        heartbeat = asyncio.create_task(self._renew(store, record, asyncio.current_task()))
        try:
            active = None
            if isinstance(store, RecordWork):
                active = Execution(
                    self._application, store.records, record.user_id,
                    (record.invocation or {}).get("session_id", ""), record.job_id, task=True,
                )
            with execution(active), self._session_binding(record):
                await self._execute_record(record)
        finally:
            heartbeat.cancel()
            await asyncio.gather(heartbeat, return_exceptions=True)

    def _session_binding(self, record: TaskRecord) -> Any:
        """Rebind only the waiting caller's lease, never its tool journal or grants."""
        from .context_session import activate_session_context

        lease = self._borrowed.get(record.job_id)
        scope = nullcontext()
        if lease is not None and record.invocation is not None:
            scope = activate_session_context(
                lease, store=self._session_store(), framework=record.invocation["framework"],
                invocation_id=record.invocation["invocation_id"],
            )
        return scope

    async def _renew(self, store: Any, record: TaskRecord, worker: Any) -> None:
        """Stop authored execution when its lease expires or cancellation wins."""

        try:
            while True:
                await asyncio.sleep(_LEASE_SECONDS / 3)
                owned = await store.renew_task_lease(
                    application_id=record.application_id,
                    job_id=record.job_id,
                    lease_token=record.lease_token,
                    now=time.time(),
                    lease_seconds=_LEASE_SECONDS,
                )
                if not owned:
                    worker.cancel()
                    return
        except Exception:
            # Uncertain lease renewal cannot grant continued authority to commit.
            worker.cancel()

    async def _execute_record(self, record: TaskRecord) -> None:
        """Restore invocation capabilities and publish only fenced terminal results."""

        store = self._queue(record.job_id)
        # Persisted jobs may outlive a deployment that made their target local.
        tasks = self._store.targets[store] if isinstance(self._store, MixedWork) else self._task_by_name
        compiled = tasks.get(record.task_name)
        try:
            if compiled is None:
                raise TaskRuntimeError("task target is unavailable")
            snapshot = _record_snapshot(record, self._application.name)
            await self._ensure_cron_session(record, snapshot)
            async with asyncio.timeout(compiled.definition.timeout):
                result = await self._call_authored(
                    compiled,
                    safe_task_arguments(record.arguments),
                    snapshot,
                    _validated_agent_permissions(record.agent_permissions),
                    payload_id=record.job_id,
                    trigger=record.trigger,
                )
            result = safe_task_result(result)
        except Parked as parked:
            await store.suspend_task(record)
            announce(store.records, parked.wait)
            return
        except Exception:
            await self._failed_attempt(record)
            return
        if await self._finish(record, status="completed", result=result):
            await self._publish_outcome(record.job_id, ("completed", result))
            _audit("execute", record.trigger, "committed")

    async def _ensure_cron_session(self, record: TaskRecord, snapshot: Any) -> None:
        """Provision only the scheduled occurrence's owner-scoped session before leasing."""

        store = self._session_store()
        if record.trigger != "cron" or snapshot is None or store is None:
            return
        scope = {"session_id": snapshot["session_id"], "user_id": snapshot["user_id"]}
        if await store.get(**scope) is not None:
            return
        try:
            # Cron uses a fresh occurrence session, not the scheduling HTTP
            # session. Atomic create preserves earlier retry state and never
            # resurrects deleted sessions for ordinary deferred agent tasks.
            await store.create(**scope, state={})
        except SessionConflictError:
            # A concurrent/reclaimed attempt may win creation; the subsequent
            # ordinary scoped lease remains the only execution authority.
            return
        _audit("session.create", "cron", "committed")

    async def _failed_attempt(self, record: TaskRecord) -> None:
        """Persist retry time or terminal failure without exception payloads."""

        retry = record.attempt <= record.max_retries
        committed = await self._finish(
            record,
            status="pending" if retry else "failed",
            failure_code=None if retry else "task_failed",
            retry_at=time.time() + min(60, 2 ** min(record.attempt, 6)) if retry else None,
        )
        if committed and not retry:
            await self._publish_outcome(record.job_id, ("failed", "task_failed"))
        _audit("execute", record.trigger, "failed")

    async def _finish(self, record: TaskRecord, **outcome: Any) -> bool:
        """Accept outcome writes only while the exact claimed attempt owns its lease."""

        store = self._queue(record.job_id)
        committed = await store.finish_task(
            application_id=record.application_id,
            job_id=record.job_id,
            lease_token=record.lease_token,
            now=time.time(),
            **outcome,
        )
        if committed and outcome.get("retry_at") is not None and not isinstance(store, (LocalWork, RecordWork)):
            publish(store, ("task", self._application.name), due_at=outcome["retry_at"])
        return committed

    def _cron_task_record(self, compiled: Any, record: CronRecord) -> TaskRecord:
        """Create fresh owner identity and empty grants for each scheduled occurrence."""

        occurrence = f"{record.schedule_id}:{record.next_run_at}"
        snapshot = {
            "framework": self._application.framework,
            "agent_name": self._application.name,
            "invocation_id": occurrence,
            "session_id": occurrence,
            "user_id": record.user_id,
            "metadata": {},
        }
        return replace(
            self._task_record(
                compiled,
                record.arguments,
                snapshot,
                (),
                trigger="cron",
                key=occurrence,
                scheduled_at=record.next_run_at,
            ),
            cron_schedule_id=record.schedule_id,
        )

    async def _register_static_schedules(self) -> None:
        """Reconcile compiled declarations without resetting durable next-run cursors."""

        store = self._application.runtime_capabilities.cron_store
        if store is None:
            return
        expected = {work_id(store, compiled.task_name, _static_schedule_id(compiled)) for compiled in self._crons}
        await self._retire_static_schedules(store, expected)
        for compiled in self._crons:
            await self._register_static_schedule(compiled)

    async def _retire_static_schedules(self, store: Any, expected: set[str]) -> None:
        """Pause removed declarations so old cursors cannot keep producing work."""

        after = None
        while True:
            records = await store.list_crons(
                application_id=self._application.name,
                user_id=self._automation_user_id,
                after=after,
                limit=100,
            )
            if not records:
                return
            for record in records:
                if (
                    record.key.startswith("static:")
                    and record.schedule_id not in expected
                    and record.status == "active"
                ):
                    await store.update_cron(
                        replace(record, status="paused", updated_at=time.time()),
                        expected_revision=record.revision,
                    )
            after = records[-1].schedule_id

    async def _register_static_schedule(self, compiled: Any) -> None:
        """Use stable application-owned IDs for static declaration upgrades."""

        store = self._application.runtime_capabilities.cron_store
        now = time.time()
        record = CronRecord(
            schedule_id=work_id(store, compiled.task_name, _static_schedule_id(compiled)),
            application_id=self._application.name,
            user_id=self._automation_user_id,
            key=f"static:{hashlib.sha256(repr((compiled.name, compiled.task_name)).encode()).hexdigest()}",
            expression=compiled.schedule,
            task_name=compiled.task_name,
            arguments=safe_task_arguments(compiled.arguments),
            next_run_at=next_occurrence(compiled.schedule, now),
            created_at=now,
            updated_at=now,
        )
        try:
            current = await store.create_cron(record)
        except CronStoreConflictError:
            current = await store.get_cron(
                application_id=record.application_id,
                user_id=record.user_id,
                schedule_id=record.schedule_id,
            )
            if current is None:
                raise
        if current.status == "cancelled":
            return
        # Editing arguments or restarting must not skip an already-due occurrence.
        next_run = (
            current.next_run_at
            if current.expression == record.expression and current.status == "active"
            else record.next_run_at
        )
        updated = replace(
            record, revision=current.revision, next_run_at=next_run, created_at=current.created_at
        )
        if (
            current.expression != updated.expression
            or current.arguments != updated.arguments
            or current.status != updated.status
        ):
            await store.update_cron(updated, expected_revision=current.revision)

    async def _stop_worker(self) -> None:
        """Stop claiming before cancelling attempts; leases make interrupted work recoverable."""

        workers = tuple(self._active_jobs)
        if self._worker is not None:
            workers += (self._worker,)
        for worker in workers:
            worker.cancel()
        await asyncio.gather(*workers, return_exceptions=True)
        self._worker = None
        for _, changes in self._changes:
            changes.close()
        self._changes.clear()
        self._active_jobs.clear()

    async def _unwind_start(self) -> None:
        """Release partial bindings and only resources owned by this manager."""

        await self._stop_worker()
        for compiled in self._tasks:
            release_task_runtime(compiled.authored, self)
        if self._manage_storage:
            await self._store.close()

    async def close(self) -> None:
        """Drain the worker before the outer storage lifecycle releases its provider."""

        async with self._lock:
            if self._state == "closed":
                return
            self._state = "closing"
            try:
                await self._unwind_start()
            finally:
                self._state = "closed"


def _outcome(record: TaskRecord) -> tuple[str, Any]:
    """Translate provider states into the existing durable result contract."""

    if record.status == "completed":
        return "completed", record.result
    if record.status == "cancelled":
        return "failed", "task_cancelled"
    if record.status == "failed":
        return "failed", record.failure_code or "task_failed"
    return "pending", None


def _static_schedule_id(compiled: Any) -> str:
    """Give a retargeted declaration a new immutable storage identity."""

    return f"cron_{uuid.uuid5(uuid.NAMESPACE_URL, repr((compiled.name, compiled.task_name))).hex}"


def _record_snapshot(record: TaskRecord, application_id: str) -> Any:
    """Reject inconsistent persisted identities before restoring capabilities."""

    snapshot = _validated_snapshot(record.invocation)
    if record.application_id != application_id:
        raise TaskRuntimeError("task application scope does not match")
    if snapshot is not None and snapshot["user_id"] != record.user_id:
        raise TaskRuntimeError("task owner scope does not match")
    return snapshot


def _audit(operation: str, trigger: str, outcome: str) -> None:
    """Emit stable privacy-safe task signals without naming a storage engine."""

    _AUDIT.info(f"task.{operation}", operation=operation, trigger=trigger, outcome=outcome)


async def _provider_call(call: Any) -> Any:
    """Translate authored-operation failures without leaking database parameters."""

    try:
        return await call
    except TaskStoreConflictError:
        raise TaskRuntimeError("task definition conflicts with stored identity") from None
    except Exception:
        raise TaskRuntimeError("task storage operation failed") from None

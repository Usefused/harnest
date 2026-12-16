"""Run owner leases and bounded checkpoint recovery for abandoned invocations."""

from __future__ import annotations

import asyncio
from collections.abc import AsyncIterator, Callable, Mapping, Sequence
import contextlib
import time
from typing import Any
import uuid

from ._record_checkpoints import OWNER, RecordCheckpoints, digest
from ._durability_records import DurableRecords
from ._journal import Execution, execution
from ._runtime_events import RECHECK_SECONDS, Subscription
from . import _wake
from ._durability_types import Record
from .checkpoint import CheckpointConflictError, CheckpointStore, RunScope, get_durable_run_result
from .durability import MemoryDurabilityStore, durability_tier
from .durable import FrameworkResumeInput
from .checkpoint import MemoryStore
from .frameworks.registry import get_framework
from ._run_recovery import recovering, restore, snapshot
from .logging import get_logger
from .runtime_contract import (
    AgentInfo,
    InvocationRequest,
    InvocationResult,
    RuntimeEvent,
    SessionMessage,
    SessionRecord,
)


RUN_KIND = "run"
_AUDIT = get_logger("durability.recovery")
_CLAIM_LIMIT = 50


class RunOwnershipRuntimeDriver:
    """Hold a renewable lease for every in-progress run and recover expired ones.

    Without a tier 2 durability store this wrapper forwards every call
    unchanged. Other attributes of the wrapped pipeline stay reachable.
    """

    def __init__(
        self,
        driver: Any,
        application: Any,
        *,
        lease_seconds: float | None = None,
        clock: Callable[[], float] = time.time,
    ) -> None:
        """Bind the wrapped pipeline and the application's durability store."""

        if lease_seconds is None:
            lease_seconds = getattr(application, "recovery_lease_seconds", 30)
        self._max_attempts = getattr(application, "recovery_max_attempts", 3)
        self._framework = getattr(application, "framework", None)
        self._application = application
        if lease_seconds <= 0:
            raise ValueError("lease_seconds must be greater than zero")
        self._driver = driver
        self._application_id = application.name
        self._lease_seconds = float(lease_seconds)
        self._clock = clock
        self._records = _records_for(application)
        registry = getattr(application, "storage_registry", None)
        self._journal = self._records
        if self._journal is None and getattr(registry, "durability", None) is not None:
            self._journal = DurableRecords(registry.durability, codec=registry.durability_codec)
        checkpoints = getattr(application, "checkpointer", None)
        self._checkpoints = checkpoints if isinstance(checkpoints, CheckpointStore) else None
        self._recovery: asyncio.Task[None] | None = None
        self._timers: Subscription | None = None

    @property
    def info(self) -> AgentInfo:
        """Return the wrapped pipeline's metadata."""

        return self._driver.info

    def __getattr__(self, name: str) -> Any:
        """Expose optional capabilities of the wrapped pipeline unchanged."""

        return getattr(self._driver, name)

    async def start(self) -> None:
        """Start the pipeline (and its storage), then the recovery loop."""

        starter = getattr(self._driver, "start", None)
        if callable(starter):
            await starter()
        if self._records is not None and self._recovery is None:
            store = self._application.storage_registry.durability
            if (
                isinstance(store, (MemoryStore, MemoryDurabilityStore))
                or getattr(getattr(store, "spec", None), "store", None) == "memory"
            ):
                _AUDIT.info(
                    "Durability uses memory. Use SQLite or PostgreSQL to keep runs and queued work across restarts."
                )
            self._timers = Subscription(store, ("timer", _wake.timer_kind(self._application_id, False)))
            self._recovery = asyncio.create_task(self._recover_forever())

    async def close(self) -> None:
        """Stop recovery before the pipeline closes the storage it uses."""

        recovery, self._recovery = self._recovery, None
        if recovery is not None:
            recovery.cancel()
            await asyncio.gather(recovery, return_exceptions=True)
        if self._timers is not None:
            self._timers.close()
            self._timers = None
        await self._driver.close()

    async def create_session(
        self, *, session_id: str, user_id: str, state: Mapping[str, Any]
    ) -> SessionRecord:
        """Forward to the wrapped pipeline."""

        return await self._driver.create_session(
            session_id=session_id, user_id=user_id, state=state
        )

    async def get_session(self, *, session_id: str, user_id: str) -> SessionRecord | None:
        """Forward to the wrapped pipeline."""

        return await self._driver.get_session(session_id=session_id, user_id=user_id)

    async def list_sessions(
        self, *, user_id: str, after: str | None = None, limit: int | None = None
    ) -> Sequence[SessionRecord]:
        """Forward to the wrapped pipeline, preserving its optional paging."""

        if after is None and limit is None:
            return await self._driver.list_sessions(user_id=user_id)
        return await self._driver.list_sessions(user_id=user_id, after=after, limit=limit)

    async def get_session_messages(
        self, *, session_id: str, user_id: str
    ) -> Sequence[SessionMessage] | None:
        """Forward to the wrapped pipeline."""

        return await self._driver.get_session_messages(session_id=session_id, user_id=user_id)

    async def update_session(
        self, *, session_id: str, user_id: str, state_delta: Mapping[str, Any]
    ) -> SessionRecord | None:
        """Forward to the wrapped pipeline."""

        return await self._driver.update_session(
            session_id=session_id, user_id=user_id, state_delta=state_delta
        )

    async def delete_session(self, *, session_id: str, user_id: str) -> bool:
        """Forward to the wrapped pipeline."""

        return await self._driver.delete_session(session_id=session_id, user_id=user_id)

    async def invoke(self, request: InvocationRequest) -> InvocationResult:
        """Run one invocation while holding its owner lease."""

        async with self._owned(request):
            return await self._driver.invoke(request)

    async def stream(self, request: InvocationRequest) -> AsyncIterator[RuntimeEvent]:
        """Stream one invocation while holding its owner lease."""

        async with self._owned(request):
            async for event in self._driver.stream(request):
                yield event

    def _execution(self, request: InvocationRequest) -> Execution | None:
        """Use the same journal partition on every recovery of this invocation."""
        if self._journal is None:
            return None
        return Execution(
            self._application,
            self._journal,
            request.user_id,
            request.session_id,
            request.invocation_id,
            request=request,
        )

    @contextlib.asynccontextmanager
    async def _owned(self, request: InvocationRequest) -> AsyncIterator[None]:
        """Keep journal access scoped to the authenticated request and owner lease."""
        active = self._execution(request)
        with execution(active):
            try:
                async with self._lease_scope(request):
                    yield
            except BaseException:
                # Native runtimes may wrap the control exception in a task group.
                if active and active.parked:
                    raise _wake.Parked(active.parked) from None
                raise

    @contextlib.asynccontextmanager
    async def _lease_scope(self, request: InvocationRequest) -> AsyncIterator[None]:
        """Write the lease, renew it in the background, and remove it at the end."""

        if self._records is None:
            yield
            return
        lease = _Lease(
            self._records, run_key(self._application_id, request), self._lease_seconds, self._clock
        )
        await lease.acquire(_run_value(self._application_id, request))
        try:
            # A claimed continuation is already running under its original ID.
            # Transfer its checkpoint fence before the native saver is re-entered.
            if isinstance(request.input, FrameworkResumeInput) and isinstance(
                self._checkpoints, RecordCheckpoints
            ):
                scope = RunScope(
                    self._application_id, request.user_id, request.session_id, request.invocation_id
                )
                if not await self._checkpoints.take_over(scope, lease.token):
                    raise CheckpointConflictError("continuation run is no longer available")
            owner = OWNER.set((request.invocation_id, lease.token))
            try:
                yield
            finally:
                OWNER.reset(owner)
        finally:
            await lease.release()

    async def _recover_forever(self) -> None:
        """Wake on signals and timers without delaying independent lease recovery."""
        assert self._records is not None and self._timers is not None
        next_recovery = 0.0
        while True:
            try:
                await self.wake_due()
                if self._clock() >= next_recovery:
                    next_recovery = self._clock() + self._lease_seconds / 2
                    await self.recover_once()
                    await self._records.purge_expired_records(now=self._clock(), limit=500)
            except Exception as error:
                # Avoid a hot retry loop during a store outage.
                _AUDIT.warning(
                    "durability.recovery", outcome="failed", error_type=type(error).__name__
                )
                await asyncio.sleep(min(RECHECK_SECONDS, self._lease_seconds / 2))
                continue
            await self._timers.wait(min(RECHECK_SECONDS, next_recovery - self._clock()))

    async def wake_due(self) -> None:
        """Claim ready signals and timers independently of expired invocation leases."""
        assert self._records is not None
        timers = await self._records.claim_due_records(
            _wake.timer_kind(self._application_id, False),
            now=self._clock(),
            lease_seconds=self._lease_seconds,
            limit=_CLAIM_LIMIT,
        )
        async with asyncio.TaskGroup() as group:
            for timer in timers:
                group.create_task(self._wake_one(timer))
        # One coalesced notification may represent several pages of ready timers.
        if len(timers) == _CLAIM_LIMIT and self._timers is not None:
            self._timers.wake()

    async def _wake_one(self, timer: Record) -> None:
        """Publish a recoverable owner before making the waiting checkpoint runnable."""
        assert self._records is not None and self._checkpoints is not None
        data = timer.value
        scope = _scope(data["owner"])
        if scope is None or scope.application_id != self._application_id:
            return
        run = await self._checkpoints.get_run(scope=scope)
        if run is None or run.status in {"completed", "failed", "cancelled"}:
            await _wake.consume(self._records, timer)
            return
        if not run.pending_action or run.pending_action.action_id != data["id"]:
            await self._early_timer(timer, run.status)
            return
        if _wake.rejected(data):
            await self._checkpoints.transition(scope=scope, expected_status="waiting", status="cancelled")
            await _wake.consume(self._records, timer)
            await self._publish_terminal(scope)
            return
        await _wake.record_answer(self._records, timer)
        key = run_key_for(scope.application_id, scope.user_id, scope.session_id, scope.run_id)
        # A racing original owner must release before a second replica can resume.
        row = await self._records.put_record(
            RUN_KIND,
            key,
            {**data["owner"], "wake": data["id"], "attempts": -1},
            due_at=self._clock(),
            if_absent=True,
        )
        if row is None:
            await _wake.retry_timer(self._records, timer, self._clock())
            return
        await _wake.consume(self._records, timer)
        await self._recover(row)

    async def _early_timer(self, timer: Record, status: str) -> None:
        """Keep an answer deliverable when it arrives before checkpoint suspension."""
        assert self._records is not None
        if status == "running":
            await _wake.retry_timer(self._records, timer, self._clock())

    async def recover_once(self) -> int:
        """Recover every run whose owner stopped renewing; returns how many were handled."""

        assert self._records is not None
        claimed = await self._records.claim_due_records(
            RUN_KIND, now=self._clock(), lease_seconds=self._lease_seconds, limit=_CLAIM_LIMIT
        )
        # Begin every heartbeat promptly, even if another run takes minutes.
        async with asyncio.TaskGroup() as group:
            for record in claimed:
                group.create_task(self._recover(record))
        return len(claimed)

    async def _recover(self, record: Record) -> None:
        """Claim one attempt by version before doing any application work."""

        assert self._records is not None
        scope = _scope(record.value)
        if scope is None or record.key != run_key_for(
            scope.application_id, scope.user_id, scope.session_id, scope.run_id
        ):
            # Never use a malformed record to take over another invocation.
            _AUDIT.warning("durability.recovery", outcome="invalid_identity")
            await self._records.put_record(
                RUN_KIND, record.key, record.value, expected_version=record.version
            )
            return
        if scope.application_id != self._application_id:
            # A database may be shared by several applications.
            await self._records.put_record(
                RUN_KIND,
                record.key,
                record.value,
                due_at=record.due_at,
                expected_version=record.version,
            )
            return
        lease = _Lease(self._records, record.key, self._lease_seconds, self._clock)
        attempts = record.value.get("attempts", -1 if "wake" in record.value else 0)
        try:
            await lease.acquire({**record.value, "attempts": attempts + 1}, version=record.version)
            outcome = await self._recover_owned(scope, record, attempts, lease.token)
            if outcome != "retry":
                await self._publish_terminal(scope)
        except Exception as error:
            # Leave the lease to expire for transient store or checkpoint errors.
            _AUDIT.warning("durability.recovery", outcome="retry", error_type=type(error).__name__)
            return
        finally:
            await lease.stop()
        if outcome != "retry":
            await lease.release()
        _AUDIT.info("durability.recovery", outcome=outcome)

    async def _recover_owned(
        self, scope: RunScope, record: Record, attempts: int, token: str
    ) -> str:
        """Fence native writes by the new owner, including failure cleanup."""

        store = self._checkpoints
        if store is None:
            return "released"
        run = await store.get_run(scope=scope)
        if run and run.pending_action and record.value.get("wake") == run.pending_action.action_id:
            run = await store.transition(scope=scope, expected_status="waiting", status="running")
        if run is None or run.status != "running":
            return "released"
        if isinstance(store, RecordCheckpoints) and not await store.take_over(scope, token):
            return "retry"
        owner = OWNER.set((scope.run_id, token))
        try:
            # The previous server may have died between final payload and status.
            if await get_durable_run_result(store, scope=scope) is not None:
                await store.transition(scope=scope, expected_status="running", status="completed")
                return "completed"
            return await self._resume(scope, record, attempts)
        finally:
            OWNER.reset(owner)

    async def _publish_terminal(self, scope: RunScope) -> None:
        """Reconnect a previously streaming client to the durable terminal result."""

        from .runtime_event_log import response_events_for

        log = response_events_for(self._application)
        if log is not None and self._checkpoints is not None:
            await log.finish_recovery(scope, self._checkpoints)

    async def _resume(self, scope: RunScope, record: Record, attempts: int) -> str:
        """Resume only a running checkpoint whose saved identity matches this application."""

        store = self._checkpoints
        if store is None:
            return "released"
        run = await store.get_run(scope=scope)
        if run is None or run.status != "running":
            return "released"
        data = record.value.get("request")
        if data is None or attempts >= self._max_attempts or run.framework != self._framework:
            return await _fail_if_running(store, scope)
        try:
            request = restore(scope, data)
            native_id = await get_framework(run.framework).recovery_invocation_id(store, scope)
            if native_id is None:
                return await _fail_if_running(store, scope)
            active = self._execution(request)
            from .runtime_continuation import recovered_wait_scope
            with recovering(scope.run_id, native_id), execution(active), recovered_wait_scope(request):
                await self._driver.invoke(request)
        except _wake.Parked:
            return "waiting"
        except Exception as error:
            _AUDIT.warning("durability.resume", outcome="failed", error_type=type(error).__name__)
            return await self._after_error(scope, attempts + 1)
        return "resumed"

    async def _after_error(self, scope: RunScope, attempts: int) -> str:
        """Leave waiting and terminal runs untouched even after a late exception."""

        assert self._checkpoints is not None
        run = await self._checkpoints.get_run(scope=scope)
        if run is None or run.status != "running":
            return "released"
        if attempts >= self._max_attempts:
            return await _fail_if_running(self._checkpoints, scope)
        return "retry"


class _Lease:
    """One run's lease: acquire, renew on a timer, release."""

    def __init__(
        self, records: DurableRecords, key: str, seconds: float, clock: Callable[[], float]
    ) -> None:
        """Prepare a lease with a fresh owner token."""

        self._records = records
        self._key = key
        self._seconds = seconds
        self._clock = clock
        self._token = uuid.uuid4().hex
        self._record: Record | None = None
        self._renewal: asyncio.Task[None] | None = None

    @property
    def token(self) -> str:
        """Identify this attempt independently of heartbeat version changes."""

        return self._token

    async def acquire(self, value: Mapping[str, Any], *, version: int | None = None) -> None:
        """Write the run record, claimable as soon as this lease expires."""

        now = self._clock()
        self._record = await self._records.put_record(
            RUN_KIND,
            self._key,
            dict(value),
            due_at=now,
            lease_token=self._token,
            lease_expires_at=now + self._seconds,
            if_absent=version is None,
            expected_version=version,
        )
        if self._record is None:
            # A duplicate invocation must never overwrite another owner's lease.
            raise CheckpointConflictError("run already has an owner")
        self._renewal = asyncio.create_task(self._renew_forever())

    async def stop(self) -> None:
        """Let unfinished attempts become claimable again after lease expiry."""

        renewal, self._renewal = self._renewal, None
        if renewal is not None:
            renewal.cancel()
            await asyncio.gather(renewal, return_exceptions=True)

    async def release(self) -> None:
        """Delete only the version held by this owner after its last renewal."""

        await self.stop()
        record = self._record
        if record is None:
            return
        try:
            await self._records.delete_record(RUN_KIND, self._key, expected_version=record.version)
        except Exception as error:
            # The lease expires on its own; recovery will find the run already finished.
            _AUDIT.warning(
                "durability.lease", outcome="release_failed", error_type=type(error).__name__
            )

    async def _renew_forever(self) -> None:
        """Renew at a third of the lease so one missed renewal does not lose it."""

        while True:
            await asyncio.sleep(self._seconds / 3)
            try:
                renewed = await self._records.renew_record_lease(
                    RUN_KIND,
                    self._key,
                    lease_token=self._token,
                    now=self._clock(),
                    lease_seconds=self._seconds,
                )
            except Exception as error:
                _AUDIT.warning(
                    "durability.lease", outcome="renew_failed", error_type=type(error).__name__
                )
                continue
            if renewed is None:
                # Another replica recovered this run; it can no longer commit.
                _AUDIT.warning("durability.lease", outcome="lost")
                return
            self._record = renewed


def run_key(application_id: str, request: InvocationRequest) -> str:
    """Return the run record key for one request."""

    return run_key_for(application_id, request.user_id, request.session_id, request.invocation_id)


def run_key_for(application_id: str, user_id: str, session_id: str, run_id: str) -> str:
    """Digest the run identity so arbitrary ids can never collide or overflow a key."""

    return "v1/" + digest(application_id, user_id, session_id, run_id)


def _run_value(application_id: str, request: InvocationRequest) -> dict[str, Any]:
    """Store the ids recovery needs; the codec encrypts them like any value."""

    return {
        "application_id": application_id,
        "user_id": request.user_id,
        "session_id": request.session_id,
        "run_id": request.invocation_id,
        "request": snapshot(request),
        "attempts": 0,
    }


def _scope(value: Any) -> RunScope | None:
    """Rebuild the checkpoint scope from a run record, ignoring malformed values."""

    try:
        return RunScope(
            value["application_id"], value["user_id"], value["session_id"], value["run_id"]
        )
    except (KeyError, TypeError, ValueError):
        return None


async def _fail_if_running(checkpoints: CheckpointStore, scope: RunScope) -> str:
    """Mark an abandoned running run failed; anything else is already settled."""

    run = await checkpoints.get_run(scope=scope)
    if run is None or run.status != "running":
        return "released"
    try:
        await checkpoints.transition(scope=scope, expected_status="running", status="failed")
    except CheckpointConflictError:
        return "released"
    return "failed_run"


def run_ownership_enabled(application: Any) -> bool:
    """Leases and recovery need a tier 2 durability store; otherwise skip the layer."""

    return getattr(getattr(application, "storage_registry", None), "durability", None) is not None


def _records_for(application: Any) -> DurableRecords | None:
    """Use recovery only with a tier 2 durability store."""

    registry = getattr(application, "storage_registry", None)
    store = getattr(registry, "durability", None)
    if store is None or durability_tier(store) < 2:
        return None
    return DurableRecords(store, codec=registry.durability_codec)


__all__ = [
    "RUN_KIND",
    "RunOwnershipRuntimeDriver",
    "run_key",
    "run_key_for",
    "run_ownership_enabled",
]

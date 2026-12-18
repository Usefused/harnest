"""Run owner leases, abandoned invocation recovery and notification-driven record cleanup."""

from __future__ import annotations

import asyncio
from collections.abc import AsyncIterator, Awaitable, Callable, Mapping, Sequence
import contextlib
import contextvars
import time
from typing import Any
import uuid

from ._record_checkpoints import OWNER, RecordCheckpoints, digest
from ._durability_records import DurableRecords
from ._journal import Execution, execution
from ._runtime_events import EXPIRY_TOPIC, RECHECK_SECONDS, Subscription
from . import _wake
from ._durability_types import Record
from .checkpoint import CheckpointConflictError, CheckpointStore, RunScope, get_durable_run_result
from .durability import MemoryDurabilityStore, durability_tier
from .durable import FrameworkResumeInput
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
from .session import (
    _forward_create_session,
    _forward_list_sessions,
    _forward_update_session,
)


RUN_KIND = "run"
_AUDIT = get_logger("durability.recovery")
_CLAIM_LIMIT = 50
_PURGE_LIMIT = 500
_EXPIRY_BATCH_SECONDS = 0.1
# Other processes cannot publish to our event loop. Reads already exclude expired rows.
_SHARED_PURGE_RECHECK = 60.0


class RunRecovery:
    """Drain one lease queue and timer queue for a root or its durable descendants."""

    def __init__(self, owners: Sequence[RunOwnershipRuntimeDriver], *, children: Any = None) -> None:
        """Use the same claims for known drivers and runtime agents restored on demand."""
        self.children = children
        self.records = children.records if children else owners[0]._records
        assert self.records is not None
        self.clock = time.time if children else owners[0]._clock
        self.seconds = min((owner._lease_seconds for owner in owners), default=2)
        self.run_kind = children.group if children else owners[0]._run_kind
        timer_scope = owners[0]._application_id if self.run_kind == RUN_KIND else self.run_kind
        self.timer_kind = _wake.timer_kind(timer_scope, False)
        self.owners = {owner._application_id: owner for owner in owners}
        self.changes: Subscription | None = None
        self.worker: asyncio.Task[None] | None = None

    def start(self) -> None:
        """Subscribe before the initial scan, outside any initiating caller's authority."""
        self.changes = Subscription(self.records.store, ("timer", self.timer_kind))
        self.worker = asyncio.create_task(self._run(), context=contextvars.Context())

    async def close(self) -> None:
        """Finish cancellation of every in-flight recovery before releasing storage."""
        if self.worker:
            self.worker.cancel()
            await asyncio.gather(self.worker, return_exceptions=True)
            self.worker = None
        if self.changes:
            self.changes.close()
            self.changes = None

    async def _run(self) -> None:
        """Keep draining timers even when a recovering parent waits on another child."""
        assert self.changes is not None
        next_recovery = 0.0
        async with asyncio.TaskGroup() as attempts:
            while True:
                try:
                    await self.claim(self.timer_kind, attempts)
                    if self.clock() >= next_recovery:
                        next_recovery = self.clock() + self.seconds / 2
                        await self.claim(self.run_kind, attempts)
                except Exception as error:
                    _AUDIT.warning(
                        "durability.recovery", outcome="failed", error_type=type(error).__name__
                    )
                    await asyncio.sleep(min(RECHECK_SECONDS, self.seconds / 2))
                    continue
                await self.changes.wait(min(RECHECK_SECONDS, next_recovery - self.clock()))

    async def claim(self, kind: str, attempts: asyncio.TaskGroup) -> int:
        """Route each claimed row only to its deployed owner, never to a sibling."""
        rows = await self.records.claim_due_records(
            kind, now=self.clock(), lease_seconds=self.seconds, limit=_CLAIM_LIMIT
        )
        for row in rows:
            attempts.create_task(self._dispatch(row))
        if kind == self.timer_kind and len(rows) == _CLAIM_LIMIT and self.changes:
            self.changes.wake()
        return len(rows)

    async def _dispatch(self, row: Record) -> None:
        """Keep one bad timer or unavailable deployment from stopping sibling recovery."""
        try:
            timer = row.kind == self.timer_kind
            data = row.value["owner"] if timer else row.value
            owner = self.owners.get(data.get("application_id"))
            if owner is None and self.children and "child" in data:
                # Reconstruct only a claimed turn, never every past configuration.
                async with self.children.restore(data) as owner:
                    await self._resume(owner, row, timer)
            elif owner is None:
                # Release foreign root leases immediately. An undeployed child's
                # timer must age out of its claim to avoid a hot requeue loop.
                if row.kind == RUN_KIND:
                    await self.records.put_record(
                        row.kind, row.key, row.value, expected_version=row.version,
                        due_at=row.due_at if _scope(data) else None,
                    )
            else:
                await self._resume(owner, row, timer)
        except Exception as error:
            _AUDIT.warning("durability.recovery", outcome="retry", error_type=type(error).__name__)

    async def _resume(self, owner: RunOwnershipRuntimeDriver, row: Record, timer: bool) -> None:
        """Use the same checkpoint fencing and retry logic for every child."""
        if timer:
            await owner._wake_one(row)
        else:
            await owner._recover(row)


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
        run_kind: str = RUN_KIND,
    ) -> None:
        """Bind the pipeline and keep lease recovery independent from retention deadlines."""

        if lease_seconds is None:
            lease_seconds = getattr(application, "recovery_lease_seconds", 30)
        self._max_attempts = getattr(application, "recovery_max_attempts", 3)
        self._framework = getattr(application, "framework", None)
        self._application = application
        if lease_seconds <= 0:
            raise ValueError("lease_seconds must be greater than zero")
        self._driver = driver
        # Children and the root borrow one database. A worker must never claim
        # a sibling's request or interpret it with another definition.
        self._run_kind = run_kind
        self._application_id = application.name
        self._lease_seconds = float(lease_seconds)
        self._clock = clock
        self._records = _records_for(application)
        self._linked_history = False
        if self._records is not None and run_kind == RUN_KIND:
            from ._session_cleanup import link_history

            self._linked_history = link_history(application, self._records)
        registry = getattr(application, "storage_registry", None)
        self._journal = self._records
        if self._journal is None and getattr(registry, "durability", None) is not None:
            self._journal = DurableRecords(registry.durability, codec=registry.durability_codec)
        checkpoints = getattr(application, "checkpointer", None)
        self._checkpoints = checkpoints if isinstance(checkpoints, CheckpointStore) else None
        if isinstance(checkpoints, RecordCheckpoints):
            # Sessions created before the application index have only a hashed key.
            checkpoints._session_applications = checkpoints._session_applications | {application.name}
        self._recovery: RunRecovery | None = None
        # Runs this server works on now, and the streams that keep some of them going.
        self._active: dict[str, tuple[RunScope, _Lease, dict[str, Any]]] = {}
        self._streams: dict[str, Any] = {}
        self._cleanup: asyncio.Task[None] | None = None
        self._expiries: Subscription | None = None

    @property
    def info(self) -> AgentInfo:
        """Return the wrapped pipeline's metadata."""

        return self._driver.info

    def __getattr__(self, name: str) -> Any:
        """Expose optional capabilities of the wrapped pipeline unchanged."""

        return getattr(self._driver, name)

    async def start(self) -> None:
        """Start the backend. The child registry owns one shared recovery loop."""
        starter = getattr(self._driver, "start", None)
        if callable(starter):
            await starter()
        if self._run_kind != RUN_KIND or self._records is None or self._recovery is not None:
            return
        source = self._records.expiry_source
        if isinstance(source, MemoryDurabilityStore):
            _AUDIT.info(
                "Durability uses memory. Use SQLite or PostgreSQL to keep runs and queued work across restarts."
            )
        elif not getattr(getattr(self._application, "session_store", None), "_survives_restart", True):
            _AUDIT.warning(
                "Conversations are kept in memory, so unfinished runs fail after a restart. "
                "Use one store for both, such as SQLiteStore or PostgresStore."
            )
        self._recovery = RunRecovery([self])
        self._recovery.start()
        self._expiries = Subscription(source, EXPIRY_TOPIC)
        self._cleanup = asyncio.create_task(purge_forever(self._records, self._clock, source, self._expiries))

    def keep_stream(self, request: InvocationRequest) -> Any:
        """Register a stream whose run goes on without its client."""
        from .runtime_event_log import KeptStream

        self._streams = {key: stream for key, stream in self._streams.items() if stream.running}
        stream = KeptStream()
        self._streams[run_key(self._application_id, request)] = stream
        return stream

    def kept_stream(self, scope: RunScope) -> Any | None:
        """Find the stream that this server keeps going for one run."""
        stream = self._streams.get(
            run_key_for(scope.application_id, scope.user_id, scope.session_id, scope.run_id)
        )
        return stream if stream is not None and stream.running else None

    async def _stop_if_cancelled(self, scope: RunScope) -> None:
        """Stop working on a run that its user stopped through another server."""
        stream = self.kept_stream(scope)
        if stream is not None and await self.was_cancelled(scope):
            await stream.cancel()

    async def was_cancelled(self, scope: RunScope) -> bool:
        """Read the shared state, because only one server has handled the request to stop."""
        run = None if self._checkpoints is None else await self._checkpoints.get_run(scope=scope)
        return run is not None and run.status == "cancelled"

    async def revoke_owner(self, scope: RunScope) -> None:
        """Take a run away from the server that works on it, which notices at its next renewal."""
        if self._records is not None:
            key = run_key_for(scope.application_id, scope.user_id, scope.session_id, scope.run_id)
            await self._records.delete_record(self._run_kind, key)

    async def hand_over(self) -> None:
        """Let another server continue unfinished runs at once, instead of failing them here."""
        # This server's own recovery would only pick the same runs up again.
        if self._recovery is not None:
            await self._recovery.close()
            self._recovery = None
        for scope, lease, value in tuple(self._active.values()):
            try:
                await self._release_to_others(scope, lease, value)
            except Exception as error:
                # The lease expires by itself, so recovery only starts later.
                _AUDIT.warning("durability.handover", outcome="failed", error_type=type(error).__name__)
        streams, self._streams = self._streams, {}
        for stream in streams.values():
            await stream.stop()

    async def _release_to_others(self, scope: RunScope, lease: _Lease, value: dict[str, Any]) -> None:
        """Fence our own late writes before anybody else may claim the run."""
        if not isinstance(self._checkpoints, RecordCheckpoints):
            return
        if await self._checkpoints.take_over(scope, uuid.uuid4().hex):
            await lease.abandon(value)
            _AUDIT.info("durability.handover", outcome="released")

    async def close(self) -> None:
        """Stop both workers and unsubscribe before closing their shared storage."""
        await self.hand_over()
        if self._cleanup is not None:
            self._cleanup.cancel()
            await asyncio.gather(self._cleanup, return_exceptions=True)
            self._cleanup = None
        if self._expiries is not None:
            self._expiries.close()
            self._expiries = None
        await self._driver.close()

    async def create_session(
        self,
        *,
        session_id: str,
        user_id: str,
        state: Mapping[str, Any],
        ttl_seconds: float | None = None,
        hidden: bool = False,
        server_state: Mapping[str, Any] | None = None,
    ) -> SessionRecord:
        """Forward session creation and optional policy fields to the wrapped pipeline."""

        return await _forward_create_session(
            self._driver,
            session_id=session_id,
            user_id=user_id,
            state=state,
            ttl_seconds=ttl_seconds,
            hidden=hidden,
            server_state=server_state,
        )

    async def get_session(self, *, session_id: str, user_id: str) -> SessionRecord | None:
        """Forward to the wrapped pipeline."""

        return await self._driver.get_session(session_id=session_id, user_id=user_id)

    async def list_sessions(
        self,
        *,
        user_id: str,
        after: str | None = None,
        limit: int | None = None,
        include_hidden: bool = False,
    ) -> Sequence[SessionRecord]:
        """Forward to the wrapped pipeline, preserving optional paging and visibility."""

        return await _forward_list_sessions(
            self._driver,
            user_id=user_id,
            after=after,
            limit=limit,
            include_hidden=include_hidden,
        )

    async def get_session_messages(
        self, *, session_id: str, user_id: str
    ) -> Sequence[SessionMessage] | None:
        """Forward to the wrapped pipeline."""

        return await self._driver.get_session_messages(session_id=session_id, user_id=user_id)

    async def update_session(
        self,
        *,
        session_id: str,
        user_id: str,
        state_delta: Mapping[str, Any],
        server_state_delta: Mapping[str, Any] | None = None,
        ttl_seconds: float | None = None,
        hidden: bool | None = None,
    ) -> SessionRecord | None:
        """Forward session state and policy updates to the wrapped pipeline."""

        return await _forward_update_session(
            self._driver,
            session_id=session_id,
            user_id=user_id,
            state_delta=state_delta,
            server_state_delta=server_state_delta,
            ttl_seconds=ttl_seconds,
            hidden=hidden,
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
        scope = RunScope(
            self._application_id, request.user_id, request.session_id, request.invocation_id
        )
        lease = _Lease(
            self._records, run_key(self._application_id, request), self._lease_seconds, self._clock,
            kind=self._run_kind, linked=self._linked_history,
            on_lost=lambda: self._stop_if_cancelled(scope),
        )
        value = _run_value(self._application_id, request, self._application)
        await lease.acquire(value)
        self._active[lease.token] = (scope, lease, value)
        try:
            # A claimed continuation is already running under its original ID.
            # Transfer its checkpoint fence before the native saver is re-entered.
            if isinstance(request.input, FrameworkResumeInput) and isinstance(
                self._checkpoints, RecordCheckpoints
            ):
                if not await self._checkpoints.take_over(scope, lease.token):
                    raise CheckpointConflictError("continuation run is no longer available")
            owner = OWNER.set((request.invocation_id, lease.token))
            try:
                yield
            finally:
                OWNER.reset(owner)
        finally:
            self._active.pop(lease.token, None)
            await lease.release()

    async def wake_due(self) -> None:
        """Wait for immediate delivery when an interactive answer arrives locally."""
        queue = self._recovery or RunRecovery([self])
        async with asyncio.TaskGroup() as attempts:
            await queue.claim(queue.timer_kind, attempts)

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
            self._run_kind,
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
        """Drain a single recovery page, waiting for ownership to settle."""
        queue = self._recovery or RunRecovery([self])
        async with asyncio.TaskGroup() as attempts:
            return await queue.claim(queue.run_kind, attempts)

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
                self._run_kind, record.key, record.value, expected_version=record.version
            )
            return
        lease = _Lease(
            self._records, record.key, self._lease_seconds, self._clock,
            kind=self._run_kind, linked=self._linked_history,
        )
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
            if not await self._invoke_recovery(request, native_id):
                return await _fail_if_running(store, scope)
        except _wake.Parked:
            return "waiting"
        except Exception as error:
            _AUDIT.warning("durability.resume", outcome="failed", error_type=type(error).__name__)
            return await self._after_error(scope, attempts + 1)
        return "resumed"

    async def _invoke_recovery(self, request: InvocationRequest, native_id: str | None) -> bool:
        """Resume a checkpoint or replay a child that crashed before its first event."""
        from .runtime_continuation import recovered_wait_scope

        if native_id is None and self._run_kind == RUN_KIND:
            return False
        resume = recovering(request.invocation_id, native_id) if native_id else contextlib.nullcontext()
        with resume, execution(self._execution(request)), recovered_wait_scope(request):
            await self._driver.invoke(request)
        return True

    async def _after_error(self, scope: RunScope, attempts: int) -> str:
        """Leave waiting and terminal runs untouched even after a late exception."""

        assert self._checkpoints is not None
        run = await self._checkpoints.get_run(scope=scope)
        if run is None or run.status != "running":
            return "released"
        if attempts >= self._max_attempts:
            return await _fail_if_running(self._checkpoints, scope)
        return "retry"


async def purge_forever(
    records: DurableRecords, clock: Callable[[], float], source: object, changes: Subscription
) -> None:
    """Follow local expiry deadlines and reconcile shared stores after missed writes."""
    next_expiry = getattr(source, "_expiry_delay", None)
    while True:
        if next_expiry is not None:
            # A notification only means the earliest deadline changed. Re-read it
            # after every wake, including writes that raced the previous sweep.
            delay = next_expiry(clock())
            if delay != 0:
                await changes.wait(delay)
                continue
        try:
            await _purge_batches(records, clock, next_expiry)
        except Exception:
            # The gateway audited the failure. Retry even if the hint was consumed.
            await asyncio.sleep(RECHECK_SECONDS)
            continue
        if next_expiry is None:
            # Sweep once on startup for pre-existing records, then follow timed hints.
            await changes.wait(_SHARED_PURGE_RECHECK)


async def _purge_batches(
    records: DurableRecords,
    clock: Callable[[], float],
    next_expiry: Callable[[float], float | None] | None,
) -> None:
    """Group nearby expirations and yield between full batches to keep requests responsive."""
    # Streams produce many slightly different deadlines. Expired rows are already
    # invisible to readers, so physical removal can wait for the rest of the burst.
    await asyncio.sleep(_EXPIRY_BATCH_SECONDS)
    while True:
        now = clock()
        # Another consumer may have drained the store during the batch window.
        if next_expiry is not None and next_expiry(now) != 0:
            return
        if await records.purge_expired_records(now=now, limit=_PURGE_LIMIT) < _PURGE_LIMIT:
            return
        await asyncio.sleep(0)


class _Lease:
    """Fence a run or a marked tool call through acquisition, renewal and release."""

    def __init__(
        self, records: DurableRecords, key: str, seconds: float, clock: Callable[[], float],
        *, kind: str = RUN_KIND, linked: bool = False,
        on_lost: Callable[[], Awaitable[None]] | None = None,
    ) -> None:
        """Prepare a lease with a fresh owner token and the session's index scope."""

        self._on_lost = on_lost

        self._records = records
        self._kind = kind
        self._linked = linked
        self._key = key
        self._seconds = seconds
        self._clock = clock
        self._token = uuid.uuid4().hex
        self._session_index: Record | None = None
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
            self._kind,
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
        try:
            if self._kind == RUN_KIND:
                await self._index_session(value)
        except BaseException:
            await self.release()
            raise

    async def _index_session(self, value: Mapping[str, Any]) -> None:
        """Make a crashed owner discoverable even before its first checkpoint."""
        from ._session_cleanup import session_prefix
        from .session import SessionStore

        scope = _scope(value)
        if scope is None or not (self._linked or isinstance(self._records.store, SessionStore)):
            return
        app = scope.application_id if self._linked else None
        self._session_index = await self._records.put_record(
            "session_lease", session_prefix(scope.user_id, scope.session_id, app) + self._key,
            {"app": scope.application_id, "run": scope.run_id},
        )

    async def stop(self) -> None:
        """Let unfinished attempts become claimable again after lease expiry."""

        renewal, self._renewal = self._renewal, None
        if renewal is not None:
            renewal.cancel()
            await asyncio.gather(renewal, return_exceptions=True)

    async def abandon(self, value: Mapping[str, Any]) -> None:
        """Make interrupted tool calls immediately claimable after graceful shutdown."""
        await self.stop()
        if self._record is not None:
            # Clear local ownership before the CAS so a lost reply cannot lead to
            # deleting the interrupted call in a subsequent release.
            record, self._record = self._record, None
            await self._records.put_record(
                self._kind, self._key, dict(value), expected_version=record.version,
                due_at=self._clock(),
            )

    async def release(self) -> None:
        """Delete only the version held by this owner after its last renewal."""

        await self.stop()
        record = self._record
        if record is None:
            return
        try:
            removed = await self._records.delete_record(self._kind, self._key, expected_version=record.version)
            index = self._session_index
            if removed and index is not None:
                await self._records.delete_record(index.kind, index.key, expected_version=index.version)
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
                    self._kind,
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
                if self._on_lost is not None:
                    await self._on_lost()
                return
            self._record = renewed


def run_key(application_id: str, request: InvocationRequest) -> str:
    """Return the run record key for one request."""

    return run_key_for(application_id, request.user_id, request.session_id, request.invocation_id)


def run_key_for(application_id: str, user_id: str, session_id: str, run_id: str) -> str:
    """Digest the run identity so arbitrary ids can never collide or overflow a key."""

    return "v1/" + digest(application_id, user_id, session_id, run_id)


def _run_value(application_id: str, request: InvocationRequest, application: Any = None) -> dict[str, Any]:
    """Store the ids recovery needs; the codec encrypts them like any value."""

    child = getattr(application, "_child_config", None)
    return {
        **({"child": child} if child is not None else {}),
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
    """Only a checkpointed root should own run leases, even on a shared store."""

    registry = getattr(application, "storage_registry", None)
    return getattr(application, "checkpointer", None) is not None and getattr(registry, "durability", None) is not None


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

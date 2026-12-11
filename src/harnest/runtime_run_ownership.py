"""Run owner leases and the recovery loop that releases runs whose server died.

While a run is in progress the replica serving it holds a lease on a ``run``
record in the durability store and renews it. If the replica dies, the lease
expires and the recovery loop on any replica claims the record. When the
checkpoint store still shows that run as ``running``, recovery marks it
``failed``, which releases its session for new requests. Runs that are
``waiting`` on a human or external work hold no lease and are untouched.
"""

from __future__ import annotations

import asyncio
from collections.abc import AsyncIterator, Callable, Mapping, Sequence
import contextlib
import hashlib
import time
from typing import Any
import uuid

from ._durability_records import DurableRecords
from ._durability_types import Record
from .checkpoint import CheckpointConflictError, CheckpointStore, RunScope
from .durability import durability_tier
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
        lease_seconds: float = 30.0,
        clock: Callable[[], float] = time.time,
    ) -> None:
        """Bind the wrapped pipeline and the application's durability store."""

        if lease_seconds <= 0:
            raise ValueError("lease_seconds must be greater than zero")
        self._driver = driver
        self._application_id = application.name
        self._lease_seconds = float(lease_seconds)
        self._clock = clock
        self._records = _records_for(application)
        checkpoints = getattr(application, "checkpointer", None)
        self._checkpoints = checkpoints if isinstance(checkpoints, CheckpointStore) else None
        self._recovery: asyncio.Task[None] | None = None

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
            self._recovery = asyncio.create_task(self._recover_forever())

    async def close(self) -> None:
        """Stop recovery before the pipeline closes the storage it uses."""

        recovery, self._recovery = self._recovery, None
        if recovery is not None:
            recovery.cancel()
            await asyncio.gather(recovery, return_exceptions=True)
        await self._driver.close()

    async def create_session(
        self, *, session_id: str, user_id: str, state: Mapping[str, Any]
    ) -> SessionRecord:
        """Forward to the wrapped pipeline."""

        return await self._driver.create_session(session_id=session_id, user_id=user_id, state=state)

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

    @contextlib.asynccontextmanager
    async def _owned(self, request: InvocationRequest) -> AsyncIterator[None]:
        """Write the lease, renew it in the background, and remove it at the end."""

        if self._records is None:
            yield
            return
        lease = _Lease(self._records, run_key(self._application_id, request),
                       self._lease_seconds, self._clock)
        await lease.acquire(_run_value(self._application_id, request))
        try:
            yield
        finally:
            await lease.release()

    async def _recover_forever(self) -> None:
        """Sweep for expired leases until the runtime closes."""

        while True:
            try:
                await self.recover_once()
            except asyncio.CancelledError:
                raise
            except Exception as error:
                # A store outage must not stop recovery; the next sweep retries.
                _AUDIT.warning("durability.recovery", outcome="failed", error_type=type(error).__name__)
            await asyncio.sleep(self._lease_seconds / 2)

    async def recover_once(self) -> int:
        """Recover every run whose owner stopped renewing; returns how many were handled."""

        assert self._records is not None
        claimed = await self._records.claim_due_records(
            RUN_KIND, now=self._clock(), lease_seconds=self._lease_seconds, limit=_CLAIM_LIMIT
        )
        for record in claimed:
            await self._recover(record)
        return len(claimed)

    async def _recover(self, record: Record) -> None:
        """Fail the abandoned run if it is still running, then drop its lease record."""

        outcome = "released"
        scope = _scope(record.value)
        if self._checkpoints is not None and scope is not None:
            outcome = await _fail_if_running(self._checkpoints, scope)
        assert self._records is not None
        await self._records.delete_record(RUN_KIND, record.key, expected_version=record.version)
        _AUDIT.info("durability.recovery", outcome=outcome)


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

    async def acquire(self, value: Mapping[str, str]) -> None:
        """Write the run record, claimable as soon as this lease expires."""

        now = self._clock()
        self._record = await self._records.put_record(
            RUN_KIND, self._key, dict(value), due_at=now,
            lease_token=self._token, lease_expires_at=now + self._seconds,
        )
        self._renewal = asyncio.create_task(self._renew_forever())

    async def release(self) -> None:
        """Stop renewing and delete the record unless another replica took it over."""

        renewal, self._renewal = self._renewal, None
        if renewal is not None:
            renewal.cancel()
            await asyncio.gather(renewal, return_exceptions=True)
        record = self._record
        if record is None:
            return
        try:
            await self._records.delete_record(RUN_KIND, self._key, expected_version=record.version)
        except Exception as error:
            # The lease expires on its own; recovery will find the run already finished.
            _AUDIT.warning("durability.lease", outcome="release_failed", error_type=type(error).__name__)

    async def _renew_forever(self) -> None:
        """Renew at a third of the lease so one missed renewal does not lose it."""

        while True:
            await asyncio.sleep(self._seconds / 3)
            try:
                renewed = await self._records.renew_record_lease(
                    RUN_KIND, self._key, lease_token=self._token,
                    now=self._clock(), lease_seconds=self._seconds,
                )
            except Exception as error:
                _AUDIT.warning("durability.lease", outcome="renew_failed", error_type=type(error).__name__)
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

    identity = "\0".join((application_id, user_id, session_id, run_id))
    return "v1/" + hashlib.sha256(identity.encode("utf-8")).hexdigest()


def _run_value(application_id: str, request: InvocationRequest) -> dict[str, str]:
    """Store the ids recovery needs; the codec encrypts them like any value."""

    return {
        "application_id": application_id,
        "user_id": request.user_id,
        "session_id": request.session_id,
        "run_id": request.invocation_id,
    }


def _scope(value: Any) -> RunScope | None:
    """Rebuild the checkpoint scope from a run record, ignoring malformed values."""

    try:
        return RunScope(value["application_id"], value["user_id"], value["session_id"], value["run_id"])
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

    return _records_for(application) is not None


def _records_for(application: Any) -> DurableRecords | None:
    """Use recovery only with a tier 2 durability store."""

    registry = getattr(application, "storage_registry", None)
    store = getattr(registry, "durability", None)
    if store is None or durability_tier(store) < 2:
        return None
    return DurableRecords(store, codec=registry.durability_codec)


__all__ = ["RUN_KIND", "RunOwnershipRuntimeDriver", "run_key", "run_key_for", "run_ownership_enabled"]

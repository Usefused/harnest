"""Keep private child transcripts beside their checkpoints in the borrowed record store."""

from __future__ import annotations

from collections.abc import AsyncIterator, Mapping
from contextlib import asynccontextmanager
from dataclasses import replace
import time
from typing import Any

from ._durability_records import DurableRecords
from ._durability_types import Record
from ._json import json_value
from ._record_checkpoints import digest
from ._runtime_events import publish
from .checkpoint import RecordStore, RunRecord
from .runtime_contract import SessionConflictError, SessionRecord
from .session import _LeaseOwner, _SessionActivity, _timestamp


class ChildCheckpoints(RecordStore):
    """Start transcript retention only after the child reaches a terminal state."""

    async def _retain(self, row: Record, run: RunRecord) -> None:
        """Keep a parked or interrupted conversation alive for its entire wait."""
        await super()._retain(row, run)
        if self._retention and run.status in {"completed", "failed", "cancelled"}:
            # Wake a live caller only after the terminal status has committed.
            publish(self._records_api.store, ("child", run.run_id))
            session = await self._records_api.get_record(
                "child_session", digest(run.user_id, run.session_id)
            )
            if session is not None:
                await self._records_api.put_record(
                    session.kind,
                    session.key,
                    session.value,
                    expected_version=session.version,
                    expires_at=time.time() + self._retention,
                )


class _ChildLease:
    """Fence transcript commits by record version, including across replica takeovers."""

    def __init__(self, sessions: ChildSessions, row: Record) -> None:
        self.sessions = sessions
        self.row = row

    @property
    def record(self) -> SessionRecord:
        """Expose the same session view as the standard portable lease."""
        return SessionRecord(**self.row.value)

    async def patch_state(self, delta: Mapping[str, Any]) -> SessionRecord:
        """Apply a provider state patch without losing earlier events."""
        return await self.replace_state({**self.record.state, **delta})

    async def replace_state(self, state: Mapping[str, Any]) -> SessionRecord:
        """Save native session events before advancing the framework generator."""
        return await self._save(replace(self.record, state=state))

    async def replace_application_data(self, data: Mapping[str, Any]) -> SessionRecord:
        """Keep authored state independent from framework transcript updates."""
        return await self._save(replace(self.record, application_data=data))

    async def _save(self, value: SessionRecord, *, expires_at: float | None = None) -> SessionRecord:
        """Reject a stale attempt after another worker takes over the session."""
        updated = await self.sessions.records.put_record(
            "child_session",
            self.row.key,
            json_value(replace(value, updated_at=_timestamp())),
            expected_version=self.row.version,
            expires_at=expires_at,
        )
        if updated is None:
            raise SessionConflictError("child session ownership changed")
        self.row = updated
        return self.record


class ChildSessions(_SessionActivity):
    """Use unlisted, tenant-scoped sessions for recoverable child conversations."""

    def __init__(self, records: DurableRecords, retention: int) -> None:
        """Borrow the record gateway without creating a second in-memory session store."""
        super().__init__()
        self.records = records
        self.retention = retention

    async def start(self) -> None:
        """The parent registry owns the shared provider lifecycle."""

    async def close(self) -> None:
        """Keep the transcript available for recovery after shutdown."""

    async def list(
        self, *, user_id: str, after: str | None = None, limit: int | None = None
    ) -> tuple[SessionRecord, ...]:
        """Private transcripts are never part of the user-visible session list."""
        return ()

    async def create(
        self, *, session_id: str, user_id: str, state: Mapping[str, Any]
    ) -> SessionRecord:
        """Create one private conversation without publishing it in root session lists."""
        now = _timestamp()
        record = SessionRecord(
            id=session_id, user_id=user_id, state=state, created_at=now, updated_at=now
        )
        row = await self.records.put_record(
            "child_session",
            digest(user_id, session_id),
            json_value(record),
            if_absent=True,
            expires_at=time.time() + self.retention,
        )
        if row is None:
            raise SessionConflictError("child session already exists")
        return record

    async def get(self, *, session_id: str, user_id: str) -> SessionRecord | None:
        """Resolve a transcript only within its authenticated user scope."""
        row = await self.records.get_record("child_session", digest(user_id, session_id))
        return SessionRecord(**row.value) if row else None

    async def update(
        self, *, session_id: str, user_id: str, state_delta: Mapping[str, Any]
    ) -> SessionRecord | None:
        """Persist a state patch on the same private record used by invocation leases."""
        row = await self.records.get_record("child_session", digest(user_id, session_id))
        if row is None:
            return None
        lease = _ChildLease(self, row)
        updated = replace(lease.record, state={**lease.record.state, **state_delta})
        return await lease._save(updated, expires_at=row.expires_at)

    async def _delete_session(self, *, session_id: str, user_id: str) -> bool:
        """Delete the tenant's saved transcript after local lease revocation."""
        return await self.records.delete_record("child_session", digest(user_id, session_id))

    @asynccontextmanager
    async def _acquire_session(self, owner: _LeaseOwner) -> AsyncIterator[_ChildLease]:
        """Advance the version when a child run takes ownership of its transcript."""
        row = await self.records.get_record(
            "child_session", digest(owner.user_id, owner.session_id)
        )
        if not row:
            raise KeyError("child session not found")
        lease = _ChildLease(self, row)
        await lease.replace_state(lease.record.state)
        yield lease

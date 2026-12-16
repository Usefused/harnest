"""Framework-neutral session storage, execution leases and owner cancellation."""

from __future__ import annotations

import asyncio
from contextlib import asynccontextmanager
from contextvars import ContextVar
from dataclasses import dataclass, field
from datetime import datetime, timezone
from typing import TYPE_CHECKING, Any, AsyncContextManager, AsyncIterator, Callable, Mapping, Protocol, Sequence, runtime_checkable

from ._json import json_value
from .runtime_contract import SessionConflictError, SessionRecord


if TYPE_CHECKING:
    from ._durability_records import DurableRecords


_DYNAMIC_AGENT_PLUGINS_APPLICATION_KEY = "_harnest_dynamic_agent_plugins"
_PRIVATE_SESSION_APPLICATION_KEYS = frozenset(
    {_DYNAMIC_AGENT_PLUGINS_APPLICATION_KEY}
)


@runtime_checkable
class SessionLease(Protocol):
    """Exclusive session access held across one graph execution."""

    @property
    def record(self) -> SessionRecord:
        """Return the current session snapshot held by this lease."""

        ...

    async def patch_state(self, delta: Mapping[str, Any]) -> SessionRecord:
        """Merge a state delta and return the updated session snapshot."""

        ...

    async def replace_state(self, state: Mapping[str, Any]) -> SessionRecord:
        """Replace framework-owned state and return the updated session."""

        ...

    async def replace_application_data(
        self, data: Mapping[str, Any]
    ) -> SessionRecord:
        """Replace application-owned data and return the updated session."""

        ...


@runtime_checkable
class SessionStore(Protocol):
    """Persistent session state with tenant scoping and execution leases.

    Production implementations should use set-based listing, durable writes,
    and a distributed lease. Durable mutations are also responsible for the
    repository's privacy-safe OTEL audit contract after commit.
    """

    async def start(self) -> None:
        """Initialize resources required by the session store."""

        ...

    async def create(
        self, *, session_id: str, user_id: str, state: Mapping[str, Any]
    ) -> SessionRecord:
        """Create one tenant-scoped session."""

        ...

    async def get(
        self, *, session_id: str, user_id: str
    ) -> SessionRecord | None:
        """Read one tenant-scoped session when it exists."""

        ...

    async def list(
        self,
        *,
        user_id: str,
        after: str | None = None,
        limit: int | None = None,
    ) -> Sequence[SessionRecord]:
        """Return an ordered, optionally paginated session list for one user."""

        ...

    async def update(
        self,
        *,
        session_id: str,
        user_id: str,
        state_delta: Mapping[str, Any],
    ) -> SessionRecord | None:
        """Merge a state delta into an existing tenant-scoped session."""

        ...

    async def delete(self, *, session_id: str, user_id: str) -> bool:
        """Delete one tenant-scoped session and report whether it existed."""

        ...

    def acquire(
        self, *, session_id: str, user_id: str
    ) -> AsyncContextManager[SessionLease]:
        """Acquire exclusive execution access to one tenant-scoped session."""

        ...

    async def close(self) -> None:
        """Release resources owned by the session store."""

        ...


@dataclass(slots=True)
class _StoredSession:
    user_id: str
    state: dict[str, Any]
    application_data: dict[str, Any] = field(default_factory=dict)
    created_at: str = field(default_factory=lambda: _timestamp())
    updated_at: str = field(default_factory=lambda: _timestamp())
    lock: asyncio.Lock = field(default_factory=asyncio.Lock)


class _InMemoryLease:
    def __init__(self, session_id: str, stored: _StoredSession) -> None:
        self._session_id = session_id
        self._stored = stored

    @property
    def record(self) -> SessionRecord:
        return _record(self._session_id, self._stored, serialize=False)

    async def patch_state(self, delta: Mapping[str, Any]) -> SessionRecord:
        self._stored.state.update(dict(delta))
        self._stored.updated_at = _timestamp()
        return self.record

    async def replace_state(self, state: Mapping[str, Any]) -> SessionRecord:
        self._stored.state = dict(state)
        self._stored.updated_at = _timestamp()
        return self.record

    async def replace_application_data(
        self, data: Mapping[str, Any]
    ) -> SessionRecord:
        """Replace only application data so framework commits cannot clobber it."""

        self._stored.application_data = json_value(data)
        self._stored.updated_at = _timestamp()
        return self.record


_SESSION_DISCARD: ContextVar[Callable[..., None] | None] = ContextVar(
    "session_discard", default=None
)


class _LeaseOwner:
    """Tie cancellation to a single acquisition, even when its task is reused."""

    def __init__(self, task: asyncio.Task[Any], user_id: str, session_id: str) -> None:
        """Capture the owner's receipt callback before crossing into a database listener."""
        self.task = task
        self.user_id = user_id
        self.session_id = session_id
        self.discard = _SESSION_DISCARD.get()
        self.released = asyncio.Event()
        self.revoked = False

    def revoke(self) -> None:
        """Invalidate local polling before waking the deleter through lock release."""
        # A repeated notification must never interrupt the driver's cancellation cleanup.
        if self.revoked or self.released.is_set():
            return
        self.revoked = True
        if self.discard is not None:
            self.discard(user_id=self.user_id, session_id=self.session_id)
        if not self.task.cancelling():
            self.task.cancel("session deleted")


class _SessionActivity:
    """Coordinate local execution with deletion before taking the backend lock."""

    def __init__(self) -> None:
        """Keep activity local to one store and one tenant/session pair."""
        self._holders: dict[tuple[str, str], dict[asyncio.Task[Any], _LeaseOwner]] = {}
        self._deleting: dict[tuple[str, str], asyncio.Event] = {}
        self._linked_history: dict[str, DurableRecords] = {}

    async def _purge_linked_history(self, user: str, session: str) -> None:
        """Revoke separate recovery records under the session lock before deleting the row."""
        if self._linked_history:
            from ._session_cleanup import purge_linked_history

            # A failed remote write must leave the session available for a retry.
            for app, records in self._linked_history.items():
                await purge_linked_history(records, app, user, session)

    def session_active(self, *, user_id: str, session_id: str) -> bool:
        """Report local leases, including queued executions, to idle-session policies."""
        return (user_id, session_id) in self._holders

    @asynccontextmanager
    async def acquire(self, *, session_id: str, user_id: str) -> AsyncIterator[SessionLease]:
        """Track queued and parked work through release of the underlying lock."""
        key = (user_id, session_id)
        if key in self._deleting:
            raise KeyError("session not found")
        task = asyncio.current_task()
        assert task is not None
        holders = self._holders.setdefault(key, {})
        if task in holders:
            raise RuntimeError("session lease is not reentrant")
        owner = holders[task] = _LeaseOwner(task, user_id, session_id)
        try:
            async with self._acquire_session(owner) as lease:
                yield lease
        finally:
            del holders[task]
            if not holders:
                del self._holders[key]
            owner.released.set()

    async def delete(self, *, session_id: str, user_id: str) -> bool:
        """Cancel only this session's local work, then serialize deletion at the backend."""
        key = (user_id, session_id)
        if asyncio.current_task() in self._holders.get(key, {}):
            raise RuntimeError("cannot delete a session from its active lease")
        while key in self._deleting:
            await self._deleting[key].wait()
        done = self._deleting[key] = asyncio.Event()
        try:
            # A task can outlive the lease. Wait only for its store cleanup.
            owners = tuple(self._holders.get(key, {}).values())
            for owner in owners:
                owner.revoke()
            for owner in owners:
                await owner.released.wait()
            return await self._delete_session(session_id=session_id, user_id=user_id)
        finally:
            del self._deleting[key]
            done.set()

    def _acquire_session(self, owner: _LeaseOwner) -> AsyncContextManager[SessionLease]:
        """Acquire the backend's process-local or distributed execution lock."""
        raise NotImplementedError

    async def _delete_session(self, *, session_id: str, user_id: str) -> bool:
        """Purge owned records and remove the session under the backend lock."""
        raise NotImplementedError


class InMemorySessionStore(_SessionActivity):
    """Development store; inject a durable SessionStore in production."""

    def __init__(self) -> None:
        super().__init__()
        self._sessions: dict[tuple[str, str], _StoredSession] = {}
        self._lock = asyncio.Lock()

    async def start(self) -> None:
        """Satisfy the application-owned store lifecycle without external I/O."""

    async def create(
        self, *, session_id: str, user_id: str, state: Mapping[str, Any]
    ) -> SessionRecord:
        """Create one process-local tenant-scoped session."""

        _require_text(session_id, "session_id")
        _require_text(user_id, "user_id")
        key = (user_id, session_id)
        async with self._lock:
            if key in self._sessions:
                raise SessionConflictError("session already exists")
            stored = _StoredSession(user_id=user_id, state=dict(state))
            self._sessions[key] = stored
        return _record(session_id, stored)

    async def get(
        self, *, session_id: str, user_id: str
    ) -> SessionRecord | None:
        """Read one process-local tenant-scoped session."""

        stored = self._sessions.get((user_id, session_id))
        if stored is None:
            return None
        # A detached snapshot is synchronous, like list(). Waiting on a parked
        # execution here would prevent the transport's pre-delete lookup.
        return _record(session_id, stored)

    async def list(
        self,
        *,
        user_id: str,
        after: str | None = None,
        limit: int | None = None,
    ) -> Sequence[SessionRecord]:
        """List an ordered keyset page without materializing unrelated users."""

        _require_text(user_id, "user_id")
        _require_list_options(after, limit)
        pairs = sorted(
            (
                (session_id, stored)
                for (owner, session_id), stored in self._sessions.items()
                if owner == user_id and (after is None or session_id > after)
            ),
            key=lambda item: item[0],
        )
        if limit is not None:
            pairs = pairs[:limit]
        return tuple(_record(session_id, stored) for session_id, stored in pairs)

    async def update(
        self,
        *,
        session_id: str,
        user_id: str,
        state_delta: Mapping[str, Any],
    ) -> SessionRecord | None:
        """Merge a state delta into a process-local session."""

        stored = self._sessions.get((user_id, session_id))
        if stored is None:
            return None
        async with stored.lock:
            stored.state.update(dict(state_delta))
            stored.updated_at = _timestamp()
            return _record(session_id, stored)

    async def _delete_session(self, *, session_id: str, user_id: str) -> bool:
        """Delete one process-local session after its active lease exits."""

        key = (user_id, session_id)
        stored = self._sessions.get(key)
        if stored is None:
            return False
        async with stored.lock:
            await self._purge_linked_history(user_id, session_id)
            await self._purge_session(user_id, session_id)
            async with self._lock:
                if self._sessions.get(key) is not stored:
                    return False
                self._sessions.pop(key)
                return True

    async def _purge_session(self, user_id: str, session_id: str) -> None:
        """Session-only stores have no associated execution state."""

    @asynccontextmanager
    async def _acquire_session(self, owner: _LeaseOwner) -> AsyncIterator[SessionLease]:
        """Hold exclusive access to one process-local session."""

        stored = self._sessions.get((owner.user_id, owner.session_id))
        if stored is None:
            raise KeyError("session not found")
        async with stored.lock:
            yield _InMemoryLease(owner.session_id, stored)

    async def close(self) -> None:
        """Discard all process-local session state."""

        async with self._lock:
            self._sessions.clear()


def _record(
    session_id: str, stored: _StoredSession, *, serialize: bool = True
) -> SessionRecord:
    state = json_value(stored.state) if serialize else dict(stored.state)
    application_data = (
        json_value(stored.application_data)
        if serialize
        else dict(stored.application_data)
    )
    return SessionRecord(
        id=session_id,
        user_id=stored.user_id,
        state=state,
        application_data=application_data,
        created_at=stored.created_at,
        updated_at=stored.updated_at,
    )


def _require_text(value: Any, name: str) -> None:
    if not isinstance(value, str) or not value.strip():
        raise ValueError(f"{name} must be a non-empty string")


def _require_list_options(after: str | None, limit: int | None) -> None:
    """Validate optional keyset bounds shared by session-store implementations."""

    if after is not None:
        _require_text(after, "after")
    if limit is not None and (type(limit) is not int or limit < 1):
        raise ValueError("limit must be a positive integer")


def _timestamp() -> str:
    return datetime.now(timezone.utc).isoformat()


__all__ = [
    "InMemorySessionStore",
    "SessionLease",
    "SessionStore",
]

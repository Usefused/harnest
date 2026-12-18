"""Framework-neutral session storage, execution leases and owner cancellation."""

from __future__ import annotations

import asyncio
from collections.abc import Collection
from contextlib import asynccontextmanager
from contextvars import ContextVar
from dataclasses import dataclass, field
from datetime import datetime, timezone
import math
import time
from typing import TYPE_CHECKING, Any, AsyncContextManager, AsyncIterator, Callable, Mapping, Protocol, Sequence, runtime_checkable

from ._json import json_value
from .runtime_contract import SessionConflictError, SessionRecord


if TYPE_CHECKING:
    from ._durability_records import DurableRecords


_DYNAMIC_AGENT_PLUGINS_APPLICATION_KEY = "_harnest_dynamic_agent_plugins"
_SERVER_STATE_APPLICATION_KEY = "_harnest_server_state"
_PRIVATE_SESSION_APPLICATION_KEYS = frozenset(
    {_DYNAMIC_AGENT_PLUGINS_APPLICATION_KEY, _SERVER_STATE_APPLICATION_KEY}
)
_RESERVED_STATE_PREFIX = "_harnest"
_DEFAULT_REAP_INTERVAL_SECONDS = 60.0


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
    """In-memory storage record for one tenant-scoped session."""

    user_id: str
    state: dict[str, Any]
    application_data: dict[str, Any] = field(default_factory=dict)
    created_at: str = field(default_factory=lambda: _timestamp())
    updated_at: str = field(default_factory=lambda: _timestamp())
    ttl_seconds: float | None = None
    expires_at: float | None = None
    hidden: bool = False
    lock: asyncio.Lock = field(default_factory=asyncio.Lock)


class _InMemoryLease:
    """Exclusive process-local session lease supporting state, app data, and server state."""

    def __init__(
        self,
        session_id: str,
        stored: _StoredSession,
        *,
        clock: Callable[[], float] = time.time,
    ) -> None:
        """Bind one leased in-memory session record and its time source."""
        self._session_id = session_id
        self._stored = stored
        self._clock = clock

    @property
    def record(self) -> SessionRecord:
        """Return the current detached view of the leased session."""
        return _record(self._session_id, self._stored, serialize=False)

    async def patch_state(self, delta: Mapping[str, Any]) -> SessionRecord:
        """Merge a state delta and return the updated session snapshot."""
        self._stored.state.update(dict(delta))
        self._stored.updated_at = _timestamp_from_epoch(self._clock())
        return self.record

    async def replace_state(self, state: Mapping[str, Any]) -> SessionRecord:
        """Replace framework-owned state without disturbing application or server data."""
        self._stored.state = dict(state)
        self._stored.updated_at = _timestamp_from_epoch(self._clock())
        return self.record

    async def replace_application_data(
        self, data: Mapping[str, Any]
    ) -> SessionRecord:
        """Replace only public application data while preserving server_state."""
        self._stored.application_data = _merge_application_data_preserving_server_state(
            self._stored.application_data, data
        )
        self._stored.updated_at = _timestamp_from_epoch(self._clock())
        return self.record

    async def patch_server_state(self, delta: Mapping[str, Any]) -> SessionRecord:
        """Merge trusted keys into server_state without modifying public application data."""
        normalized = _validate_server_state(delta, name="server_state_delta")
        public_data, current_server = _split_application_data(
            self._stored.application_data, serialize=False
        )
        merged = {**current_server, **normalized}
        self._stored.application_data = _pack_application_data(public_data, merged)
        self._stored.updated_at = _timestamp_from_epoch(self._clock())
        return self.record

    async def replace_server_state(
        self, server_state: Mapping[str, Any]
    ) -> SessionRecord:
        """Replace trusted server_state while preserving public application data."""
        normalized = _validate_server_state(server_state, name="server_state")
        public_data, _ = _split_application_data(
            self._stored.application_data, serialize=False
        )
        self._stored.application_data = _pack_application_data(public_data, normalized)
        self._stored.updated_at = _timestamp_from_epoch(self._clock())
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

    # Stores that also write to disk say so, because recovery needs the conversation.
    _survives_restart = False

    def __init__(
        self,
        *,
        default_ttl_seconds: float | None = None,
        reap_interval_seconds: float | None = None,
        protected_state_keys: Collection[str] = (),
        protected_state_prefixes: Collection[str] = (),
        clock: Callable[[], float] = time.time,
    ) -> None:
        """Configure optional idle TTL defaults, protected keys, and time source."""
        super().__init__()
        self._default_ttl_seconds = _validate_ttl_seconds(
            default_ttl_seconds, name="default_ttl_seconds"
        )
        self._reap_interval_seconds = _validate_reap_interval_seconds(
            reap_interval_seconds
        )
        self._protected_state_keys, self._protected_state_prefixes = (
            _validate_protected_state_config(
                protected_state_keys, protected_state_prefixes
            )
        )
        self._clock = clock
        self._sessions: dict[tuple[str, str], _StoredSession] = {}
        self._lock = asyncio.Lock()
        self._expiry_event = asyncio.Event()
        self._expiry_listeners: list[Callable[[], None]] = []

    def filter_client_state(self, state: Mapping[str, Any]) -> dict[str, Any]:
        """Strip configured protected keys from untrusted client state writes."""
        return _filter_protected_state(
            state, self._protected_state_keys, self._protected_state_prefixes
        )

    def next_expiry_at(self) -> float | None:
        """Return the earliest inactive session expiry epoch so reapers sleep without polling."""
        earliest: float | None = None
        for (user_id, session_id), stored in self._sessions.items():
            # Skip non-expiring and actively leased sessions so the reaper never spins.
            if stored.expires_at is None or self.session_active(
                user_id=user_id, session_id=session_id
            ):
                continue
            # Track the smallest deadline across all expiring inactive sessions.
            if earliest is None or stored.expires_at < earliest:
                earliest = stored.expires_at
        return earliest

    def _add_expiry_listener(self, listener: Callable[[], None]) -> None:
        """Register a callback fired when an expiring session is scheduled."""
        # Deduplicate registrations so repeated starts never fire duplicate callbacks.
        if listener not in self._expiry_listeners:
            self._expiry_listeners.append(listener)

    def _remove_expiry_listener(self, listener: Callable[[], None]) -> None:
        """Unregister a previously attached expiry scheduling callback."""
        # Ignore duplicate removals during idempotent driver teardown.
        if listener in self._expiry_listeners:
            self._expiry_listeners.remove(listener)

    def _notify_expiry_changed(self) -> None:
        """Wake any attached background reaper to re-evaluate the next expiry deadline."""
        self._expiry_event.set()
        for listener in tuple(self._expiry_listeners):
            listener()

    def _is_stored_session_expired(
        self, user_id: str, session_id: str, stored: _StoredSession, now: float
    ) -> bool:
        """Return True only when a session's idle TTL passed while no lease was active."""
        # Non-expiring sessions never expire.
        if stored.expires_at is None:
            return False
        # Active execution leases must never be expired out from under running work.
        if self.session_active(user_id=user_id, session_id=session_id):
            return False
        return stored.expires_at <= now

    def _touch_expiry(self, stored: _StoredSession) -> None:
        """Refresh a sliding idle TTL deadline after session activity."""
        # Non-expiring sessions keep expires_at unset.
        if stored.ttl_seconds is None:
            return
        stored.expires_at = self._clock() + stored.ttl_seconds
        self._notify_expiry_changed()

    async def start(self) -> None:
        """Satisfy the application-owned store lifecycle without external I/O."""

    async def create(
        self,
        *,
        session_id: str,
        user_id: str,
        state: Mapping[str, Any],
        ttl_seconds: float | None = None,
        hidden: bool = False,
        server_state: Mapping[str, Any] | None = None,
    ) -> SessionRecord:
        """Create one process-local tenant-scoped session, reclaiming expired conflicts."""

        _require_text(session_id, "session_id")
        _require_text(user_id, "user_id")
        _require_bool(hidden, "hidden")
        effective_ttl = _resolve_ttl_seconds(ttl_seconds, self._default_ttl_seconds)
        validated_server = _validate_server_state(server_state, name="server_state")
        filtered_state = self.filter_client_state(state)
        key = (user_id, session_id)
        await self._reclaim_if_expired(user_id=user_id, session_id=session_id)
        async with self._lock:
            # Reject active or non-expired duplicates after giving expired rows a chance to reclaim.
            if key in self._sessions:
                raise SessionConflictError("session already exists")
            now = self._clock()
            stamp = _timestamp_from_epoch(now)
            expires_at = None if effective_ttl is None else now + effective_ttl
            stored = _StoredSession(
                user_id=user_id,
                state=filtered_state,
                application_data=_pack_application_data({}, validated_server),
                created_at=stamp,
                updated_at=stamp,
                ttl_seconds=effective_ttl,
                expires_at=expires_at,
                hidden=hidden,
            )
            self._sessions[key] = stored
            # Wake a sleeping reaper whenever a new expiring session enters the store.
            if expires_at is not None:
                self._notify_expiry_changed()
        return _record(session_id, stored)

    async def get(
        self, *, session_id: str, user_id: str
    ) -> SessionRecord | None:
        """Read one process-local session, reclaiming expired entries and refreshing idle TTL."""

        stored = self._sessions.get((user_id, session_id))
        # Missing sessions return None without touching locks.
        if stored is None:
            return None
        # Lazy reclamation removes expired inactive sessions together with linked history.
        if self._is_stored_session_expired(user_id, session_id, stored, self._clock()):
            await self.delete(session_id=session_id, user_id=user_id)
            return None
        # Refresh sliding idle TTL on read activity.
        self._touch_expiry(stored)
        # A detached snapshot is synchronous, like list(). Waiting on a parked
        # execution here would prevent the transport's pre-delete lookup.
        return _record(session_id, stored)

    async def list(
        self,
        *,
        user_id: str,
        after: str | None = None,
        limit: int | None = None,
        include_hidden: bool = False,
    ) -> Sequence[SessionRecord]:
        """List an ordered keyset page excluding expired and (by default) hidden sessions."""

        _require_text(user_id, "user_id")
        _require_list_options(after, limit)
        _require_bool(include_hidden, "include_hidden")
        now = self._clock()
        pairs = sorted(
            (
                (session_id, stored)
                for (owner, session_id), stored in self._sessions.items()
                if owner == user_id
                and (after is None or session_id > after)
                and (include_hidden or not stored.hidden)
                and not self._is_stored_session_expired(user_id, session_id, stored, now)
            ),
            key=lambda item: item[0],
        )
        # Apply limit only after filtering visibility and expiry so keyset pages stay exact.
        if limit is not None:
            pairs = pairs[:limit]
        return tuple(_record(session_id, stored) for session_id, stored in pairs)

    async def update(
        self,
        *,
        session_id: str,
        user_id: str,
        state_delta: Mapping[str, Any],
        server_state_delta: Mapping[str, Any] | None = None,
        ttl_seconds: float | None = None,
        hidden: bool | None = None,
    ) -> SessionRecord | None:
        """Merge client/server state deltas and optional TTL/visibility updates."""

        validated_ttl, validated_server = _validate_update_options(
            ttl_seconds=ttl_seconds,
            hidden=hidden,
            server_state_delta=server_state_delta,
        )
        stored = self._sessions.get((user_id, session_id))
        # Missing sessions return None without creating a new entry.
        if stored is None:
            return None
        # Expired inactive sessions cannot be mutated; reclaim them first.
        if self._is_stored_session_expired(user_id, session_id, stored, self._clock()):
            await self.delete(session_id=session_id, user_id=user_id)
            return None
        filtered_delta = self.filter_client_state(state_delta)
        async with stored.lock:
            # Guard against a deletion that completed while waiting for the per-session lock.
            if self._sessions.get((user_id, session_id)) is not stored:
                return None
            return self._apply_update_locked(
                session_id,
                stored,
                filtered_delta,
                validated_server,
                validated_ttl,
                hidden,
            )

    def _apply_update_locked(
        self,
        session_id: str,
        stored: _StoredSession,
        state_delta: Mapping[str, Any],
        server_state_delta: dict[str, Any] | None,
        ttl_seconds: float | None,
        hidden: bool | None,
    ) -> SessionRecord:
        """Apply validated mutations while holding the session's lock."""
        stored.state.update(state_delta)
        # Merge server-only state without clobbering existing public application_data.
        if server_state_delta is not None:
            public_data, current_server = _split_application_data(
                stored.application_data, serialize=False
            )
            stored.application_data = _pack_application_data(
                public_data, {**current_server, **server_state_delta}
            )
        # Update TTL and visibility only when explicitly supplied.
        if ttl_seconds is not None:
            stored.ttl_seconds = ttl_seconds
        if hidden is not None:
            stored.hidden = hidden
        now = self._clock()
        stored.updated_at = _timestamp_from_epoch(now)
        # Refresh sliding idle TTL on every mutation.
        if stored.ttl_seconds is not None:
            stored.expires_at = now + stored.ttl_seconds
            self._notify_expiry_changed()
        return _record(session_id, stored)

    async def reap_expired(self, *, limit: int = 500) -> int:
        """Delete up to limit expired inactive sessions and purge their linked history."""
        bounded = _require_positive_int(limit, "limit")
        now = self._clock()
        candidates = sorted(
            (
                (stored.expires_at, user_id, session_id)
                for (user_id, session_id), stored in self._sessions.items()
                if stored.expires_at is not None
                and self._is_stored_session_expired(user_id, session_id, stored, now)
            ),
            key=lambda item: item[0],
        )[:bounded]
        reaped = 0
        for _deadline, user_id, session_id in candidates:
            stored = self._sessions.get((user_id, session_id))
            # Skip entries that became active or were refreshed while previous deletes awaited.
            if stored is None or not self._is_stored_session_expired(
                user_id, session_id, stored, self._clock()
            ):
                continue
            if await self.delete(session_id=session_id, user_id=user_id):
                reaped += 1
        return reaped

    async def _reclaim_if_expired(self, *, user_id: str, session_id: str) -> None:
        """Delete an expired inactive session before attempting conflict-checked creation."""
        stored = self._sessions.get((user_id, session_id))
        # Only reclaim when an existing entry is both expired and idle.
        if stored is not None and self._is_stored_session_expired(
            user_id, session_id, stored, self._clock()
        ):
            await self.delete(session_id=session_id, user_id=user_id)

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
        """Hold exclusive access to one process-local session and refresh idle TTL on exit."""

        key = (owner.user_id, owner.session_id)
        stored = self._sessions.get(key)
        if stored is None:
            raise KeyError("session not found")
        async with stored.lock:
            # Re-verify membership after awaiting the lock in case a delete raced us.
            if self._sessions.get(key) is not stored:
                raise KeyError("session not found")
            # Reject and reclaim a session that was already expired before any lease existed.
            if (
                stored.expires_at is not None
                and stored.expires_at <= self._clock()
                and len(self._holders.get(key, {})) <= 1
            ):
                await self._purge_linked_history(owner.user_id, owner.session_id)
                await self._purge_session(owner.user_id, owner.session_id)
                async with self._lock:
                    if self._sessions.get(key) is stored:
                        self._sessions.pop(key)
                raise KeyError("session not found")
            try:
                yield _InMemoryLease(owner.session_id, stored, clock=self._clock)
            finally:
                # Start the sliding idle window fresh once execution finishes, if still present.
                if self._sessions.get(key) is stored:
                    self._touch_expiry(stored)

    async def close(self) -> None:
        """Discard all process-local session state."""

        async with self._lock:
            self._sessions.clear()
        self._notify_expiry_changed()


def _record(
    session_id: str, stored: _StoredSession, *, serialize: bool = True
) -> SessionRecord:
    """Build a public-safe SessionRecord with separated application_data and server_state."""
    state = json_value(stored.state) if serialize else dict(stored.state)
    application_data, server_state = _split_application_data(
        stored.application_data, serialize=serialize
    )
    expires_at = (
        None
        if stored.expires_at is None
        else _timestamp_from_epoch(stored.expires_at)
    )
    return SessionRecord(
        id=session_id,
        user_id=stored.user_id,
        state=state,
        application_data=application_data,
        created_at=stored.created_at,
        updated_at=stored.updated_at,
        expires_at=expires_at,
        hidden=stored.hidden,
        server_state=server_state,
    )


def _split_application_data(
    raw: Mapping[str, Any] | None, *, serialize: bool = True
) -> tuple[dict[str, Any], dict[str, Any]]:
    """Separate public application_data from the private _harnest_server_state lane."""
    # Preserve empty defaults when legacy rows omit application_data.
    raw_dict = dict(raw) if isinstance(raw, Mapping) else {}
    raw_server = raw_dict.pop(_SERVER_STATE_APPLICATION_KEY, None)
    # Extract server_state only when stored as a mapping; otherwise treat as empty.
    if isinstance(raw_server, Mapping):
        server_state = json_value(raw_server) if serialize else dict(raw_server)
    else:
        server_state = {}
    application_data = json_value(raw_dict) if serialize else raw_dict
    return application_data, server_state


def _pack_application_data(
    application_data: Mapping[str, Any] | None,
    server_state: Mapping[str, Any] | None,
) -> dict[str, Any]:
    """Pack public application_data and optional server_state into one JSON storage object."""
    # Reject non-mapping application_data payloads early.
    if application_data is not None and not isinstance(application_data, Mapping):
        raise TypeError("application_data must be a mapping")
    packed = json_value(dict(application_data or {}))
    # Never let public application_data overwrite the private server_state lane directly.
    packed.pop(_SERVER_STATE_APPLICATION_KEY, None)
    normalized_server = _validate_server_state(server_state, name="server_state")
    # Omit the private key when empty so stored JSON stays identical for ordinary sessions.
    if normalized_server:
        packed[_SERVER_STATE_APPLICATION_KEY] = normalized_server
    return packed


def _merge_application_data_preserving_server_state(
    existing_raw: Mapping[str, Any] | None,
    new_application_data: Mapping[str, Any],
) -> dict[str, Any]:
    """Replace public application_data while retaining any previously stored server_state."""
    _, existing_server = _split_application_data(existing_raw, serialize=False)
    return _pack_application_data(new_application_data, existing_server)


def _validate_server_state(value: Any, *, name: str) -> dict[str, Any]:
    """Validate and JSON-normalize an optional server_state mapping."""
    # Treat omitted server_state as an empty mapping.
    if value is None:
        return {}
    # Require a mapping so server_state always serializes to a JSON object.
    if not isinstance(value, Mapping):
        raise TypeError(f"{name} must be a mapping")
    normalized = json_value(dict(value))
    return normalized


def _has_reserved_state_key(state: Mapping[str, Any]) -> bool:
    """Return True when a client-supplied state mapping contains any reserved Harnest key."""
    return any(
        isinstance(key, str) and key.startswith(_RESERVED_STATE_PREFIX)
        for key in state
    )


def _is_protected_state_key(
    key: str, keys: Collection[str], prefixes: Collection[str]
) -> bool:
    """Return True when a state key matches configured exact or prefix protections."""
    return key in keys or any(key.startswith(prefix) for prefix in prefixes)


def _filter_protected_state(
    state: Mapping[str, Any],
    keys: Collection[str],
    prefixes: Collection[str],
) -> dict[str, Any]:
    """Return a shallow copy of state with configured protected keys stripped."""
    # Fast-path when no store-level key protections are configured.
    if not keys and not prefixes:
        return dict(state)
    return {
        key: value
        for key, value in state.items()
        if not (isinstance(key, str) and _is_protected_state_key(key, keys, prefixes))
    }


def _validate_protected_state_items(values: Any, *, name: str) -> tuple[str, ...]:
    """Validate one collection of non-empty protected state keys or prefixes."""
    # Reject raw strings and byte buffers so callers cannot split a single key into characters.
    if isinstance(values, (str, bytes, bytearray)) or not isinstance(
        values, Collection
    ):
        raise TypeError(f"{name} must be a collection of non-empty strings")
    validated: list[str] = []
    for item in values:
        # Reject empty or non-string entries before storing the protection rules.
        if not isinstance(item, str) or not item:
            raise ValueError(f"{name} entries must be non-empty strings")
        validated.append(item)
    return tuple(dict.fromkeys(validated))


def _validate_protected_state_config(
    keys: Collection[str], prefixes: Collection[str]
) -> tuple[frozenset[str], tuple[str, ...]]:
    """Validate and freeze store-level protected client state key rules."""
    validated_keys = _validate_protected_state_items(keys, name="protected_state_keys")
    validated_prefixes = _validate_protected_state_items(
        prefixes, name="protected_state_prefixes"
    )
    return frozenset(validated_keys), validated_prefixes


def _validate_ttl_seconds(value: Any, *, name: str = "ttl_seconds") -> float | None:
    """Validate an optional positive finite duration in seconds."""
    # Omitted TTL means no per-session or default idle expiration.
    if value is None:
        return None
    # Reject booleans, non-numbers, NaN/Inf, and non-positive durations.
    if (
        isinstance(value, bool)
        or not isinstance(value, (int, float))
        or not math.isfinite(value)
        or value <= 0
    ):
        raise ValueError(f"{name} must be a positive finite number")
    return float(value)


def _resolve_ttl_seconds(
    ttl_seconds: float | None, default_ttl_seconds: float | None
) -> float | None:
    """Validate an explicit TTL or fall back to the store's default TTL."""
    validated = _validate_ttl_seconds(ttl_seconds, name="ttl_seconds")
    return default_ttl_seconds if validated is None else validated


def _validate_reap_interval_seconds(value: Any) -> float:
    """Validate an optional background reaper sweep interval, defaulting to 60 seconds."""
    # Default shared-store sweeps to once per minute when unspecified.
    if value is None:
        return _DEFAULT_REAP_INTERVAL_SECONDS
    validated = _validate_ttl_seconds(value, name="reap_interval_seconds")
    assert validated is not None
    return validated


def _validate_update_options(
    *,
    ttl_seconds: float | None,
    hidden: bool | None,
    server_state_delta: Mapping[str, Any] | None,
) -> tuple[float | None, dict[str, Any] | None]:
    """Validate optional TTL, visibility, and server_state_delta arguments for update()."""
    # Reject non-boolean visibility changes when explicitly provided.
    if hidden is not None:
        _require_bool(hidden, "hidden")
    validated_ttl = _validate_ttl_seconds(ttl_seconds, name="ttl_seconds")
    validated_server = (
        None
        if server_state_delta is None
        else _validate_server_state(server_state_delta, name="server_state_delta")
    )
    return validated_ttl, validated_server


def _require_bool(value: Any, name: str) -> None:
    """Reject non-boolean flags strictly so truthy integers or strings cannot slip through."""
    # Enforce exact bool type rather than truthiness.
    if not isinstance(value, bool):
        raise TypeError(f"{name} must be a boolean")


def _require_positive_int(value: Any, name: str) -> int:
    """Validate a positive integer bound such as a reaper batch limit."""
    # Reject booleans, floats, and non-positive integers.
    if type(value) is not int or value < 1:
        raise ValueError(f"{name} must be a positive integer")
    return value


def _require_text(value: Any, name: str) -> None:
    """Reject non-string or blank identifier values."""
    if not isinstance(value, str) or not value.strip():
        raise ValueError(f"{name} must be a non-empty string")


def _require_list_options(after: str | None, limit: int | None) -> None:
    """Validate optional keyset bounds shared by session-store implementations."""

    if after is not None:
        _require_text(after, "after")
    if limit is not None and (type(limit) is not int or limit < 1):
        raise ValueError("limit must be a positive integer")


def _timestamp() -> str:
    """Return the current UTC timestamp in ISO-8601 format."""
    return datetime.now(timezone.utc).isoformat()


def _timestamp_from_epoch(epoch: float) -> str:
    """Format a UTC epoch timestamp in ISO-8601 format."""
    return datetime.fromtimestamp(epoch, tz=timezone.utc).isoformat()


def _parse_epoch(value: str | None) -> float | None:
    """Parse an optional ISO-8601 timestamp into UTC epoch seconds."""
    # Return None when the session has no expiry timestamp.
    if value is None:
        return None
    parsed = datetime.fromisoformat(value.replace("Z", "+00:00"))
    # Assume UTC only if a legacy timestamp lacked timezone info.
    if parsed.tzinfo is None:
        parsed = parsed.replace(tzinfo=timezone.utc)
    return parsed.timestamp()


async def _forward_create_session(
    target: Any,
    *,
    session_id: str,
    user_id: str,
    state: Mapping[str, Any],
    ttl_seconds: float | None = None,
    hidden: bool = False,
    server_state: Mapping[str, Any] | None = None,
    method: str = "create_session",
) -> SessionRecord:
    """Forward create_session arguments, omitting defaults for legacy driver compatibility."""
    kwargs: dict[str, Any] = {
        "session_id": session_id,
        "user_id": user_id,
        "state": state,
    }
    # Forward optional policy parameters only when non-default so legacy drivers keep working.
    if ttl_seconds is not None:
        kwargs["ttl_seconds"] = ttl_seconds
    if hidden:
        kwargs["hidden"] = True
    if server_state:
        kwargs["server_state"] = server_state
    return await getattr(target, method)(**kwargs)


async def _forward_list_sessions(
    target: Any,
    *,
    user_id: str,
    after: str | None = None,
    limit: int | None = None,
    include_hidden: bool = False,
    method: str = "list_sessions",
) -> Sequence[SessionRecord]:
    """Forward list_sessions arguments, omitting defaults for legacy driver compatibility."""
    kwargs: dict[str, Any] = {"user_id": user_id}
    # Preserve existing pagination signature when neither bound was supplied.
    if after is not None or limit is not None:
        kwargs["after"] = after
        kwargs["limit"] = limit
    # Pass include_hidden only when explicitly requested so legacy fakes stay compatible.
    if include_hidden:
        kwargs["include_hidden"] = True
    return await getattr(target, method)(**kwargs)


async def _forward_update_session(
    target: Any,
    *,
    session_id: str,
    user_id: str,
    state_delta: Mapping[str, Any],
    server_state_delta: Mapping[str, Any] | None = None,
    ttl_seconds: float | None = None,
    hidden: bool | None = None,
    method: str = "update_session",
) -> SessionRecord | None:
    """Forward update_session arguments, omitting defaults for legacy driver compatibility."""
    kwargs: dict[str, Any] = {
        "session_id": session_id,
        "user_id": user_id,
        "state_delta": state_delta,
    }
    # Forward optional server/TTL/visibility mutations only when explicitly specified.
    if server_state_delta is not None:
        kwargs["server_state_delta"] = server_state_delta
    if ttl_seconds is not None:
        kwargs["ttl_seconds"] = ttl_seconds
    if hidden is not None:
        kwargs["hidden"] = hidden
    return await getattr(target, method)(**kwargs)


__all__ = [
    "InMemorySessionStore",
    "SessionLease",
    "SessionStore",
]

"""Redis-backed Harnest session, checkpoint, and continuation storage."""

from __future__ import annotations

import asyncio
import base64
from collections.abc import AsyncIterator, Mapping, Sequence
from contextlib import asynccontextmanager, suppress
from contextvars import Context
from dataclasses import asdict, replace
from datetime import datetime, timezone
import hashlib
import importlib
import json
import secrets
import time
from typing import Any

from . import store_redis_scripts as scripts
from ._json import json_value
from .checkpoint import (
    A2ATaskConflictError,
    A2ATaskCursorError,
    A2ATaskPage,
    A2ATaskRecord,
    HarnestStore,
    _require_a2a_list_options,
    _require_fields,
)
from ._durability_delegate import DurabilityDelegate
from .durability_store_redis import RedisDurabilityStore
from .logging import get_logger
from .runtime_contract import SessionConflictError, SessionRecord
from .session import SessionLease, _LeaseOwner, _SessionActivity, _require_list_options


_SCHEMA_VERSION = "5"
_MIGRATABLE_SCHEMA_VERSIONS = frozenset({"1", "2", "3", "4"})
_AUDIT = get_logger("store.audit")
_A2A_MISSING_TIMESTAMP_SCORE = -62_135_596_800_000_000
_A2A_MUTATION_RETRIES = 8


class RedisStore(_SessionActivity, HarnestStore, DurabilityDelegate):
    """Combined Redis store with atomic CAS and renewable execution leases.

    Production durability depends on Redis persistence, replication, and
    failover configuration; Postgres remains the reference durable backend.
    """

    def __init__(
        self,
        url: str,
        *,
        prefix: str = "harnest",
        session_ttl_seconds: int | None = None,
        checkpoint_ttl_seconds: int = 604_800,
        lease_seconds: int = 60,
        lease_wait_seconds: float = 30,
        client_options: Mapping[str, Any] | None = None,
        _client: Any = None,
    ) -> None:
        """Configure bounded leases, data retention, and injected-client ownership."""

        super().__init__()
        _require_text(url, "url")
        _require_text(prefix, "prefix")
        _require_positive(checkpoint_ttl_seconds, "checkpoint_ttl_seconds")
        _require_positive(lease_seconds, "lease_seconds")
        _require_optional_positive(session_ttl_seconds, "session_ttl_seconds")
        if lease_wait_seconds < 0:
            raise ValueError("lease_wait_seconds cannot be negative")
        self._url = url
        self._prefix = prefix.rstrip(":")
        # Redis Cluster requires every key touched by one Lua script to share a
        # slot. A per-store hash tag preserves atomicity across run/index keys.
        self._slot = "{" + _digest(self._prefix)[:16] + "}"
        self._session_ttl = session_ttl_seconds or 0
        self._checkpoint_ttl = checkpoint_ttl_seconds
        self._lease_ms = lease_seconds * 1000
        self._lease_wait = lease_wait_seconds
        self._executions: dict[str, tuple[str, _LeaseOwner]] = {}
        self._watcher: asyncio.Task[None] | None = None
        self._client_options = dict(client_options or {})
        self._client = _client
        self._owns_client = _client is None

    async def start(self) -> None:
        """Open the client and establish the compatible schema marker."""

        if self._client is None:
            self._client = _create_client(self._url, self._client_options)
        schema_key = self._key("schema")
        await self._client.set(schema_key, _SCHEMA_VERSION, nx=True)
        version = _text(await self._client.get(schema_key))
        if version in _MIGRATABLE_SCHEMA_VERSIONS:
            # Only the session and A2A indexes remain in this schema.
            await self._client.set(schema_key, _SCHEMA_VERSION)
            version = _text(await self._client.get(schema_key))
        if version != _SCHEMA_VERSION:
            raise RuntimeError(
                f"unsupported Harnest Redis schema {version!r}; expected {_SCHEMA_VERSION}"
            )
        if self._sessions_only():
            return
        # Durable records share this client and live under the same prefix.
        self._durability_records = RedisDurabilityStore(
            self._url, prefix=self._prefix, _client=self._client
        )
        await self._durability_records.start()

    async def create(
        self, *, session_id: str, user_id: str, state: Mapping[str, Any]
    ) -> SessionRecord:
        """Create one tenant-scoped session with an atomic Lua mutation."""

        _require_text(session_id, "session_id")
        _require_text(user_id, "user_id")
        record = SessionRecord(
            id=session_id,
            user_id=user_id,
            state=json_value(state),
            created_at=_timestamp(),
            updated_at=_timestamp(),
        )
        keys = (self._session_key(user_id, session_id), self._user_key(user_id))
        try:
            created = await self._eval(
                scripts.CREATE_SESSION,
                keys,
                (_session_dump(record), session_id, self._session_ttl),
            )
        except Exception:
            _audit("session.create", "user", "failed", "redis")
            raise
        if not created:
            _audit("session.create", "user", "failed", "redis")
            raise SessionConflictError("session already exists")
        _audit("session.create", "user", "committed", "redis")
        return record

    async def get(
        self, *, session_id: str, user_id: str
    ) -> SessionRecord | None:
        """Read one tenant-scoped session from Redis."""

        raw = await self._require_client().get(
            self._session_key(user_id, session_id)
        )
        return None if raw is None else _session_load(raw)

    async def list(
        self,
        *,
        user_id: str,
        after: str | None = None,
        limit: int | None = None,
    ) -> Sequence[SessionRecord]:
        """Read one lexicographically ordered keyset page with one MGET."""

        _require_text(user_id, "user_id")
        _require_list_options(after, limit)
        client = self._require_client()
        if after is None and limit is None:
            session_ids = await client.zrange(self._user_key(user_id), 0, -1)
        else:
            minimum = "-" if after is None else f"({after}"
            options = {} if limit is None else {"start": 0, "num": limit}
            session_ids = await client.zrangebylex(
                self._user_key(user_id), minimum, "+", **options
            )
        if not session_ids:
            return ()
        keys = [self._session_key(user_id, _text(item)) for item in session_ids]
        # MGET keeps this set-based even when a user owns many sessions.
        values = await client.mget(keys)
        return tuple(_session_load(raw) for raw in values if raw is not None)

    async def put_a2a_task(self, record: A2ATaskRecord) -> A2ATaskRecord:
        """Atomically update one A2A record and all of its query indexes."""

        from ._session_cleanup import index_application

        if getattr(self, "_durability_records", None) is not None:
            await index_application(self, record.application_id, record.user_id, record.context_id)
        try:
            for _attempt in range(_A2A_MUTATION_RETRIES):
                stored = await self._put_a2a_task_once(record)
                if stored is not None:
                    _audit("a2a.task_saved", "agent", "committed", "redis")
                    return stored
        except Exception:
            _audit("a2a.task_saved", "agent", "failed", "redis")
            raise
        _audit("a2a.task_saved", "agent", "failed", "redis")
        raise A2ATaskConflictError("A2A task changed during persistence")

    async def get_a2a_task(
        self, *, application_id: str, user_id: str, task_id: str
    ) -> A2ATaskRecord | None:
        """Read one task through its digested application and owner key."""

        _require_fields(application_id, user_id, task_id)
        raw = await self._require_client().get(
            self._a2a_task_key(application_id, user_id, task_id)
        )
        return None if raw is None else _a2a_task_load(raw)

    async def list_a2a_tasks(
        self,
        *,
        application_id: str,
        user_id: str,
        context_id: str | None = None,
        status: int | None = None,
        status_timestamp_after: str | None = None,
        cursor_task_id: str | None = None,
        limit: int = 51,
    ) -> A2ATaskPage:
        """Use one prefiltered sorted index and one batched record read."""

        _require_a2a_list_options(
            application_id,
            user_id,
            context_id,
            status,
            status_timestamp_after,
            cursor_task_id,
            limit,
        )
        index = self._a2a_task_index(
            application_id, user_id, context_id=context_id, status=status
        )
        minimum = _a2a_minimum_score(status_timestamp_after)
        client = self._require_client()
        offset = await _redis_a2a_cursor_offset(
            client, index, cursor_task_id, minimum
        )
        total = await client.zcount(index, minimum, "+inf")
        task_ids = await client.zrevrangebyscore(
            index, "+inf", minimum, start=offset, num=limit
        )
        records = await self._load_a2a_task_page(
            application_id, user_id, task_ids
        )
        return A2ATaskPage(records, int(total))

    async def delete_a2a_task(
        self, *, application_id: str, user_id: str, task_id: str
    ) -> bool:
        """Delete a record and every selected-list index with optimistic CAS."""

        _require_fields(application_id, user_id, task_id)
        try:
            for _attempt in range(_A2A_MUTATION_RETRIES):
                deleted = await self._delete_a2a_task_once(
                    application_id, user_id, task_id
                )
                if deleted is not None:
                    if deleted:
                        _audit(
                            "a2a.task_deleted", "user", "committed", "redis"
                        )
                    return deleted
        except Exception:
            _audit("a2a.task_deleted", "user", "failed", "redis")
            raise
        _audit("a2a.task_deleted", "user", "failed", "redis")
        raise A2ATaskConflictError("A2A task changed during deletion")

    async def _put_a2a_task_once(
        self, record: A2ATaskRecord
    ) -> A2ATaskRecord | None:
        """Attempt one index-safe compare-and-swap for an A2A snapshot."""

        client = self._require_client()
        record_key = self._a2a_task_key(
            record.application_id, record.user_id, record.task_id
        )
        current_raw = await client.get(record_key)
        current = None if current_raw is None else _a2a_task_load(current_raw)
        if current is not None and current.context_id != record.context_id:
            raise A2ATaskConflictError(
                "A2A task context cannot change after creation"
            )
        stored = replace(
            record,
            created_at=record.created_at if current is None else current.created_at,
            updated_at=_timestamp(),
        )
        old = stored if current is None else current
        keys = self._a2a_mutation_keys(stored, old)
        result = await self._eval(
            scripts.PUT_A2A_TASK,
            keys,
            (
                "" if current_raw is None else _text(current_raw),
                _a2a_task_dump(stored),
                stored.task_id,
                _a2a_score(stored.status_timestamp),
            ),
        )
        return stored if _text(result) == "ok" else None

    async def _delete_a2a_task_once(
        self, application_id: str, user_id: str, task_id: str
    ) -> bool | None:
        """Attempt one record-matched delete so recreated tasks are preserved."""

        client = self._require_client()
        record_key = self._a2a_task_key(application_id, user_id, task_id)
        current_raw = await client.get(record_key)
        if current_raw is None:
            return False
        current = _a2a_task_load(current_raw)
        keys = self._a2a_mutation_keys(current, current)
        result = _text(
            await self._eval(
                scripts.DELETE_A2A_TASK,
                keys,
                (_text(current_raw), task_id),
            )
        )
        return None if result == "conflict" else result == "deleted"

    async def _load_a2a_task_page(
        self, application_id: str, user_id: str, task_ids: Sequence[Any]
    ) -> tuple[A2ATaskRecord, ...]:
        """Load an indexed page in one MGET and reject broken index references."""

        if not task_ids:
            return ()
        keys = [
            self._a2a_task_key(application_id, user_id, _text(task_id))
            for task_id in task_ids
        ]
        values = await self._require_client().mget(keys)
        if any(raw is None for raw in values):
            raise RuntimeError("A2A task index references a missing record")
        return tuple(_a2a_task_load(raw) for raw in values)

    async def update(
        self,
        *,
        session_id: str,
        user_id: str,
        state_delta: Mapping[str, Any],
    ) -> SessionRecord | None:
        """Atomically merge state while preserving session expiry policy."""

        try:
            async with self._mutation_lock(user_id, session_id):
                raw = await self._eval(
            scripts.UPDATE_SESSION,
                    (
                        self._session_key(user_id, session_id),
                        self._user_key(user_id),
                    ),
                    (_json_dump(state_delta), _timestamp(), self._session_ttl),
                )
        except Exception:
            _audit("session.update", "agent", "failed", "redis")
            raise
        if raw is None:
            return None
        _audit("session.update", "agent", "committed", "redis")
        return _session_load(raw)

    async def _delete_session(self, *, session_id: str, user_id: str) -> bool:
        """Request cancellation before taking the lease and deleting session data."""

        try:
            async with self._mutation_lock(user_id, session_id, deleting=True) as token:
                from ._session_cleanup import purge_history

                await self._purge_linked_history(user_id, session_id)

                if getattr(self, "_durability_records", None) is not None:
                    await purge_history(self, user_id, session_id, tasks=True)
                deleted = await self._eval(
                    scripts.DELETE_SESSION,
                    (
                        self._session_key(user_id, session_id),
                        self._user_key(user_id),
                        self._lease_key(user_id, session_id),
                    ),
                    (session_id, token),
                )
                if deleted == -1:
                    raise SessionConflictError("session deletion lease was lost")
        except Exception:
            _audit("session.delete", "user", "failed", "redis")
            raise
        if not deleted:
            return False
        _audit("session.delete", "user", "committed", "redis")
        return True

    @asynccontextmanager
    async def _acquire_session(self, owner: _LeaseOwner) -> AsyncIterator[SessionLease]:
        """Keep renewing through cancellation until the driver releases its lease."""
        user_id, session_id = owner.user_id, owner.session_id
        lock_key = self._lease_key(user_id, session_id)
        token = secrets.token_hex(16)
        await self._acquire_lock(lock_key, token)
        stop = asyncio.Event()
        renewer = asyncio.create_task(self._renew_lock(lock_key, token, stop))
        marker = lock_key + ":delete"
        self._executions[marker] = (token, owner)
        if self._watcher is None:
            # One batched read per active store. Never retain a caller's credentials
            # in a background task that can outlive its initiating request.
            self._watcher = asyncio.create_task(self._watch_deletes(), context=Context())
        try:
            record = await self.get(session_id=session_id, user_id=user_id)
            if record is None:
                raise KeyError("session not found")
            yield _RedisLease(self, record, lock_key, token)
        finally:
            if self._executions.get(marker) == (token, owner):
                del self._executions[marker]
            if not self._executions:
                await self._stop_watcher()
            stop.set()
            renewer.cancel()
            with suppress(asyncio.CancelledError):
                await renewer
            await self._eval(scripts.COMPARE_DELETE, (lock_key,), (token,))

    async def _watch_deletes(self) -> None:
        """Batch deletion checks only while this process holds execution leases."""
        while self._executions:
            await asyncio.sleep(0.15)
            snapshot = self._executions.copy()
            try:
                requests = await self._require_client().mget(list(snapshot))
            except Exception:
                # The requesting replica refreshes its hint until it gets the lock.
                # A failed read must never be interpreted as cancellation.
                continue
            for marker, requested in zip(snapshot, requests):
                token, owner = snapshot[marker]
                # A lease may have changed while MGET was in flight. Match both
                # the server token and the exact local acquisition we queried.
                if requested in (token, token.encode()) and self._executions.get(marker) is snapshot[marker]:
                    owner.revoke()

    async def _stop_watcher(self) -> None:
        """Detach before awaiting so a concurrent lease starts a fresh watcher."""
        watcher, self._watcher = self._watcher, None
        if watcher is not None:
            watcher.cancel()
            with suppress(asyncio.CancelledError):
                await watcher

    async def close(self) -> None:
        """Stop cancellation reads before closing owned clients."""

        await self._stop_watcher()
        records = getattr(self, "_durability_records", None)
        if records is not None:
            await records.close()
        client, self._client = self._client, None
        if client is not None and self._owns_client:
            close = getattr(client, "aclose", None) or getattr(client, "close", None)
            if callable(close):
                result = close()
                if hasattr(result, "__await__"):
                    await result

    async def _acquire_lock(self, key: str, token: str, *, deleting: bool = False) -> None:
        """Only a waiting delete may signal the current lease holder."""

        deadline = time.monotonic() + self._lease_wait
        while True:
            if deleting and time.monotonic() < deadline:
                acquired = await self._eval(
                    scripts.LOCK_FOR_DELETE, (key, key + ":delete"), (token, self._lease_ms)
                )
            else:
                acquired = await self._require_client().set(
                    key, token, nx=True, px=self._lease_ms
                )
            if acquired:
                return
            if time.monotonic() >= deadline:
                raise SessionConflictError("session execution lease is busy")
            await asyncio.sleep(min(0.05, max(0.0, deadline - time.monotonic())))

    async def _renew_lock(
        self, key: str, token: str, stop: asyncio.Event
    ) -> None:
        """Renew a lease only while its original ownership token still matches."""

        interval = max(0.1, self._lease_ms / 3000)
        while not stop.is_set():
            try:
                await asyncio.wait_for(stop.wait(), timeout=interval)
            except asyncio.TimeoutError:
                renewed = await self._eval(
                    scripts.COMPARE_EXPIRE, (key,), (token, self._lease_ms)
                )
                if not renewed:
                    return

    @asynccontextmanager
    async def _mutation_lock(
        self, user_id: str, session_id: str, *, deleting: bool = False
    ) -> AsyncIterator[str]:
        """Keep deletion exclusive while a separate provider purges its history."""

        key = self._lease_key(user_id, session_id)
        token = secrets.token_hex(16)
        await self._acquire_lock(key, token, deleting=deleting)
        stop = asyncio.Event()
        renewer = asyncio.create_task(self._renew_lock(key, token, stop)) if deleting else None
        try:
            yield token
        finally:
            stop.set()
            if renewer is not None:
                await asyncio.gather(renewer, return_exceptions=True)
            await self._eval(scripts.COMPARE_DELETE, (key,), (token,))

    async def _eval(
        self, script: str, keys: Sequence[str], arguments: Sequence[Any]
    ) -> Any:
        return await self._require_client().eval(
            script, len(keys), *keys, *arguments
        )

    def _require_client(self) -> Any:
        if self._client is None:
            raise RuntimeError("RedisStore.start() must be called first")
        return self._client

    def _key(self, *parts: str) -> str:
        return ":".join((self._prefix, self._slot, *parts))

    def _session_key(self, user_id: str, session_id: str) -> str:
        return self._key("session", _digest(user_id), _digest(session_id))

    def _user_key(self, user_id: str) -> str:
        return self._key("sessions", _digest(user_id))

    def _lease_key(self, user_id: str, session_id: str) -> str:
        return self._key("lease", _digest(user_id), _digest(session_id))

    def _a2a_task_key(
        self, application_id: str, user_id: str, task_id: str
    ) -> str:
        """Keep application, owner, and public task identity out of Redis keys."""

        return self._key(
            "a2a-task",
            _digest(application_id),
            _digest(user_id),
            _digest(task_id),
        )

    def _a2a_task_index(
        self,
        application_id: str,
        user_id: str,
        *,
        context_id: str | None = None,
        status: int | None = None,
    ) -> str:
        """Select the prefiltered sorted index for one A2A query shape."""

        base = (
            "a2a-tasks",
            _digest(application_id),
            _digest(user_id),
        )
        if context_id is not None and status is not None:
            return self._key(
                *base, "context-status", _digest(context_id), str(status)
            )
        if context_id is not None:
            return self._key(*base, "context", _digest(context_id))
        if status is not None:
            return self._key(*base, "status", str(status))
        return self._key(*base, "all")

    def _a2a_mutation_keys(
        self, record: A2ATaskRecord, old: A2ATaskRecord
    ) -> tuple[str, ...]:
        """Supply every old and new index key to the cluster-safe Lua mutation."""

        application_id, user_id = record.application_id, record.user_id
        return (
            self._a2a_task_key(application_id, user_id, record.task_id),
            self._a2a_task_index(application_id, user_id),
            self._a2a_task_index(
                application_id, user_id, context_id=record.context_id
            ),
            self._a2a_task_index(
                application_id, user_id, status=record.status
            ),
            self._a2a_task_index(
                application_id,
                user_id,
                context_id=record.context_id,
                status=record.status,
            ),
            self._a2a_task_index(
                application_id, user_id, context_id=old.context_id
            ),
            self._a2a_task_index(application_id, user_id, status=old.status),
            self._a2a_task_index(
                application_id,
                user_id,
                context_id=old.context_id,
                status=old.status,
            ),
        )

class _RedisLease:
    def __init__(
        self,
        store: RedisStore,
        record: SessionRecord,
        lock_key: str,
        token: str,
    ) -> None:
        self._store = store
        self._record = record
        self._lock_key = lock_key
        self._token = token

    @property
    def record(self) -> SessionRecord:
        return self._record

    async def patch_state(self, delta: Mapping[str, Any]) -> SessionRecord:
        return await self.replace_state(
            {**dict(self._record.state), **json_value(delta)}
        )

    async def replace_state(self, state: Mapping[str, Any]) -> SessionRecord:
        """Replace leased state only if the execution still owns the token."""

        updated = replace(self._record, state=json_value(state))
        return await self._replace_record(updated)

    async def replace_application_data(
        self, data: Mapping[str, Any]
    ) -> SessionRecord:
        """Replace app data without mixing it into native framework state."""

        updated = replace(self._record, application_data=json_value(data))
        return await self._replace_record(updated)

    async def _replace_record(self, updated: SessionRecord) -> SessionRecord:
        """Use one token-checked write path for both protected session lanes."""

        updated = replace(updated, updated_at=_timestamp())
        try:
            raw = await self._store._eval(
                scripts.LEASE_REPLACE,
                (
                    self._store._session_key(
                        self._record.user_id, self._record.id
                    ),
                    self._lock_key,
                    self._store._user_key(self._record.user_id),
                ),
                (self._token, _session_dump(updated), self._store._session_ttl),
            )
        except Exception:
            _audit("session.lease_update", "agent", "failed", "redis")
            raise
        if raw is None:
            _audit("session.lease_update", "agent", "failed", "redis")
            raise SessionConflictError("session execution lease was lost")
        self._record = _session_load(raw)
        _audit("session.lease_update", "agent", "committed", "redis")
        return self._record


def _create_client(url: str, options: Mapping[str, Any]) -> Any:
    """Import redis-py only when this backend is selected and create its client."""

    try:
        module = importlib.import_module("redis.asyncio")
    except ModuleNotFoundError as exc:
        raise RuntimeError(
            "RedisStore requires the 'redis' package; install harnest[redis]"
        ) from exc
    return module.Redis.from_url(url, **dict(options))


def _session_dump(value: SessionRecord) -> str:
    return _json_dump(
        {
            "id": value.id,
            "user_id": value.user_id,
            "state": value.state,
            "application_data": value.application_data,
            "created_at": value.created_at,
            "updated_at": value.updated_at,
        }
    )


def _session_load(value: Any) -> SessionRecord:
    data = _json_load(value)
    # Records written before the protected lane was introduced remain readable.
    data.setdefault("application_data", {})
    return SessionRecord(**data)


def _a2a_task_dump(value: A2ATaskRecord) -> str:
    """Encode the exact protobuf bytes while keeping projections queryable."""

    data = asdict(value)
    data["payload"] = base64.b64encode(value.payload).decode("ascii")
    return _json_dump(data)


def _a2a_task_load(value: Any) -> A2ATaskRecord:
    """Reject corrupt protobuf encoding before returning durable task state."""

    data = _json_load(value)
    data["payload"] = base64.b64decode(data["payload"], validate=True)
    return A2ATaskRecord(**data)


def _a2a_score(value: str | None) -> int:
    """Project UTC timestamps to Redis' microsecond sorted-set score."""

    if value is None:
        return _A2A_MISSING_TIMESTAMP_SCORE
    parsed = datetime.fromisoformat(value.replace("Z", "+00:00"))
    return int(parsed.astimezone(timezone.utc).timestamp() * 1_000_000)


def _a2a_minimum_score(value: str | None) -> int | str:
    """Translate the inclusive timestamp filter to a Redis score bound."""

    return "-inf" if value is None else _a2a_score(value)


async def _redis_a2a_cursor_offset(
    client: Any,
    index: str,
    cursor_task_id: str | None,
    minimum: int | str,
) -> int:
    """Resolve an inclusive cursor rank and validate its timestamp filter."""

    if cursor_task_id is None:
        return 0
    rank = await client.zrevrank(index, cursor_task_id)
    score = await client.zscore(index, cursor_task_id)
    below_minimum = minimum != "-inf" and score is not None and score < minimum
    if rank is None or score is None or below_minimum:
        raise A2ATaskCursorError("A2A task cursor is not valid for this list")
    return int(rank)


def _json_dump(value: Any) -> str:
    return json.dumps(json_value(value), separators=(",", ":"), sort_keys=True)


def _json_load(value: Any) -> Any:
    if isinstance(value, bytes):
        value = value.decode("utf-8")
    if isinstance(value, str):
        return json.loads(value)
    return value


def _text(value: Any) -> str:
    return value.decode("utf-8") if isinstance(value, bytes) else str(value)


def _digest(*values: str) -> str:
    """Keep raw tenant and execution identifiers out of Redis key names."""

    encoded = "\0".join(values).encode("utf-8")
    return hashlib.sha256(encoded).hexdigest()


def _timestamp() -> str:
    return datetime.now(timezone.utc).isoformat()


def _require_text(value: Any, name: str) -> None:
    if not isinstance(value, str) or not value.strip():
        raise ValueError(f"{name} must be a non-empty string")


def _require_positive(value: int, name: str) -> None:
    if value < 1:
        raise ValueError(f"{name} must be positive")


def _require_optional_positive(value: int | None, name: str) -> None:
    if value is not None:
        _require_positive(value, name)


def _require_limit(limit: int) -> None:
    if limit < 1:
        raise ValueError("checkpoint list limit must be positive")


def _audit(operation: str, trigger: str, outcome: str, backend: str) -> None:
    """Emit a payload-free signal for each attempted durable mutation."""

    # Redis keys and stored values may encode tenant or customer information.
    _AUDIT.info(
        operation,
        operation=operation,
        trigger=trigger,
        outcome=outcome,
        backend=backend,
    )


__all__ = ["RedisStore"]

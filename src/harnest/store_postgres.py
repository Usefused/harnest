"""PostgreSQL-backed Harnest session, checkpoint, and continuation storage."""

from __future__ import annotations

import asyncio
from collections.abc import AsyncIterator, Callable, Collection, Mapping, Sequence
from contextlib import asynccontextmanager
from datetime import datetime, timezone
import hashlib
import importlib
import json
import time
from typing import Any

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
from .durability_store_postgres import PostgresDurabilityStore
from .logging import get_logger
from .runtime_contract import SessionConflictError, SessionRecord
from .session import (
    SessionLease,
    _LeaseOwner,
    _SessionActivity,
    _filter_protected_state,
    _pack_application_data,
    _parse_epoch,
    _require_bool,
    _require_list_options,
    _require_positive_int,
    _resolve_ttl_seconds,
    _split_application_data,
    _validate_protected_state_config,
    _validate_reap_interval_seconds,
    _validate_server_state,
    _validate_ttl_seconds,
    _validate_update_options,
)
from .store_postgres_schema import SCHEMA_LOCK, SCHEMA_SQL, SCHEMA_VERSION


_AUDIT = get_logger("store.audit")
# LISTEN is database-wide. Separate schemas and recreated sessions must not
# share a channel, and no tenant identifiers should appear in notifications.
_DELETE_CHANNEL = """
'harnest_delete_' || md5(tableoid::text || ':' || extract(epoch FROM created_at)::text || ':' || $3::text)
"""
_A2A_FILTER = """
application_id=$1 AND user_id=$2
AND ($3::text IS NULL OR context_id=$3)
AND ($4::smallint IS NULL OR status=$4)
AND ($5::timestamptz IS NULL OR status_timestamp >= $5)
"""
_A2A_COUNT_QUERY = f"SELECT count(*) FROM harnest_a2a_tasks WHERE {_A2A_FILTER}"
_A2A_CURSOR_QUERY = f"""
SELECT status_timestamp FROM harnest_a2a_tasks
WHERE {_A2A_FILTER} AND task_id=$6
"""
_A2A_LIST_QUERY = f"""
SELECT * FROM harnest_a2a_tasks
WHERE {_A2A_FILTER}
AND (
    $7::text IS NULL
    OR (
        $6::timestamptz IS NOT NULL
        AND (
            status_timestamp < $6
            OR status_timestamp IS NULL
            OR (status_timestamp=$6 AND task_id <= $7)
        )
    )
    OR (
        $6::timestamptz IS NULL
        AND status_timestamp IS NULL
        AND task_id <= $7
    )
)
ORDER BY status_timestamp DESC NULLS LAST, task_id DESC
LIMIT $8
"""


class PostgresStore(_SessionActivity, HarnestStore, DurabilityDelegate):
    """Durable combined store using asyncpg and one Harnest-owned schema.

    The driver is imported lazily by :meth:`start`, keeping module discovery
    independent from database connectivity.
    """

    def __init__(
        self,
        dsn: str,
        *,
        pool_options: Mapping[str, Any] | None = None,
        lease_pool_options: Mapping[str, Any] | None = None,
        setup_schema: bool = True,
        default_ttl_seconds: float | None = None,
        reap_interval_seconds: float | None = None,
        protected_state_keys: Collection[str] = (),
        protected_state_prefixes: Collection[str] = (),
        clock: Callable[[], float] = time.time,
        _pool: Any = None,
        _lease_pool: Any = None,
    ) -> None:
        """Configure schema ownership, idle TTL defaults, protected keys, and lease pools."""

        super().__init__()
        _require_text(dsn, "dsn")
        self._dsn = dsn
        self._pool_options = dict(pool_options or {})
        self._lease_pool_options = (
            None if lease_pool_options is None else dict(lease_pool_options)
        )
        self._setup_schema = setup_schema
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
        self._pool = _pool
        self._owns_pool = _pool is None
        # Absence preserves the single-pool contract. Supplying options creates
        # a dedicated lane so long model executions cannot starve short DB work.
        self._lease_pool = (
            _pool
            if _lease_pool is None and lease_pool_options is None
            else _lease_pool
        )
        self._owns_lease_pool = (
            _lease_pool is None and lease_pool_options is not None
        )

    def filter_client_state(self, state: Mapping[str, Any]) -> dict[str, Any]:
        """Strip configured protected keys from untrusted client state writes."""
        return _filter_protected_state(
            state, self._protected_state_keys, self._protected_state_prefixes
        )

    async def start(self) -> None:
        """Open the pool and create or validate the Harnest-owned schema."""

        if self._pool is None:
            self._pool = await _create_pool(self._dsn, self._pool_options)
        if self._lease_pool is None:
            self._lease_pool = (
                self._pool
                if self._lease_pool_options is None
                else await _create_pool(self._dsn, self._lease_pool_options)
            )
        if self._setup_schema:
            await self._bootstrap_schema()
        else:
            await self._validate_schema()
        if self._sessions_only():
            return
        # Durable records share the session pool and the same schema policy.
        self._durability_records = PostgresDurabilityStore(
            self._dsn, setup_schema=self._setup_schema, _pool=self._pool
        )
        await self._durability_records.start()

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
        """Create one tenant-scoped session, reclaiming expired conflicts cleanly."""

        _require_text(session_id, "session_id")
        _require_text(user_id, "user_id")
        _require_bool(hidden, "hidden")
        effective_ttl = _resolve_ttl_seconds(ttl_seconds, self._default_ttl_seconds)
        packed_app = _pack_application_data({}, server_state)
        filtered_state = self.filter_client_state(state)
        try:
            row = await self._insert_session_row(
                user_id=user_id,
                session_id=session_id,
                state=filtered_state,
                application_data=packed_app,
                ttl_seconds=effective_ttl,
                hidden=hidden,
            )
            # Reclaim an expired inactive conflict once before reporting a conflict error.
            if row is None and await self._reclaim_expired_session(
                user_id=user_id, session_id=session_id
            ):
                row = await self._insert_session_row(
                    user_id=user_id,
                    session_id=session_id,
                    state=filtered_state,
                    application_data=packed_app,
                    ttl_seconds=effective_ttl,
                    hidden=hidden,
                )
        except Exception:
            _audit("session.create", "user", "failed", "postgres")
            raise
        if row is None:
            _audit("session.create", "user", "failed", "postgres")
            raise SessionConflictError("session already exists")
        _audit("session.create", "user", "committed", "postgres")
        return _session_from_row(row)

    async def _insert_session_row(
        self,
        *,
        user_id: str,
        session_id: str,
        state: Mapping[str, Any],
        application_data: Mapping[str, Any],
        ttl_seconds: float | None,
        hidden: bool,
    ) -> Mapping[str, Any] | None:
        """Attempt one conflict-safe SQL session insert with server-computed expiry."""

        query = """
        INSERT INTO harnest_sessions(
            user_id, session_id, state, application_data,
            ttl_seconds, expires_at, hidden
        )
        VALUES (
            $1, $2, $3::jsonb, $4::jsonb,
            $5::double precision,
            CASE
                WHEN $5::double precision IS NULL THEN NULL
                ELSE now() + ($5::double precision * interval '1 second')
            END,
            $6::boolean
        )
        ON CONFLICT DO NOTHING
        RETURNING *
        """
        async with self._connection() as connection:
            return await connection.fetchrow(
                query,
                user_id,
                session_id,
                _json_dump(state),
                _json_dump(application_data),
                ttl_seconds,
                hidden,
            )

    async def get(
        self, *, session_id: str, user_id: str
    ) -> SessionRecord | None:
        """Read one tenant-scoped session, reclaiming expired entries and refreshing TTL."""

        async with self._connection() as connection:
            row = await connection.fetchrow(
                """
                SELECT *, (expires_at IS NOT NULL AND expires_at <= now()) AS is_expired
                FROM harnest_sessions
                WHERE user_id=$1 AND session_id=$2
                """,
                user_id,
                session_id,
            )
            if row is None:
                return None
            # Reclaim expired idle rows instead of returning stale sessions.
            if _is_row_expired(row, self._clock()) and not self.session_active(
                user_id=user_id, session_id=session_id
            ):
                await self._reclaim_expired_session(
                    user_id=user_id, session_id=session_id
                )
                return None
            # Refresh sliding idle TTL in PostgreSQL only for expiring sessions.
            if row.get("ttl_seconds") is not None:
                row = await connection.fetchrow(
                    """
                    UPDATE harnest_sessions
                    SET expires_at=now() + (ttl_seconds * interval '1 second')
                    WHERE user_id=$1 AND session_id=$2
                    RETURNING *
                    """,
                    user_id,
                    session_id,
                )
        return None if row is None else _session_from_row(row)

    async def list(
        self,
        *,
        user_id: str,
        after: str | None = None,
        limit: int | None = None,
        include_hidden: bool = False,
    ) -> Sequence[SessionRecord]:
        """Apply tenant, expiry, visibility, and keyset pagination directly in PostgreSQL."""

        _require_text(user_id, "user_id")
        _require_list_options(after, limit)
        _require_bool(include_hidden, "include_hidden")
        async with self._connection() as connection:
            rows = await connection.fetch(
                """
                SELECT * FROM harnest_sessions
                WHERE user_id=$1
                  AND (expires_at IS NULL OR expires_at > now())
                  AND ($4::boolean OR NOT hidden)
                  AND ($2::text IS NULL OR session_id > $2)
                ORDER BY session_id
                LIMIT $3
                """,
                user_id,
                after,
                limit,
                include_hidden,
            )
        return tuple(_session_from_row(row) for row in rows)

    async def put_a2a_task(self, record: A2ATaskRecord) -> A2ATaskRecord:
        """Upsert an owner-scoped protobuf snapshot with immutable context."""

        query = """
        INSERT INTO harnest_a2a_tasks(
            application_id, user_id, task_id, context_id, status,
            status_timestamp, payload, created_at, updated_at
        ) VALUES ($1,$2,$3,$4,$5,$6::timestamptz,$7,$8::timestamptz,now())
        ON CONFLICT (application_id, user_id, task_id) DO UPDATE SET
            status=EXCLUDED.status,
            status_timestamp=EXCLUDED.status_timestamp,
            payload=EXCLUDED.payload,
            updated_at=now()
        WHERE harnest_a2a_tasks.context_id=EXCLUDED.context_id
        RETURNING *
        """
        arguments = _a2a_task_values(record)
        try:
            async with self._connection() as connection:
                row = await connection.fetchrow(query, *arguments)
        except Exception:
            _audit("a2a.task_saved", "agent", "failed", "postgres")
            raise
        if row is None:
            _audit("a2a.task_saved", "agent", "failed", "postgres")
            raise A2ATaskConflictError(
                "A2A task context cannot change after creation"
            )
        _audit("a2a.task_saved", "agent", "committed", "postgres")
        return _a2a_task_from_row(row)

    async def get_a2a_task(
        self, *, application_id: str, user_id: str, task_id: str
    ) -> A2ATaskRecord | None:
        """Read one A2A task using its complete application and owner scope."""

        _require_fields(application_id, user_id, task_id)
        async with self._connection() as connection:
            row = await connection.fetchrow(
                """
                SELECT * FROM harnest_a2a_tasks
                WHERE application_id=$1 AND user_id=$2 AND task_id=$3
                """,
                application_id,
                user_id,
                task_id,
            )
        return None if row is None else _a2a_task_from_row(row)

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
        """Apply A2A filters, ordering, and keyset pagination in PostgreSQL."""

        _require_a2a_list_options(
            application_id,
            user_id,
            context_id,
            status,
            status_timestamp_after,
            cursor_task_id,
            limit,
        )
        arguments = _a2a_list_values(
            application_id,
            user_id,
            context_id,
            status,
            status_timestamp_after,
        )
        async with self._connection() as connection:
            cursor_timestamp = await _postgres_a2a_cursor(
                connection, arguments, cursor_task_id
            )
            total = await connection.fetchval(_A2A_COUNT_QUERY, *arguments)
            rows = await connection.fetch(
                _A2A_LIST_QUERY,
                *arguments,
                cursor_timestamp,
                cursor_task_id,
                limit,
            )
        return A2ATaskPage(
            tuple(_a2a_task_from_row(row) for row in rows), int(total)
        )

    async def delete_a2a_task(
        self, *, application_id: str, user_id: str, task_id: str
    ) -> bool:
        """Delete one exact A2A owner record without revealing foreign tasks."""

        _require_fields(application_id, user_id, task_id)
        try:
            async with self._connection() as connection:
                row = await connection.fetchrow(
                    """
                    DELETE FROM harnest_a2a_tasks
                    WHERE application_id=$1 AND user_id=$2 AND task_id=$3
                    RETURNING task_id
                    """,
                    application_id,
                    user_id,
                    task_id,
                )
        except Exception:
            _audit("a2a.task_deleted", "user", "failed", "postgres")
            raise
        if row is not None:
            _audit("a2a.task_deleted", "user", "committed", "postgres")
        return row is not None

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
        """Atomically merge state, server_state, TTL, and visibility updates in PostgreSQL."""

        validated_ttl, validated_server = _validate_update_options(
            ttl_seconds=ttl_seconds,
            hidden=hidden,
            server_state_delta=server_state_delta,
        )
        filtered_delta = self.filter_client_state(state_delta)
        query = """
        UPDATE harnest_sessions
        SET state=state || $3::jsonb,
            application_data=CASE
                WHEN $4::jsonb IS NULL THEN application_data
                ELSE jsonb_set(
                    application_data,
                    '{_harnest_server_state}',
                    COALESCE(application_data->'_harnest_server_state', '{}'::jsonb) || $4::jsonb,
                    true
                )
            END,
            ttl_seconds=COALESCE($5::double precision, ttl_seconds),
            expires_at=CASE
                WHEN COALESCE($5::double precision, ttl_seconds) IS NULL THEN NULL
                ELSE now() + (COALESCE($5::double precision, ttl_seconds) * interval '1 second')
            END,
            hidden=COALESCE($6::boolean, hidden),
            updated_at=now()
        WHERE user_id=$1 AND session_id=$2
          AND (expires_at IS NULL OR expires_at > now())
        RETURNING *
        """
        server_json = None if validated_server is None else _json_dump(validated_server)
        try:
            async with self._locked_session_connection(
                user_id, session_id
            ) as connection:
                row = await connection.fetchrow(
                    query,
                    user_id,
                    session_id,
                    _json_dump(filtered_delta),
                    server_json,
                    validated_ttl,
                    hidden,
                )
                # Reclaim an expired row when the active-row UPDATE matched nothing.
                if row is None:
                    await self._purge_if_expired_locked(connection, user_id, session_id)
        except Exception:
            _audit("session.update", "agent", "failed", "postgres")
            raise
        if row is not None:
            _audit("session.update", "agent", "committed", "postgres")
            return _session_from_row(row)
        return None

    async def reap_expired(self, *, limit: int = 500) -> int:
        """Reap up to limit expired inactive sessions without preempting active leases."""

        bounded = _require_positive_int(limit, "limit")
        async with self._connection() as connection:
            rows = await connection.fetch(
                """
                SELECT user_id, session_id
                FROM harnest_sessions
                WHERE expires_at IS NOT NULL AND expires_at <= now()
                ORDER BY expires_at ASC
                LIMIT $1
                """,
                bounded,
            )
        reaped = 0
        for row in rows:
            user_id, session_id = row["user_id"], row["session_id"]
            # Skip locally active leases before taking a database connection.
            if self.session_active(user_id=user_id, session_id=session_id):
                continue
            if await self._reclaim_expired_session(
                user_id=user_id, session_id=session_id
            ):
                reaped += 1
        return reaped

    async def _reclaim_expired_session(
        self, *, user_id: str, session_id: str
    ) -> bool:
        """Delete one expired row only when its advisory lock is immediately free."""

        # Never preempt an active local execution lease.
        if self.session_active(user_id=user_id, session_id=session_id):
            return False
        key = _lock_key(user_id, session_id)
        async with self._lease_connection() as connection:
            # Non-blocking try-lock skips sessions leased by another replica.
            locked = await connection.fetchval("SELECT pg_try_advisory_lock($1)", key)
            if not locked:
                return False
            try:
                deleted = await self._purge_if_expired_locked(
                    connection, user_id, session_id
                )
            finally:
                await connection.execute("SELECT pg_advisory_unlock($1)", key)
        if deleted:
            _audit("session.delete", "agent", "committed", "postgres")
        return deleted

    async def _purge_if_expired_locked(
        self, connection: Any, user_id: str, session_id: str
    ) -> bool:
        """Re-check expiry under the advisory lock before purging history and deleting."""

        row = await connection.fetchrow(
            """
            SELECT expires_at, (expires_at IS NOT NULL AND expires_at <= now()) AS is_expired
            FROM harnest_sessions
            WHERE user_id=$1 AND session_id=$2
            """,
            user_id,
            session_id,
        )
        # Leave missing or freshly refreshed sessions untouched.
        if row is None or not _is_row_expired(row, self._clock()):
            return False
        return await self._purge_and_delete_locked(connection, user_id, session_id)

    async def _purge_and_delete_locked(
        self, connection: Any, user_id: str, session_id: str
    ) -> bool:
        """Purge linked durability/A2A history and delete the session under its lock."""

        from ._session_cleanup import purge_history

        await self._purge_linked_history(user_id, session_id)
        # Reuse the advisory-lock connection even for a one-slot pool.
        durable = getattr(self, "_durability_records", None)
        if durable is not None:
            with durable._borrow(connection):
                await purge_history(self, user_id, session_id)
        await connection.execute(
            "DELETE FROM harnest_a2a_tasks WHERE user_id=$1 AND context_id=$2",
            user_id,
            session_id,
        )
        row = await connection.fetchrow(
            """
            DELETE FROM harnest_sessions
            WHERE user_id=$1 AND session_id=$2 RETURNING session_id
            """,
            user_id,
            session_id,
        )
        return row is not None

    async def _delete_session(self, *, session_id: str, user_id: str) -> bool:
        """Ask any remote owner to release execution before purging the locked session."""

        try:
            async with self._locked_session_connection(
                user_id, session_id, deleting=True
            ) as connection:
                deleted = await self._purge_and_delete_locked(
                    connection, user_id, session_id
                )
        except Exception:
            _audit("session.delete", "user", "failed", "postgres")
            raise
        if not deleted:
            return False
        _audit("session.delete", "user", "committed", "postgres")
        return True

    @asynccontextmanager
    async def _acquire_session(self, owner: _LeaseOwner) -> AsyncIterator[SessionLease]:
        """Listen for deletion on the locked connection and refresh sliding TTL on exit."""
        user_id, session_id = owner.user_id, owner.session_id
        async with self._locked_session_connection(user_id, session_id) as connection:
            row = await connection.fetchrow(
                f"""
                SELECT *,
                       (expires_at IS NOT NULL AND expires_at <= now()) AS is_expired,
                       {_DELETE_CHANNEL} AS delete_channel
                FROM harnest_sessions
                WHERE user_id=$1 AND session_id=$2
                """,
                user_id,
                session_id,
                str(_lock_key(user_id, session_id)),
            )
            if row is None:
                raise KeyError("session not found")
            # Reclaim expired rows instead of leasing stale sessions.
            if _is_row_expired(row, self._clock()):
                await self._purge_and_delete_locked(connection, user_id, session_id)
                raise KeyError("session not found")
            channel = row["delete_channel"]
            has_ttl = row.get("ttl_seconds") is not None
            listening = True

            def requested(*_: Any) -> None:
                """Ignore notifications queued before the listener was detached."""
                if listening:
                    owner.revoke()

            await connection.add_listener(channel, requested)
            try:
                yield _PostgresLease(connection, _session_from_row(row))
            finally:
                listening = False
                await connection.remove_listener(channel, requested)
                # Refresh sliding idle TTL on lease release for expiring sessions.
                if has_ttl:
                    await connection.execute(
                        """
                        UPDATE harnest_sessions
                        SET expires_at=now() + (ttl_seconds * interval '1 second')
                        WHERE user_id=$1 AND session_id=$2 AND ttl_seconds IS NOT NULL
                        """,
                        user_id,
                        session_id,
                    )

    async def close(self) -> None:
        """Close only pools created and owned by this store."""

        records = getattr(self, "_durability_records", None)
        if records is not None:
            await records.close()
        lease_pool, self._lease_pool = self._lease_pool, None
        pool, self._pool = self._pool, None
        try:
            if (
                lease_pool is not None
                and lease_pool is not pool
                and self._owns_lease_pool
            ):
                await lease_pool.close()
        finally:
            if pool is not None and self._owns_pool:
                await pool.close()

    async def _bootstrap_schema(self) -> None:
        """Serialize automatic schema bootstrap across concurrent replicas."""

        async with self._connection() as connection:
            async with connection.transaction():
                # One transaction-scoped lock prevents replicas racing schema
                # bootstrap while still releasing automatically on failure.
                await connection.execute(
                    "SELECT pg_advisory_xact_lock($1)", SCHEMA_LOCK
                )
                await connection.execute(SCHEMA_SQL)
                await _validate_postgres_version(connection)

    async def _validate_schema(self) -> None:
        """Validate pre-provisioned schema when automatic setup is disabled."""

        async with self._connection() as connection:
            await _validate_postgres_version(connection)

    @asynccontextmanager
    async def _connection(self) -> AsyncIterator[Any]:
        """Centralize the started-store guard for every database operation."""

        if self._pool is None:
            raise RuntimeError("PostgresStore.start() must be called first")
        async with self._pool.acquire() as connection:
            yield connection

    @asynccontextmanager
    async def _lease_connection(self) -> AsyncIterator[Any]:
        """Acquire the lane reserved for long-lived session execution leases."""

        if self._lease_pool is None:
            raise RuntimeError("PostgresStore.start() must be called first")
        async with self._lease_pool.acquire() as connection:
            yield connection

    @asynccontextmanager
    async def _locked_session_connection(
        self, user_id: str, session_id: str, *, deleting: bool = False
    ) -> AsyncIterator[Any]:
        """Only deletion can preempt a lease. Updates and runs still wait their turn."""

        key = _lock_key(user_id, session_id)
        async with self._lease_connection() as connection:
            # A dedicated connection keeps the advisory lock scoped to exactly
            # one invocation without holding a transaction open around a model.
            if deleting:
                await _lock_for_delete(connection, key, user_id, session_id)
            else:
                await connection.execute("SELECT pg_advisory_lock($1)", key)
            try:
                yield connection
            finally:
                await connection.execute("SELECT pg_advisory_unlock($1)", key)


async def _lock_for_delete(connection: Any, key: int, user: str, session: str) -> None:
    """Retry the notification if deletion races LISTEN startup or a queued lease."""
    loop = asyncio.get_running_loop()
    deadline = loop.time() + 30
    while not await connection.fetchval("SELECT pg_try_advisory_lock($1)", key):
        if loop.time() >= deadline:
            raise SessionConflictError("session execution lease is busy")
        # NOTIFY is delivered at commit. Never block on the lock in the same
        # statement or transaction, and never take the lock away from its owner.
        await connection.execute(
            f"SELECT pg_notify({_DELETE_CHANNEL}, '') FROM harnest_sessions "
            "WHERE user_id=$1 AND session_id=$2",
            user, session, str(key),
        )
        await asyncio.sleep(0.05)


class _PostgresLease:
    def __init__(self, connection: Any, record: SessionRecord) -> None:
        self._connection = connection
        self._record = record
        # ADK event persistence and application session data can commit from
        # sibling tasks. asyncpg permits only one in-flight command per connection.
        self._operation_lock = asyncio.Lock()

    @property
    def record(self) -> SessionRecord:
        return self._record

    async def patch_state(self, delta: Mapping[str, Any]) -> SessionRecord:
        normalized = json_value(delta)
        async with self._operation_lock:
            # Derive under the same gate as the write so concurrent patches do
            # not calculate replacements from the same stale record.
            state = {**dict(self._record.state), **normalized}
            return await self._replace_lane_locked("state", state)

    async def replace_state(self, state: Mapping[str, Any]) -> SessionRecord:
        """Replace leased state on the already locked connection."""

        return await self._replace_lane("state", state)

    async def replace_application_data(
        self, data: Mapping[str, Any]
    ) -> SessionRecord:
        """Commit public app data independently while preserving server_state."""

        async with self._operation_lock:
            packed = _pack_application_data(data, self._record.server_state)
            return await self._replace_lane_locked("application_data", packed)

    async def patch_server_state(self, delta: Mapping[str, Any]) -> SessionRecord:
        """Merge trusted server_state keys without modifying public application data."""

        normalized = _validate_server_state(delta, name="server_state_delta")
        async with self._operation_lock:
            merged = {**dict(self._record.server_state), **normalized}
            packed = _pack_application_data(self._record.application_data, merged)
            return await self._replace_lane_locked("application_data", packed)

    async def replace_server_state(
        self, server_state: Mapping[str, Any]
    ) -> SessionRecord:
        """Replace trusted server_state while preserving public application data."""

        normalized = _validate_server_state(server_state, name="server_state")
        async with self._operation_lock:
            packed = _pack_application_data(self._record.application_data, normalized)
            return await self._replace_lane_locked("application_data", packed)

    async def _replace_lane(
        self, column: str, value: Mapping[str, Any]
    ) -> SessionRecord:
        """Serialize one replacement on the lease-owned asyncpg connection."""

        async with self._operation_lock:
            return await self._replace_lane_locked(column, value)

    async def _replace_lane_locked(
        self, column: str, value: Mapping[str, Any]
    ) -> SessionRecord:
        """Write one lane while the caller owns the per-connection gate."""

        # Column selection is internal and closed over known literals; values
        # remain query parameters so application data cannot affect SQL shape.
        if column not in {"state", "application_data"}:
            raise ValueError("unknown session data lane")
        query = f"""
        UPDATE harnest_sessions SET {column}=$3::jsonb,
            updated_at=now(),
            expires_at=CASE
                WHEN ttl_seconds IS NOT NULL
                THEN now() + (ttl_seconds * interval '1 second')
                ELSE expires_at
            END
        WHERE user_id=$1 AND session_id=$2 RETURNING *
        """
        try:
            row = await self._connection.fetchrow(
                query,
                self._record.user_id,
                self._record.id,
                _json_dump(value),
            )
        except Exception:
            _audit("session.lease_update", "agent", "failed", "postgres")
            raise
        if row is None:
            _audit("session.lease_update", "agent", "failed", "postgres")
            raise KeyError("session not found")
        self._record = _session_from_row(row)
        _audit("session.lease_update", "agent", "committed", "postgres")
        return self._record


async def _create_pool(dsn: str, options: Mapping[str, Any]) -> Any:
    """Import asyncpg only when this backend is selected and create its pool."""

    try:
        asyncpg = importlib.import_module("asyncpg")
    except ModuleNotFoundError as exc:
        raise RuntimeError(
            "PostgresStore requires the 'asyncpg' package; install harnest[postgres]"
        ) from exc
    return await asyncpg.create_pool(dsn=dsn, **dict(options))


async def _validate_postgres_version(connection: Any) -> None:
    """Fail startup before serving when the database schema is incompatible."""

    version = await connection.fetchval(
        """
        SELECT version FROM harnest_schema_migrations WHERE component='store'
        """
    )
    if version != SCHEMA_VERSION:
        raise RuntimeError(
            f"unsupported Harnest store schema {version!r}; expected {SCHEMA_VERSION}"
        )


def _session_from_row(row: Mapping[str, Any]) -> SessionRecord:
    """Build a SessionRecord from one PostgreSQL row with separated server_state."""
    raw_app = _json_load(row.get("application_data", {}))
    application_data, server_state = _split_application_data(raw_app, serialize=False)
    raw_expires = row.get("expires_at")
    return SessionRecord(
        id=row["session_id"],
        user_id=row["user_id"],
        state=_json_load(row["state"]),
        application_data=application_data,
        created_at=_iso(row["created_at"]),
        updated_at=_iso(row["updated_at"]),
        expires_at=None if raw_expires is None else _iso(raw_expires),
        hidden=bool(row.get("hidden", False)),
        server_state=server_state,
    )


def _is_row_expired(row: Mapping[str, Any], now: float) -> bool:
    """Evaluate SQL expiry projection first, falling back to row timestamp vs clock."""
    # Prefer the PostgreSQL now()-evaluated boolean when projected by SQL.
    projected = row.get("is_expired")
    if isinstance(projected, bool):
        return projected
    raw_expires = row.get("expires_at")
    # Non-expiring rows have NULL expires_at.
    if raw_expires is None:
        return False
    # Support both asyncpg datetime objects and ISO strings in test mocks.
    if isinstance(raw_expires, datetime):
        epoch = raw_expires.astimezone(timezone.utc).timestamp()
    else:
        epoch = _parse_epoch(str(raw_expires))
    return epoch is not None and epoch <= now


def _a2a_task_from_row(row: Mapping[str, Any]) -> A2ATaskRecord:
    """Restore an opaque A2A task and its datastore query projections."""

    timestamp = row.get("status_timestamp")
    return A2ATaskRecord(
        application_id=row["application_id"],
        user_id=row["user_id"],
        task_id=row["task_id"],
        context_id=row["context_id"],
        status=int(row["status"]),
        status_timestamp=None if timestamp is None else _iso(timestamp),
        payload=bytes(row["payload"]),
        created_at=_iso(row["created_at"]),
        updated_at=_iso(row["updated_at"]),
    )


def _a2a_task_values(value: A2ATaskRecord) -> tuple[Any, ...]:
    """Preserve the positional contract for the durable task upsert."""

    return (
        value.application_id,
        value.user_id,
        value.task_id,
        value.context_id,
        value.status,
        _parse_optional_postgres_timestamp(value.status_timestamp),
        value.payload,
        _parse_timestamp(value.created_at),
    )


def _a2a_list_values(
    application_id: str,
    user_id: str,
    context_id: str | None,
    status: int | None,
    status_timestamp_after: str | None,
) -> tuple[Any, ...]:
    """Convert only timestamp data before binding the shared list predicates."""

    return (
        application_id,
        user_id,
        context_id,
        status,
        _parse_optional_postgres_timestamp(status_timestamp_after),
    )


async def _postgres_a2a_cursor(
    connection: Any,
    arguments: tuple[Any, ...],
    cursor_task_id: str | None,
) -> datetime | None:
    """Resolve and validate an inclusive cursor within the selected task set."""

    if cursor_task_id is None:
        return None
    row = await connection.fetchrow(
        _A2A_CURSOR_QUERY, *arguments, cursor_task_id
    )
    if row is None:
        raise A2ATaskCursorError("A2A task cursor is not valid for this list")
    return row["status_timestamp"]


def _json_dump(value: Any) -> str:
    return json.dumps(json_value(value), separators=(",", ":"), sort_keys=True)


def _json_load(value: Any) -> Any:
    if value is None or isinstance(value, (dict, list)):
        return value
    return json.loads(value)


def _iso(value: Any) -> str:
    if isinstance(value, datetime):
        return value.astimezone(timezone.utc).isoformat()
    return str(value)


def _parse_timestamp(value: str) -> datetime:
    """Decode portable ISO timestamps at the asyncpg type boundary."""

    try:
        parsed = datetime.fromisoformat(value.replace("Z", "+00:00"))
    except (TypeError, ValueError) as exc:
        raise ValueError("checkpoint created_at must be an ISO timestamp") from exc
    if parsed.tzinfo is None:
        raise ValueError("checkpoint created_at must include a timezone")
    return parsed


def _parse_optional_postgres_timestamp(value: str | None) -> datetime | None:
    """Keep nullable A2A status timestamps distinct from creation timestamps."""

    return None if value is None else _parse_timestamp(value)


def _lock_key(user_id: str, session_id: str) -> int:
    """Derive a stable signed key without exposing tenant identity to PostgreSQL."""

    digest = hashlib.sha256(f"{user_id}\0{session_id}".encode()).digest()[:8]
    return int.from_bytes(digest, "big", signed=True)


def _require_text(value: Any, name: str) -> None:
    if not isinstance(value, str) or not value.strip():
        raise ValueError(f"{name} must be a non-empty string")


def _require_limit(limit: int) -> None:
    if limit < 1:
        raise ValueError("checkpoint list limit must be positive")


def _audit(operation: str, trigger: str, outcome: str, backend: str) -> None:
    """Emit a payload-free signal for each attempted durable mutation."""

    # User IDs, session IDs, checkpoint bytes, and state remain out of telemetry.
    _AUDIT.info(
        operation,
        operation=operation,
        trigger=trigger,
        outcome=outcome,
        backend=backend,
    )


__all__ = ["PostgresStore"]

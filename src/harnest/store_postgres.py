"""PostgreSQL-backed Harnest session, checkpoint, and continuation storage."""

from __future__ import annotations

import asyncio
from collections.abc import AsyncIterator, Mapping, Sequence
from contextlib import asynccontextmanager
from datetime import datetime, timezone
import hashlib
import importlib
import json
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
from .session import SessionLease, _LeaseOwner, _SessionActivity, _require_list_options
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
        _pool: Any = None,
        _lease_pool: Any = None,
    ) -> None:
        """Configure schema ownership and optional session-lease isolation."""

        super().__init__()
        _require_text(dsn, "dsn")
        self._dsn = dsn
        self._pool_options = dict(pool_options or {})
        self._lease_pool_options = (
            None if lease_pool_options is None else dict(lease_pool_options)
        )
        self._setup_schema = setup_schema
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
        self, *, session_id: str, user_id: str, state: Mapping[str, Any]
    ) -> SessionRecord:
        """Create one tenant-scoped session without overwriting conflicts."""

        _require_text(session_id, "session_id")
        _require_text(user_id, "user_id")
        query = """
        INSERT INTO harnest_sessions(user_id, session_id, state)
        VALUES ($1, $2, $3::jsonb)
        ON CONFLICT DO NOTHING
        RETURNING *
        """
        try:
            async with self._connection() as connection:
                row = await connection.fetchrow(
                    query, user_id, session_id, _json_dump(state)
                )
        except Exception:
            _audit("session.create", "user", "failed", "postgres")
            raise
        if row is None:
            _audit("session.create", "user", "failed", "postgres")
            raise SessionConflictError("session already exists")
        _audit("session.create", "user", "committed", "postgres")
        return _session_from_row(row)

    async def get(
        self, *, session_id: str, user_id: str
    ) -> SessionRecord | None:
        """Read one tenant-scoped session from PostgreSQL."""

        async with self._connection() as connection:
            row = await connection.fetchrow(
                "SELECT * FROM harnest_sessions WHERE user_id=$1 AND session_id=$2",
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
    ) -> Sequence[SessionRecord]:
        """Apply tenant filtering and optional keyset pagination in PostgreSQL."""

        _require_text(user_id, "user_id")
        _require_list_options(after, limit)
        async with self._connection() as connection:
            rows = await connection.fetch(
                """
                SELECT * FROM harnest_sessions
                WHERE user_id=$1
                  AND ($2::text IS NULL OR session_id > $2)
                ORDER BY session_id
                LIMIT $3
                """,
                user_id,
                after,
                limit,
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
    ) -> SessionRecord | None:
        """Atomically merge a state delta in PostgreSQL."""

        query = """
        UPDATE harnest_sessions
        SET state=state || $3::jsonb, updated_at=now()
        WHERE user_id=$1 AND session_id=$2
        RETURNING *
        """
        try:
            async with self._locked_session_connection(
                user_id, session_id
            ) as connection:
                row = await connection.fetchrow(
                    query, user_id, session_id, _json_dump(state_delta)
                )
        except Exception:
            _audit("session.update", "agent", "failed", "postgres")
            raise
        if row is not None:
            _audit("session.update", "agent", "committed", "postgres")
            return _session_from_row(row)
        return None

    async def _delete_session(self, *, session_id: str, user_id: str) -> bool:
        """Ask any remote owner to release execution before purging the locked session."""

        try:
            async with self._locked_session_connection(
                user_id, session_id, deleting=True
            ) as connection:
                from ._session_cleanup import purge_history

                await self._purge_linked_history(user_id, session_id)

                # Reuse the advisory-lock connection even for a one-slot pool.
                durable = getattr(self, "_durability_records", None)
                if durable is not None:
                    with durable._borrow(connection):
                        await purge_history(self, user_id, session_id)
                await connection.execute(
                    "DELETE FROM harnest_a2a_tasks WHERE user_id=$1 AND context_id=$2",
                    user_id, session_id,
                )
                row = await connection.fetchrow(
                    """
                    DELETE FROM harnest_sessions
                    WHERE user_id=$1 AND session_id=$2 RETURNING session_id
                    """,
                    user_id,
                    session_id,
                )
        except Exception:
            _audit("session.delete", "user", "failed", "postgres")
            raise
        if row is None:
            return False
        _audit("session.delete", "user", "committed", "postgres")
        return True

    @asynccontextmanager
    async def _acquire_session(self, owner: _LeaseOwner) -> AsyncIterator[SessionLease]:
        """Listen for deletion on the same connection that holds the advisory lock."""
        user_id, session_id = owner.user_id, owner.session_id
        async with self._locked_session_connection(user_id, session_id) as connection:
            row = await connection.fetchrow(
                f"""
                SELECT *, {_DELETE_CHANNEL} AS delete_channel FROM harnest_sessions
                WHERE user_id=$1 AND session_id=$2
                """,
                user_id,
                session_id,
                str(_lock_key(user_id, session_id)),
            )
            if row is None:
                raise KeyError("session not found")
            channel = row["delete_channel"]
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
        """Commit app data independently from framework-owned session state."""

        return await self._replace_lane("application_data", data)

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
        UPDATE harnest_sessions SET {column}=$3::jsonb, updated_at=now()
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
    return SessionRecord(
        id=row["session_id"],
        user_id=row["user_id"],
        state=_json_load(row["state"]),
        application_data=_json_load(row.get("application_data", {})),
        created_at=_iso(row["created_at"]),
        updated_at=_iso(row["updated_at"]),
    )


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

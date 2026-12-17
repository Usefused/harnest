"""PostgreSQL durability store: one generic records table shared by every durable feature."""

from __future__ import annotations

from collections.abc import AsyncIterator, Callable, Mapping
from contextlib import asynccontextmanager, contextmanager
from contextvars import ContextVar
from collections.abc import Iterator
import time
from typing import Any

from ._durability_types import Page, Record
from ._durability_validation import (
    decode_json,
    encode_json,
    prefix_upper_bound,
    require_key,
    require_kind,
    require_limit,
    require_list_options,
    require_positive,
    require_put_options,
    require_time,
    require_version,
)


_SCHEMA_LOCK = 489_867_841_435_466_311
_COLUMNS = "kind, key, value, version, due_at, lease_token, lease_expires_at, expires_at"
_LIVE = "(expires_at IS NULL OR expires_at > $%d)"
# Keys use the C collation so range scans and ordering match Python's code
# point order regardless of the database's default locale.
SCHEMA_SQL = """
CREATE TABLE IF NOT EXISTS harnest_durable_records (
    kind text NOT NULL,
    key text COLLATE "C" NOT NULL,
    value text NOT NULL,
    version bigint NOT NULL,
    due_at double precision,
    lease_token text,
    lease_expires_at double precision,
    expires_at double precision,
    PRIMARY KEY (kind, key)
);
CREATE INDEX IF NOT EXISTS harnest_durable_records_due
    ON harnest_durable_records (kind, due_at) WHERE due_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS harnest_durable_records_expiry
    ON harnest_durable_records (expires_at) WHERE expires_at IS NOT NULL;
"""
_UPSERT_SQL = f"""
INSERT INTO harnest_durable_records AS stored ({_COLUMNS})
VALUES ($1, $2, $3, 1, $4, $5, $6, $7)
ON CONFLICT (kind, key) DO UPDATE SET
    value=EXCLUDED.value, version=stored.version + 1, due_at=EXCLUDED.due_at,
    lease_token=EXCLUDED.lease_token, lease_expires_at=EXCLUDED.lease_expires_at,
    expires_at=EXCLUDED.expires_at
WHERE NOT $8::boolean OR NOT (stored.expires_at IS NULL OR stored.expires_at > $9)
RETURNING {_COLUMNS}
"""
_REPLACE_SQL = f"""
UPDATE harnest_durable_records SET
    value=$3, version=version + 1, due_at=$4, lease_token=$5, lease_expires_at=$6, expires_at=$7
WHERE kind=$1 AND key=$2 AND version=$8 AND {_LIVE % 9}
RETURNING {_COLUMNS}
"""
_CLAIM_SQL = f"""
WITH due AS (
    SELECT kind, key FROM harnest_durable_records
    WHERE kind=$1 AND due_at IS NOT NULL AND due_at <= $2 AND {_LIVE % 2}
      AND (lease_expires_at IS NULL OR lease_expires_at <= $2)
    ORDER BY due_at, key
    LIMIT $3
    FOR UPDATE SKIP LOCKED
)
UPDATE harnest_durable_records AS stored SET
    version=stored.version + 1,
    lease_token=replace(gen_random_uuid()::text, '-', ''),
    lease_expires_at=$4
FROM due WHERE stored.kind=due.kind AND stored.key=due.key
RETURNING stored.kind, stored.key, stored.value, stored.version, stored.due_at,
    stored.lease_token, stored.lease_expires_at, stored.expires_at
"""


from ._claim_controls import ControlledClaims


class PostgresDurabilityStore(ControlledClaims):
    """Implement both durability tiers in the ``harnest_durable_records`` table.

    Every operation is a single statement, so atomicity comes from PostgreSQL
    row locking. Claims skip rows another replica is already claiming. Pass
    ``setup_schema=False`` when a migration tool owns the table.
    """

    def __init__(
        self,
        dsn: str,
        *,
        pool_options: Mapping[str, Any] | None = None,
        setup_schema: bool = True,
        clock: Callable[[], float] = time.time,
        _pool: Any = None,
    ) -> None:
        """Keep connection settings without importing asyncpg until ``start``."""

        self._borrowed: ContextVar[Any] = ContextVar("session_connection", default=None)
        self._dsn = dsn
        self._pool_options = dict(pool_options or {})
        self._setup_schema = setup_schema
        self._clock = clock
        self._pool = _pool
        self._owns_pool = _pool is None

    async def start(self) -> None:
        """Open a pool (unless one was shared) and provision or verify the table."""

        if self._pool is None:
            # Imported here so harnest.durability never needs the asyncpg extra.
            from .store_postgres import _create_pool

            self._pool = await _create_pool(self._dsn, self._pool_options)
        async with self._connection() as connection:
            async with connection.transaction():
                if self._setup_schema:
                    await connection.execute("SELECT pg_advisory_xact_lock($1)", _SCHEMA_LOCK)
                    await connection.execute(SCHEMA_SQL)
                else:
                    await connection.fetch(f"SELECT {_COLUMNS} FROM harnest_durable_records LIMIT 0")

    async def close(self) -> None:
        """Close only a pool this instance opened."""

        pool, self._pool = self._pool, None
        if pool is not None and self._owns_pool:
            await pool.close()

    async def get_record(self, kind: str, key: str) -> Record | None:
        """Read one live record."""

        require_kind(kind)
        require_key(key)
        async with self._connection() as connection:
            row = await connection.fetchrow(
                f"SELECT {_COLUMNS} FROM harnest_durable_records WHERE kind=$1 AND key=$2 AND {_LIVE % 3}",
                kind, key, self._clock(),
            )
        return _record(row)

    async def _read_records(self, kind: str, keys: list[str]) -> list[Record]:
        """Fetch a bounded set of live checkpoint payloads in one statement."""

        async with self._connection() as connection:
            rows = await connection.fetch(
                f"SELECT {_COLUMNS} FROM harnest_durable_records WHERE kind=$1 AND key=ANY($2::text[]) AND {_LIVE % 3}",
                kind, keys, self._clock(),
            )
        return [_required(row) for row in rows]

    async def put_record(
        self,
        kind: str,
        key: str,
        value: Any,
        *,
        if_absent: bool = False,
        expected_version: int | None = None,
        due_at: float | None = None,
        expires_at: float | None = None,
        lease_token: str | None = None,
        lease_expires_at: float | None = None,
    ) -> Record | None:
        """Upsert, or replace at one version, in a single statement."""

        require_kind(kind)
        require_key(key)
        require_put_options(
            if_absent=if_absent, expected_version=expected_version, due_at=due_at,
            expires_at=expires_at, lease_token=lease_token, lease_expires_at=lease_expires_at,
        )
        fields = (kind, key, encode_json(value), due_at, lease_token, lease_expires_at, expires_at)
        # A versioned write must never create a missing record, so it is an
        # UPDATE; every other write is an upsert whose conflict branch applies
        # the if_absent condition atomically.
        if expected_version is not None:
            query, arguments = _REPLACE_SQL, (*fields, expected_version, self._clock())
        else:
            query, arguments = _UPSERT_SQL, (*fields, if_absent, self._clock())
        async with self._connection() as connection:
            return _record(await connection.fetchrow(query, *arguments))

    async def delete_record(self, kind: str, key: str, *, expected_version: int | None = None) -> bool:
        """Delete the live record when the optional version matches."""

        require_kind(kind)
        require_key(key)
        require_version(expected_version)
        async with self._connection() as connection:
            status = await connection.execute(
                f"DELETE FROM harnest_durable_records WHERE kind=$1 AND key=$2 AND {_LIVE % 3}"
                " AND ($4::bigint IS NULL OR version=$4)",
                kind, key, self._clock(), expected_version,
            )
        return status.endswith(" 1")

    async def list_records(self, kind: str, prefix: str, *, limit: int, cursor: str | None = None) -> Page:
        """Range-scan the primary key, fetching one extra row to detect more pages."""

        require_list_options(kind, prefix, limit, cursor)
        lower = prefix if cursor is None or cursor < prefix else cursor
        async with self._connection() as connection:
            rows = await connection.fetch(
                f"""
                SELECT {_COLUMNS} FROM harnest_durable_records
                WHERE kind=$1 AND key >= $2 AND ($3::text IS NULL OR key > $3)
                  AND ($4::text IS NULL OR key < $4) AND {_LIVE % 5}
                ORDER BY key LIMIT $6
                """,
                kind, lower, cursor, prefix_upper_bound(prefix), self._clock(), limit + 1,
            )
        records = tuple(_required(row) for row in rows[:limit])
        return Page(records, records[-1].key if len(rows) > limit else None)

    async def claim_due_records(
        self, kind: str, *, now: float, lease_seconds: float, limit: int
    ) -> tuple[Record, ...]:
        """Lease due rows that no other replica is claiming at the same moment."""

        require_kind(kind)
        moment = require_time(now, "now")
        seconds = require_positive(lease_seconds, "lease_seconds")
        require_limit(limit)
        assert moment is not None
        async with self._connection() as connection:
            rows = await connection.fetch(_CLAIM_SQL, kind, moment, limit, moment + seconds)
        # UPDATE ... RETURNING does not preserve the CTE's order.
        records = sorted((_required(row) for row in rows), key=lambda record: (record.due_at, record.key))
        return tuple(records)

    async def renew_record_lease(
        self, kind: str, key: str, *, lease_token: str, now: float, lease_seconds: float
    ) -> Record | None:
        """Extend a lease only for its exact, unexpired token."""

        require_kind(kind)
        require_key(key)
        require_key(lease_token, name="lease_token")
        moment = require_time(now, "now")
        seconds = require_positive(lease_seconds, "lease_seconds")
        assert moment is not None
        async with self._connection() as connection:
            row = await connection.fetchrow(
                f"""
                UPDATE harnest_durable_records SET version=version + 1, lease_expires_at=$1
                WHERE kind=$2 AND key=$3 AND lease_token=$4 AND lease_expires_at > $5 AND {_LIVE % 5}
                RETURNING {_COLUMNS}
                """,
                moment + seconds, kind, key, lease_token, moment,
            )
        return _record(row)

    async def purge_expired_records(self, *, now: float, limit: int) -> int:
        """Delete a bounded batch of expired rows, skipping rows locked elsewhere."""

        moment = require_time(now, "now")
        require_limit(limit)
        async with self._connection() as connection:
            status = await connection.execute(
                """
                DELETE FROM harnest_durable_records WHERE (kind, key) IN (
                    SELECT kind, key FROM harnest_durable_records
                    WHERE expires_at IS NOT NULL AND expires_at <= $1
                    LIMIT $2 FOR UPDATE SKIP LOCKED
                )
                """,
                moment, limit,
            )
        return int(status.rsplit(" ", 1)[-1])

    @contextmanager
    def _borrow(self, connection: Any) -> Iterator[None]:
        """Share a locked session connection for sequential cleanup statements."""
        token = self._borrowed.set(connection)
        try:
            yield
        finally:
            self._borrowed.reset(token)

    @asynccontextmanager
    async def _connection(self) -> AsyncIterator[Any]:
        """Reject use before start, then borrow one pooled connection."""

        if self._pool is None:
            raise RuntimeError("PostgresDurabilityStore.start() must be called first")
        borrowed = self._borrowed.get()
        if borrowed is not None:
            yield borrowed
            return
        async with self._pool.acquire() as connection:
            yield connection


def _record(row: Any) -> Record | None:
    """Turn one row into a detached public record."""

    if row is None:
        return None
    return Record(
        row["kind"], row["key"], decode_json(row["value"]), row["version"],
        due_at=row["due_at"], lease_token=row["lease_token"],
        lease_expires_at=row["lease_expires_at"], expires_at=row["expires_at"],
    )


def _required(row: Any) -> Record:
    """Rows returned by a query are never None."""

    record = _record(row)
    assert record is not None
    return record


__all__ = ["PostgresDurabilityStore"]

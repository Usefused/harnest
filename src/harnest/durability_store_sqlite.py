"""SQLite durability store for local and single-node deployments that must survive restarts."""

from __future__ import annotations

import asyncio
from collections.abc import Callable
from concurrent.futures import ThreadPoolExecutor
import os
import sqlite3
import time
from typing import Any, Literal, TypeVar
import uuid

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


_T = TypeVar("_T")
_SCHEMA_VERSION = 1
_COLUMNS = "kind, key, value, version, due_at, lease_token, lease_expires_at, expires_at"
_LIVE = "(expires_at IS NULL OR expires_at > ?)"
_SCHEMA = (
    """
    CREATE TABLE IF NOT EXISTS harnest_durable_records (
        kind TEXT NOT NULL,
        key TEXT NOT NULL,
        value TEXT NOT NULL,
        version INTEGER NOT NULL,
        due_at REAL,
        lease_token TEXT,
        lease_expires_at REAL,
        expires_at REAL,
        PRIMARY KEY (kind, key)
    ) WITHOUT ROWID
    """,
    """
    CREATE INDEX IF NOT EXISTS harnest_durable_records_due
    ON harnest_durable_records (kind, due_at) WHERE due_at IS NOT NULL
    """,
    """
    CREATE INDEX IF NOT EXISTS harnest_durable_records_expiry
    ON harnest_durable_records (expires_at) WHERE expires_at IS NOT NULL
    """,
)
Synchronous = Literal["FULL", "NORMAL"]


from ._claim_controls import ControlledClaims


class SQLiteDurabilityStore(ControlledClaims):
    """Implement both durability tiers in one SQLite file.

    One connection runs on one dedicated thread, so calls are serialized in
    process. Every write uses ``BEGIN IMMEDIATE`` so a second process opening
    the same file waits instead of interleaving. SQLite allows one writer at a
    time, so use one agent process per database file.
    """

    def __init__(
        self,
        path: str | os.PathLike[str],
        *,
        synchronous: Synchronous = "FULL",
        clock: Callable[[], float] = time.time,
    ) -> None:
        """Configure the database path; nothing is opened until ``start``.

        ``synchronous="FULL"`` flushes every commit to disk. ``"NORMAL"`` is
        faster but may lose the last commits on power loss (never corrupts).
        """

        if synchronous not in ("FULL", "NORMAL"):
            raise ValueError("synchronous must be 'FULL' or 'NORMAL'")
        self._path = os.fspath(path)
        self._synchronous = synchronous
        self._clock = clock
        self._executor: ThreadPoolExecutor | None = None
        self._connection: sqlite3.Connection | None = None

    def _may_have_records(self) -> bool:
        """Avoid creating an empty database just to check for interrupted children."""
        return os.path.isfile(self._path)

    async def start(self) -> None:
        """Open the file, enable WAL and create the schema."""

        if self._executor is not None:
            return
        self._executor = ThreadPoolExecutor(max_workers=1, thread_name_prefix="harnest-sqlite")
        try:
            await self._run(self._open)
        except BaseException:
            self._executor.shutdown(wait=False)
            self._executor = None
            raise

    async def close(self) -> None:
        """Close the connection and stop the worker thread."""

        executor = self._executor
        if executor is None:
            return
        try:
            await self._run(self._close_connection)
        finally:
            self._executor = None
            executor.shutdown(wait=True)

    async def get_record(self, kind: str, key: str) -> Record | None:
        """Read one live record."""

        require_kind(kind)
        require_key(key)
        now = self._clock()

        def read(connection: sqlite3.Connection) -> Record | None:
            row = connection.execute(
                f"SELECT {_COLUMNS} FROM harnest_durable_records WHERE kind=? AND key=? AND {_LIVE}",
                (kind, key, now),
            ).fetchone()
            return _record(row)

        return await self._run(read)

    async def _read_records(self, kind: str, keys: list[str]) -> list[Record]:
        """Fetch a bounded set of live checkpoint payloads in one statement."""

        def read(connection: sqlite3.Connection) -> list[Record]:
            """Keep all values bound, including the caller's visibility clock."""

            slots = ",".join("?" for _ in keys)
            rows = connection.execute(
                f"SELECT {_COLUMNS} FROM harnest_durable_records WHERE kind=? AND key IN ({slots}) AND {_LIVE}",
                (kind, *keys, self._clock()),
            )
            return [_require(_record(row)) for row in rows]

        return await self._run(read)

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
        """Write the complete record inside one immediate transaction."""

        require_kind(kind)
        require_key(key)
        require_put_options(
            if_absent=if_absent, expected_version=expected_version, due_at=due_at,
            expires_at=expires_at, lease_token=lease_token, lease_expires_at=lease_expires_at,
        )
        text = encode_json(value)
        now = self._clock()
        fields = (due_at, lease_token, lease_expires_at, expires_at)

        def write(connection: sqlite3.Connection) -> Record | None:
            stored = connection.execute(
                "SELECT version, expires_at FROM harnest_durable_records WHERE kind=? AND key=?",
                (kind, key),
            ).fetchone()
            live = stored is not None and (stored[1] is None or stored[1] > now)
            if not _condition_holds(live, stored, if_absent, expected_version):
                return None
            version = 1 if stored is None else stored[0] + 1
            connection.execute(
                f"""
                INSERT INTO harnest_durable_records ({_COLUMNS}) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
                ON CONFLICT (kind, key) DO UPDATE SET value=excluded.value,
                    version=excluded.version, due_at=excluded.due_at,
                    lease_token=excluded.lease_token,
                    lease_expires_at=excluded.lease_expires_at, expires_at=excluded.expires_at
                """,
                (kind, key, text, version, *fields),
            )
            return Record(kind, key, decode_json(text), version, *fields)

        return await self._run(_immediate(write))

    async def delete_record(self, kind: str, key: str, *, expected_version: int | None = None) -> bool:
        """Delete the live record when the optional version matches."""

        require_kind(kind)
        require_key(key)
        require_version(expected_version)
        now = self._clock()

        def remove(connection: sqlite3.Connection) -> bool:
            cursor = connection.execute(
                f"DELETE FROM harnest_durable_records WHERE kind=? AND key=? AND {_LIVE}"
                " AND (? IS NULL OR version=?)",
                (kind, key, now, expected_version, expected_version),
            )
            return cursor.rowcount == 1

        return await self._run(_immediate(remove))

    async def list_records(self, kind: str, prefix: str, *, limit: int, cursor: str | None = None) -> Page:
        """Range-scan the primary key for one prefix, fetching one extra row to detect more."""

        require_list_options(kind, prefix, limit, cursor)
        lower = prefix if cursor is None or cursor < prefix else cursor
        upper = prefix_upper_bound(prefix)
        now = self._clock()

        def scan(connection: sqlite3.Connection) -> Page:
            rows = connection.execute(
                f"""
                SELECT {_COLUMNS} FROM harnest_durable_records
                WHERE kind=? AND key >= ? AND (? IS NULL OR key > ?)
                  AND (? IS NULL OR key < ?) AND {_LIVE}
                ORDER BY key LIMIT ?
                """,
                (kind, lower, cursor, cursor, upper, upper, now, limit + 1),
            ).fetchall()
            records = tuple(_require(_record(row)) for row in rows[:limit])
            return Page(records, records[-1].key if len(rows) > limit else None)

        return await self._run(scan)

    async def claim_due_records(
        self, kind: str, *, now: float, lease_seconds: float, limit: int
    ) -> tuple[Record, ...]:
        """Select and lease due rows in one immediate transaction."""

        require_kind(kind)
        moment = require_time(now, "now")
        seconds = require_positive(lease_seconds, "lease_seconds")
        require_limit(limit)
        assert moment is not None

        def claim(connection: sqlite3.Connection) -> tuple[Record, ...]:
            keys = [row[0] for row in connection.execute(
                f"""
                SELECT key FROM harnest_durable_records
                WHERE kind=? AND due_at IS NOT NULL AND due_at <= ? AND {_LIVE}
                  AND (lease_expires_at IS NULL OR lease_expires_at <= ?)
                ORDER BY due_at, key LIMIT ?
                """,
                (kind, moment, moment, moment, limit),
            )]
            return tuple(_lease(connection, kind, key, moment + seconds) for key in keys)

        return await self._run(_immediate(claim))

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

        def extend(connection: sqlite3.Connection) -> Record | None:
            row = connection.execute(
                f"""
                UPDATE harnest_durable_records
                SET version=version + 1, lease_expires_at=?
                WHERE kind=? AND key=? AND lease_token=? AND lease_expires_at > ? AND {_LIVE}
                RETURNING {_COLUMNS}
                """,
                (moment + seconds, kind, key, lease_token, moment, moment),
            ).fetchone()
            return _record(row)

        return await self._run(_immediate(extend))

    async def purge_expired_records(self, *, now: float, limit: int) -> int:
        """Delete a bounded batch of records past their retention time."""

        moment = require_time(now, "now")
        require_limit(limit)

        def purge(connection: sqlite3.Connection) -> int:
            cursor = connection.execute(
                """
                DELETE FROM harnest_durable_records WHERE (kind, key) IN (
                    SELECT kind, key FROM harnest_durable_records
                    WHERE expires_at IS NOT NULL AND expires_at <= ? LIMIT ?
                )
                """,
                (moment, limit),
            )
            return cursor.rowcount

        return await self._run(_immediate(purge))

    def _open(self, _unused: sqlite3.Connection | None = None) -> None:
        """Open in autocommit mode so transactions are always explicit."""

        connection = sqlite3.connect(self._path, isolation_level=None, check_same_thread=False)
        try:
            connection.execute("PRAGMA journal_mode=WAL")
            connection.execute(f"PRAGMA synchronous={self._synchronous}")
            connection.execute("PRAGMA busy_timeout=5000")
            _create_schema(connection)
        except BaseException:
            connection.close()
            raise
        self._connection = connection

    def _close_connection(self, _unused: sqlite3.Connection | None = None) -> None:
        """Close on the worker thread that owns the connection."""

        connection, self._connection = self._connection, None
        if connection is not None:
            connection.close()

    async def _run(self, operation: Callable[[Any], _T]) -> _T:
        """Run one operation on the connection's dedicated thread."""

        executor = self._executor
        if executor is None:
            raise RuntimeError("SQLiteDurabilityStore is not started")
        loop = asyncio.get_running_loop()
        return await loop.run_in_executor(executor, lambda: operation(self._connection))


def _create_schema(connection: sqlite3.Connection) -> None:
    """Create version-1 tables once; refuse files written by a newer Harnest."""

    version = connection.execute("PRAGMA user_version").fetchone()[0]
    if version > _SCHEMA_VERSION:
        raise RuntimeError("durability database was created by a newer Harnest")
    connection.execute("BEGIN IMMEDIATE")
    try:
        for statement in _SCHEMA:
            connection.execute(statement)
        connection.execute(f"PRAGMA user_version={_SCHEMA_VERSION}")
        connection.execute("COMMIT")
    except BaseException:
        connection.execute("ROLLBACK")
        raise


def _immediate(
    operation: Callable[[sqlite3.Connection], _T],
) -> Callable[[sqlite3.Connection | None], _T]:
    """Wrap an operation in BEGIN IMMEDIATE so other processes cannot interleave."""

    def run(connection: sqlite3.Connection | None) -> _T:
        if connection is None:
            raise RuntimeError("SQLiteDurabilityStore is not started")
        connection.execute("BEGIN IMMEDIATE")
        try:
            result = operation(connection)
        except BaseException:
            connection.execute("ROLLBACK")
            raise
        connection.execute("COMMIT")
        return result

    return run


def _lease(connection: sqlite3.Connection, kind: str, key: str, expires_at: float) -> Record:
    """Issue a fresh token for one selected row inside the claim transaction."""

    row = connection.execute(
        f"""
        UPDATE harnest_durable_records SET version=version + 1, lease_token=?, lease_expires_at=?
        WHERE kind=? AND key=? RETURNING {_COLUMNS}
        """,
        (uuid.uuid4().hex, expires_at, kind, key),
    ).fetchone()
    return _require(_record(row))


def _condition_holds(
    live: bool, stored: tuple[Any, ...] | None, if_absent: bool, expected_version: int | None
) -> bool:
    """Evaluate put's optional condition against the stored row."""

    if if_absent:
        return not live
    if expected_version is not None:
        return live and stored is not None and stored[0] == expected_version
    return True


def _record(row: tuple[Any, ...] | None) -> Record | None:
    """Turn one selected row into a detached public record."""

    if row is None:
        return None
    kind, key, value, version, due_at, lease_token, lease_expires_at, expires_at = row
    return Record(
        kind, key, decode_json(value), version, due_at=due_at, lease_token=lease_token,
        lease_expires_at=lease_expires_at, expires_at=expires_at,
    )


def _require(record: Record | None) -> Record:
    """Rows selected inside the same transaction cannot disappear."""

    if record is None:
        raise RuntimeError("durability row disappeared inside its transaction")
    return record


__all__ = ["SQLiteDurabilityStore"]

"""Async transaction adapters shared by SQL feedback and evaluation stores."""

from __future__ import annotations

import asyncio
from collections.abc import AsyncIterator, Awaitable, Callable, Mapping, Sequence
from contextlib import asynccontextmanager, closing
from functools import lru_cache
from pathlib import Path
import sqlite3
from threading import Lock
from typing import Any

from .store_postgres import _create_pool

Query = Callable[..., Awaitable[Sequence[Sequence[Any]]]]


class SQLiteTransactions:
    """Own file creation and serialized SQLite worker access."""

    _schema: str

    @staticmethod
    def _migrate(db: sqlite3.Connection) -> None:
        """Allow stores to migrate older tables in the schema transaction."""

    def __init__(self, path: str | Path) -> None:
        """Delay all filesystem access until runtime startup or first use."""
        self.path = Path(path)
        self._ready = False
        self._setup_lock = Lock()

    async def start(self) -> None:
        """Initialize a named store on the application startup path."""
        await asyncio.to_thread(self._prepare)

    async def close(self) -> None:
        """Connections close at each transaction boundary."""

    def _prepare(self) -> None:
        """Serialize migrations across threads and competing local launchers."""
        with self._setup_lock:
            if self._ready:
                return
            self.path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
            self.path.touch(mode=0o600, exist_ok=True)
            with closing(sqlite3.connect(self.path, timeout=0.25)) as db, db:
                db.executescript("BEGIN IMMEDIATE;" + self._schema)
                self._migrate(db)
            self._ready = True

    @asynccontextmanager
    async def _transaction(self, *, write: bool) -> AsyncIterator[Query]:
        """Keep blocking work off the loop and serialize cancellation with close."""
        if not self._ready:
            await self.start()
        db = await asyncio.to_thread(
            sqlite3.connect, self.path, timeout=0.25, check_same_thread=False
        )
        lock = Lock()

        def run(sql: str, args: tuple[Any, ...]) -> list[tuple[Any, ...]]:
            """A cancelled task may leave a worker finishing a database command."""
            with lock:
                return db.execute(sql, args).fetchall()

        async def query(sql: str, *args: Any) -> list[tuple[Any, ...]]:
            """Execute one parameterized statement in the current transaction."""
            return await asyncio.to_thread(run, sql, args)

        def finish(commit: bool) -> None:
            """Release the handle even when commit fails."""
            with lock, closing(db):
                if commit:
                    db.commit()
                else:
                    db.rollback()

        commit = False
        try:
            if write:
                await query("PRAGMA foreign_keys=ON")
                await query("BEGIN IMMEDIATE")
            else:
                # Totals and rows must share a snapshot during concurrent edits.
                await query("BEGIN")
            yield query
            commit = True
        finally:
            await asyncio.to_thread(finish, commit)


@lru_cache(maxsize=128)
def _postgres_sql(sql: str) -> str:
    """Number the positional markers in internal SQL before passing values separately."""
    parts = sql.split("?")
    return parts[0] + "".join(
        f"${index}{part}" for index, part in enumerate(parts[1:], 1)
    )


class PostgresTransactions:
    """Own a PostgreSQL pool and a consistent read snapshot per transaction."""

    _schema: str
    _checks: tuple[str, ...]
    _schema_lock: int

    def __init__(
        self,
        dsn: str,
        *,
        pool_options: Mapping[str, Any] | None = None,
        setup_schema: bool = True,
    ) -> None:
        """Defer importing asyncpg and acquiring credentials until startup."""
        self._dsn = dsn
        self._options = dict(pool_options or {})
        self._setup = setup_schema
        self._pool: Any = None

    async def start(self) -> None:
        """Install the schema once or verify provisioned columns without DDL privileges."""
        if self._pool is not None:
            return
        pool = await _create_pool(self._dsn, self._options)
        try:
            async with pool.acquire() as conn, conn.transaction():
                if self._setup:
                    await conn.execute(
                        "SELECT pg_advisory_xact_lock($1)", self._schema_lock
                    )
                    await conn.execute(self._schema)
                for check in self._checks:
                    await conn.fetch(check)
        except BaseException:
            await pool.close()
            raise
        self._pool = pool

    async def close(self) -> None:
        """Close only the pool opened during this instance's startup."""
        pool, self._pool = self._pool, None
        if pool is not None:
            await pool.close()

    @asynccontextmanager
    async def _transaction(self, *, write: bool) -> AsyncIterator[Query]:
        """Use row locks for writes and a consistent snapshot for inbox totals."""
        if self._pool is None:
            raise RuntimeError("PostgreSQL store start() is required")
        isolation = "read_committed" if write else "repeatable_read"
        async with (
            self._pool.acquire() as conn,
            conn.transaction(isolation=isolation, readonly=not write),
        ):

            async def query(sql: str, *args: Any) -> list[Any]:
                """Run shared parameterized SQL on the active connection."""
                return await conn.fetch(_postgres_sql(sql), *args)

            yield query

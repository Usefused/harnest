"""One SQLite file for a single server's conversations and unfinished work."""

from __future__ import annotations

from collections.abc import AsyncIterator, Callable, Collection, Mapping
from contextlib import asynccontextmanager
import json
import os
import sqlite3
import time
from typing import Any

from ._json import json_value
from .checkpoint import MemoryStore
from .durability_store_sqlite import SQLiteDurabilityStore, Synchronous, _immediate
from .runtime_contract import SessionRecord
from .session import SessionLease, _LeaseOwner, _StoredSession


_SCHEMA = """
    CREATE TABLE IF NOT EXISTS harnest_sessions (
        user_id TEXT NOT NULL,
        session_id TEXT NOT NULL,
        value TEXT NOT NULL,
        PRIMARY KEY (user_id, session_id)
    ) WITHOUT ROWID
"""
_FIELDS = tuple(name for name in _StoredSession.__dataclass_fields__ if name not in {"lock", "user_id"})


class SQLiteStore(MemoryStore):
    """Keep conversations and durable work in one file, so both survive a restart.

    Use it for one server. Conversations are read into memory when the store starts, and
    every change is written before the call returns. A2A task listings stay in memory. For
    several servers, or many thousands of long conversations, use ``PostgresStore``.
    """

    _survives_restart = True

    def __init__(
        self,
        path: str | os.PathLike[str],
        *,
        synchronous: Synchronous = "FULL",
        default_ttl_seconds: float | None = None,
        reap_interval_seconds: float | None = None,
        protected_state_keys: Collection[str] = (),
        protected_state_prefixes: Collection[str] = (),
        clock: Callable[[], float] = time.time,
    ) -> None:
        """Configure the file; nothing is opened until ``start``."""

        super().__init__(
            default_ttl_seconds=default_ttl_seconds,
            reap_interval_seconds=reap_interval_seconds,
            protected_state_keys=protected_state_keys,
            protected_state_prefixes=protected_state_prefixes,
            clock=clock,
        )
        self._file = SQLiteDurabilityStore(path, synchronous=synchronous, clock=clock)
        self._durability_records = self._file
        self._opened = False

    def _durable(self) -> Any:
        """Serve durable records from the same file as the conversations."""

        return self._file

    async def start(self) -> None:
        """Open the file once and read the conversations that it holds."""

        if self._opened:
            return
        await super().start()
        await self._file.start()
        try:
            rows = await self._file._run(_immediate(_load))
        except BaseException:
            await self._file.close()
            raise
        for user_id, session_id, value in rows:
            self._sessions[(user_id, session_id)] = _StoredSession(user_id=user_id, **json.loads(value))
        self._opened = True
        self._notify_expiry_changed()

    async def close(self) -> None:
        """Release the file. What was written stays there."""

        self._opened = False
        await self._file.close()
        await super().close()

    async def create(self, *, session_id: str, user_id: str, **options: Any) -> SessionRecord:
        """Create a conversation and write it before reporting success."""

        record = await super().create(session_id=session_id, user_id=user_id, **options)
        await self._save(user_id, session_id)
        return record

    async def update(
        self, *, session_id: str, user_id: str, **options: Any
    ) -> SessionRecord | None:
        """Change a conversation and write it before reporting success."""

        record = await super().update(session_id=session_id, user_id=user_id, **options)
        if record is not None:
            await self._save(user_id, session_id)
        return record

    async def _delete_session(self, *, session_id: str, user_id: str) -> bool:
        """Forget a conversation in memory first, then in the file."""

        deleted = await super()._delete_session(session_id=session_id, user_id=user_id)
        if deleted:
            await self._write(
                "DELETE FROM harnest_sessions WHERE user_id=? AND session_id=?", user_id, session_id
            )
        return deleted

    @asynccontextmanager
    async def _acquire_session(self, owner: _LeaseOwner) -> AsyncIterator[SessionLease]:
        """Write each change of a turn at once, because a crash may follow it."""

        async def save() -> None:
            await self._save(owner.user_id, owner.session_id)

        async with super()._acquire_session(owner) as lease:
            yield _SavedLease(lease, save)
        await save()

    async def _save(self, user_id: str, session_id: str) -> None:
        """Write the complete conversation, as it is now."""

        stored = self._sessions.get((user_id, session_id))
        if stored is None:
            return
        value = json.dumps(
            json_value({name: getattr(stored, name) for name in _FIELDS}), ensure_ascii=False
        )
        await self._write(
            "INSERT INTO harnest_sessions (user_id, session_id, value) VALUES (?, ?, ?) "
            "ON CONFLICT (user_id, session_id) DO UPDATE SET value=excluded.value",
            user_id, session_id, value,
        )

    async def _write(self, statement: str, *values: str) -> None:
        """Run one change on the file's own thread, in the order of the calls."""

        def change(connection: sqlite3.Connection) -> None:
            connection.execute(statement, values)

        await self._file._run(_immediate(change))


class _SavedLease:
    """Pass every change on to the file before the turn goes on."""

    def __init__(self, lease: SessionLease, save: Callable[[], Any]) -> None:
        """Bind the in-memory lease and its writer."""

        self._lease: Any = lease
        self._save = save

    @property
    def record(self) -> SessionRecord:
        """Return the current view of the leased conversation."""

        return self._lease.record

    async def patch_state(self, delta: Mapping[str, Any]) -> SessionRecord:
        """Merge a state change and write it."""

        return await self._saved(self._lease.patch_state(delta))

    async def replace_state(self, state: Mapping[str, Any]) -> SessionRecord:
        """Replace the framework's state and write it."""

        return await self._saved(self._lease.replace_state(state))

    async def replace_application_data(self, data: Mapping[str, Any]) -> SessionRecord:
        """Replace the public application data and write it."""

        return await self._saved(self._lease.replace_application_data(data))

    async def patch_server_state(self, delta: Mapping[str, Any]) -> SessionRecord:
        """Merge a change of the server's own data and write it."""

        return await self._saved(self._lease.patch_server_state(delta))

    async def replace_server_state(self, server_state: Mapping[str, Any]) -> SessionRecord:
        """Replace the server's own data and write it."""

        return await self._saved(self._lease.replace_server_state(server_state))

    async def _saved(self, change: Any) -> SessionRecord:
        """Apply one change in memory, then write the result."""

        record = await change
        await self._save()
        return record


def _load(connection: sqlite3.Connection) -> list[tuple[str, str, str]]:
    """Create the table on first use and return every stored conversation."""

    connection.execute(_SCHEMA)
    return connection.execute("SELECT user_id, session_id, value FROM harnest_sessions").fetchall()


__all__ = ["SQLiteStore"]

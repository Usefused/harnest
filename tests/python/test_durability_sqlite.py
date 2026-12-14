"""SQLite durability store against real database files."""

from __future__ import annotations

import asyncio
import sqlite3
import tempfile
import unittest
from pathlib import Path

from harnest.durability import SQLiteDurabilityStore
from harnest.testing import DurabilityStoreConformanceMixin


class SQLiteDurabilityConformanceTests(
    DurabilityStoreConformanceMixin, unittest.IsolatedAsyncioTestCase
):
    """A fresh database file per test passes every shipped check."""

    async def make_store(self) -> SQLiteDurabilityStore:
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        return SQLiteDurabilityStore(Path(directory.name) / "durable.db")


class SQLiteDurabilityFileTests(unittest.IsolatedAsyncioTestCase):
    """Behaviour that depends on the file itself."""

    async def asyncSetUp(self) -> None:
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.path = Path(directory.name) / "durable.db"

    async def test_records_survive_reopening_the_file(self) -> None:
        store = SQLiteDurabilityStore(self.path)
        await store.start()
        await store.put_record("run", "a", {"status": "running"}, due_at=1.0)
        await store.close()
        reopened = SQLiteDurabilityStore(self.path)
        await reopened.start()
        self.addAsyncCleanup(reopened.close)
        record = await reopened.get_record("run", "a")
        self.assertEqual(
            (record.value, record.version, record.due_at), ({"status": "running"}, 1, 1.0)
        )

    async def test_checkpoint_publication_and_parallel_writes_survive_restart(self) -> None:
        """Only one competing checkpoint wins while distinct branch writes both commit."""

        from harnest.checkpoint import (
            CheckpointConflictError,
            CheckpointRecord,
            CheckpointWrite,
            RecordStore,
        )
        from harnest._durability_records import DurableRecords
        from test_durability import _Base64Codec

        async def open_provider():
            """Create an independent SQLite connection with a reversible test codec."""
            store = SQLiteDurabilityStore(self.path)
            await store.start()
            self.addAsyncCleanup(store.close)
            return store, RecordStore(DurableRecords(store, codec=_Base64Codec()))

        first, left = await open_provider()
        second, right = await open_provider()
        run = await left.begin_run(
            application_id="app",
            user_id="user",
            session_id="session",
            run_id="run",
            framework="langgraph",
        )
        checkpoint = CheckpointRecord(
            "run", "step", "", "langgraph", "bytes", b"\xff", "json", b"{}", "json", b"{}"
        )
        results = await asyncio.gather(
            *(
                adapter.put(checkpoint, scope=run.scope, expected_revision=None)
                for adapter in (left, right)
            ),
            return_exceptions=True,
        )
        self.assertEqual(sum(isinstance(item, CheckpointConflictError) for item in results), 1)
        writes = [CheckpointWrite(task, "channel", "bytes", b"\x00") for task in ("left", "right")]
        await asyncio.gather(
            *(
                adapter.put_writes(scope=run.scope, checkpoint_id="step", writes=[write])
                for adapter, write in zip((left, right), writes)
            )
        )
        await first.close()
        await second.close()
        _, reopened = await open_provider()
        await reopened.transition(scope=run.scope, expected_status="running", status="completed")
        await reopened.begin_run(
            application_id="app",
            user_id="user",
            session_id="session",
            run_id="next",
            framework="langgraph",
        )
        self.assertEqual(await reopened.get_checkpoint(scope=run.scope), checkpoint)
        self.assertCountEqual(
            await reopened.get_writes(scope=run.scope, checkpoint_id="step"), writes
        )

    async def test_two_instances_on_one_file_never_share_a_claim(self) -> None:
        first, second = SQLiteDurabilityStore(self.path), SQLiteDurabilityStore(self.path)
        for store in (first, second):
            await store.start()
            self.addAsyncCleanup(store.close)
        for index in range(4):
            await first.put_record("task", f"t{index}", index, due_at=1.0)
        claims = [
            await store.claim_due_records("task", now=2.0, lease_seconds=30, limit=3)
            for store in (first, second)
        ]
        keys = [record.key for batch in claims for record in batch]
        self.assertEqual(sorted(keys), ["t0", "t1", "t2", "t3"])

    async def test_uses_wal_and_refuses_newer_schema(self) -> None:
        store = SQLiteDurabilityStore(self.path)
        await store.start()
        await store.close()
        with sqlite3.connect(self.path) as connection:
            self.assertEqual(connection.execute("PRAGMA journal_mode").fetchone()[0], "wal")
            connection.execute("PRAGMA user_version=99")
        with self.assertRaisesRegex(RuntimeError, "newer Harnest"):
            await SQLiteDurabilityStore(self.path).start()

    async def test_operations_before_start_fail_clearly(self) -> None:
        with self.assertRaisesRegex(RuntimeError, "not started"):
            await SQLiteDurabilityStore(self.path).get_record("run", "a")

    def test_rejects_unknown_synchronous_mode(self) -> None:
        with self.assertRaises(ValueError):
            SQLiteDurabilityStore(self.path, synchronous="OFF")  # type: ignore[arg-type]


if __name__ == "__main__":
    unittest.main()

"""SQLite durability store against real database files."""

from __future__ import annotations

import sqlite3
import tempfile
import unittest
from pathlib import Path

from harnest.durability import SQLiteDurabilityStore
from harnest.testing import DurabilityStoreConformanceMixin


class SQLiteDurabilityConformanceTests(DurabilityStoreConformanceMixin, unittest.IsolatedAsyncioTestCase):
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
        self.assertEqual((record.value, record.version, record.due_at), ({"status": "running"}, 1, 1.0))

    async def test_two_instances_on_one_file_never_share_a_claim(self) -> None:
        first, second = SQLiteDurabilityStore(self.path), SQLiteDurabilityStore(self.path)
        for store in (first, second):
            await store.start()
            self.addAsyncCleanup(store.close)
        for index in range(4):
            await first.put_record("task", f"t{index}", index, due_at=1.0)
        claims = [await store.claim_due_records("task", now=2.0, lease_seconds=30, limit=3) for store in (first, second)]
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

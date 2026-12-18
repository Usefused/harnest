"""Conversations in a SQLiteStore file, beyond one process."""

from __future__ import annotations

from pathlib import Path
import tempfile
import unittest

from harnest.session import SessionConflictError, SessionStore
from harnest.store import SQLiteStore
from harnest.testing import DurabilityStoreConformanceMixin


class SQLiteStoreRecordTests(DurabilityStoreConformanceMixin, unittest.IsolatedAsyncioTestCase):
    """The same file passes the checks for durable work."""

    async def make_store(self) -> SQLiteStore:
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        return SQLiteStore(Path(folder.name) / "work.db")


class SQLiteStoreSessionTests(unittest.IsolatedAsyncioTestCase):
    """What a second process finds after the first one has gone."""

    def setUp(self) -> None:
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.path = Path(folder.name) / "work.db"
        self.now = 1_000.0

    async def open(self) -> SQLiteStore:
        """Open the file as a new process would. A crashed one never closed it."""

        store = SQLiteStore(self.path, clock=lambda: self.now)
        await store.start()
        self.addAsyncCleanup(store.close)
        return store

    async def test_every_change_is_there_after_a_crash(self) -> None:
        store = await self.open()
        self.assertIsInstance(store, SessionStore)
        await store.create(
            session_id="s", user_id="ada", state={"n": 1}, hidden=True, server_state={"secret": 1}
        )
        await store.update(session_id="s", user_id="ada", state_delta={"city": "Zürich"})
        async with store.acquire(session_id="s", user_id="ada") as lease:
            await lease.replace_application_data({"messages": ["hello"]})
            await lease.patch_server_state({"tier": "gold"})
            # The process stops here, in the middle of a turn.
            found = await (await self.open()).get(session_id="s", user_id="ada")
            self.assertEqual(found, lease.record)
        self.assertEqual(found.state, {"n": 1, "city": "Zürich"})
        self.assertEqual(dict(found.server_state), {"secret": 1, "tier": "gold"})
        self.assertTrue(found.hidden)

    async def test_deleted_and_expired_conversations_stay_gone(self) -> None:
        store = await self.open()
        for name, seconds in (("deleted", None), ("expired", 60), ("kept", None)):
            await store.create(session_id=name, user_id="ada", state={}, ttl_seconds=seconds)
        await store.create(session_id="kept", user_id="bob", state={"owner": "bob"})
        self.assertTrue(await store.delete(session_id="deleted", user_id="ada"))
        self.now += 120
        again = await self.open()
        self.assertEqual([item.id for item in await again.list(user_id="ada")], ["kept"])
        self.assertEqual((await again.get(session_id="kept", user_id="bob")).state, {"owner": "bob"})
        self.assertIsNone(await again.get(session_id="expired", user_id="ada"))
        self.assertEqual(len(await (await self.open()).list(user_id="ada")), 1)

    async def test_a_restarted_store_still_rejects_duplicates(self) -> None:
        await (await self.open()).create(session_id="s", user_id="ada", state={})
        with self.assertRaises(SessionConflictError):
            await (await self.open()).create(session_id="s", user_id="ada", state={})


if __name__ == "__main__":
    unittest.main()

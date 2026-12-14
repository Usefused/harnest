"""Redis durability store against fakeredis Lua and, when configured, a live server."""

from __future__ import annotations

import os
import unittest
import uuid
from typing import Any

from fakeredis.aioredis import FakeRedis

from harnest.durability import RedisDurabilityStore
from harnest.testing import DurabilityStoreConformanceMixin


class FakeRedisDurabilityConformanceTests(DurabilityStoreConformanceMixin, unittest.IsolatedAsyncioTestCase):
    """Every shipped check passes against Redis Lua semantics."""

    async def make_store(self) -> RedisDurabilityStore:
        return RedisDurabilityStore("redis://unused", _client=FakeRedis())


class BuiltInRedisStoreDurabilityConformanceTests(
    DurabilityStoreConformanceMixin, unittest.IsolatedAsyncioTestCase
):
    """RedisStore serves durable records on its own client and prefix."""

    async def make_store(self) -> Any:
        from harnest.store import RedisStore

        return RedisStore("redis://unused", _client=FakeRedis())


class RedisDurabilityKeyTests(unittest.IsolatedAsyncioTestCase):
    """Key layout keeps identifiers private and every key in one cluster slot."""

    async def test_raw_keys_never_appear_in_redis_key_names(self) -> None:
        client = FakeRedis()
        store = RedisDurabilityStore("redis://unused", prefix="agent", _client=client)
        await store.start()
        await store.put_record("run", "user-alice/session-1", {"status": "running"}, due_at=1.0, expires_at=9e9)
        names = [name.decode() for name in await client.keys("*")]
        self.assertTrue(names)
        self.assertFalse([name for name in names if "alice" in name])
        slots = {name.split("{", 1)[1].split("}", 1)[0] for name in names}
        self.assertEqual(len(slots), 1)

    async def test_purge_removes_indexes_too(self) -> None:
        client = FakeRedis()
        store = RedisDurabilityStore("redis://unused", _client=client)
        await store.start()
        await store.put_record("task", "t", 1, due_at=1.0, expires_at=2.0)
        self.assertEqual(await store.purge_expired_records(now=3.0, limit=10), 1)
        self.assertEqual(await store.claim_due_records("task", now=3.0, lease_seconds=5, limit=10), ())
        remaining = [name.decode() for name in await client.keys("*")]
        self.assertEqual(len(remaining), 1)
        self.assertTrue(remaining[0].endswith(":durability:schema"))

    async def test_refuses_an_unknown_schema_marker(self) -> None:
        client = FakeRedis()
        store = RedisDurabilityStore("redis://unused", _client=client)
        await store.start()
        marker = [key for key in await client.keys("*schema")][0]
        await client.set(marker, "99")
        with self.assertRaisesRegex(RuntimeError, "unsupported"):
            await RedisDurabilityStore("redis://unused", _client=client).start()


@unittest.skipUnless(os.environ.get("HARNEST_TEST_REDIS_URL"), "set HARNEST_TEST_REDIS_URL for live Redis")
class LiveRedisDurabilityConformanceTests(DurabilityStoreConformanceMixin, unittest.IsolatedAsyncioTestCase):
    """The same checks against a real Redis server, one prefix per test."""

    async def make_store(self) -> RedisDurabilityStore:
        return RedisDurabilityStore(
            os.environ["HARNEST_TEST_REDIS_URL"], prefix="harnest-test-" + uuid.uuid4().hex
        )


if __name__ == "__main__":
    unittest.main()

"""Unit coverage for the durability contract, memory store, codec gateway and validation."""

from __future__ import annotations

import base64
import json
import unittest
from typing import Any

from harnest._durability_records import DurableRecords
from harnest._durability_validation import prefix_upper_bound
from harnest.durability import (
    ClaimControls,
    DurabilityCodecError,
    DurabilityTierError,
    MemoryDurabilityStore,
    Record,
    durability_tier,
)
from harnest.testing import DurabilityStoreConformanceMixin


class MemoryDurabilityConformanceTests(DurabilityStoreConformanceMixin, unittest.IsolatedAsyncioTestCase):
    """The in-process reference store passes every shipped check."""

    async def make_store(self) -> MemoryDurabilityStore:
        return MemoryDurabilityStore()


class BuiltInMemoryStoreDurabilityConformanceTests(
    DurabilityStoreConformanceMixin, unittest.IsolatedAsyncioTestCase
):
    """The scaffolded session and checkpoint store is also a full durability store."""

    async def make_store(self) -> Any:
        from harnest.store import MemoryStore

        return MemoryStore()


class _Base64Codec:
    """Stand-in for a KMS codec: wraps values in a versioned envelope."""

    async def encode(self, kind: str, key: str, value: Any) -> Any:
        text = json.dumps(value).encode()
        return {"codec": "b64-v1", "data": base64.b64encode(text).decode()}

    async def decode(self, kind: str, key: str, value: Any) -> Any:
        return json.loads(base64.b64decode(value["data"]))


class _BrokenCodec(_Base64Codec):
    """Raise errors whose text contains the payload, which must never escape."""

    async def decode(self, kind: str, key: str, value: Any) -> Any:
        raise ValueError(f"cannot decode {value}")


class _TierOneStore:
    """A store that only supports conditional writes and reads."""

    def __init__(self) -> None:
        self.inner = MemoryDurabilityStore()

    async def start(self) -> None:
        await self.inner.start()

    async def close(self) -> None:
        await self.inner.close()

    async def get_record(self, kind: str, key: str) -> Record | None:
        return await self.inner.get_record(kind, key)

    async def put_record(self, kind: str, key: str, value: Any, **options: Any) -> Record | None:
        return await self.inner.put_record(kind, key, value, **options)


class DurableRecordsTests(unittest.IsolatedAsyncioTestCase):
    """The gateway encrypts values, enforces tiers and keeps payloads out of errors."""

    async def test_idle_polls_stay_quiet_but_claims_and_failures_are_audited(self) -> None:
        """Only a real lease acquisition counts as a committed claim."""
        records = DurableRecords(MemoryDurabilityStore())
        logger = "harnest.agent.durability.audit"
        await records.put_record("tool", "private-key", 1, due_at=2.0)
        with self.assertNoLogs(logger, level="DEBUG"):
            self.assertEqual(await records.claim_due_records("tool", now=1, lease_seconds=5, limit=1), ())
            limited = await records.controlled(
                "task.example", ClaimControls(concurrency_key="queue"), now=1, lease_seconds=5, limit=1
            )
            self.assertEqual(limited, ())
        with self.assertLogs(logger, level="INFO") as logs:
            await records.claim_due_records("tool", now=2, lease_seconds=5, limit=1)
            with self.assertRaises(ValueError):
                await records.claim_due_records("tool", now=3, lease_seconds=0, limit=1)
        self.assertEqual([(r.operation, r.outcome) for r in logs.records],
                         [("durability.claim", "committed"), ("durability.claim", "failed")])

    async def test_empty_purges_stay_quiet_but_removals_and_failures_are_audited(self) -> None:
        """Exercise the built-in agent store across idle recovery intervals and expiry."""
        from harnest.store import MemoryStore

        records = DurableRecords(MemoryStore())
        logger = "harnest.agent.durability.audit"
        await records.put_record("event", "private-key", 1, expires_at=45)
        with self.assertNoLogs(logger, level="DEBUG"):
            for now in (15, 30):
                self.assertEqual(await records.purge_expired_records(now=now, limit=500), 0)
        with self.assertLogs(logger, level="INFO") as logs:
            self.assertEqual(await records.purge_expired_records(now=45, limit=500), 1)
            self.assertEqual(await records.purge_expired_records(now=60, limit=500), 0)
            with self.assertRaises(ValueError):
                await records.purge_expired_records(now=75, limit=0)
        self.assertEqual([(r.operation, r.outcome) for r in logs.records],
                         [("durability.purge", "committed"), ("durability.purge", "failed")])

    async def test_memory_purge_tracks_changed_deadlines_and_partial_batches(self) -> None:
        """Earlier writes and an unfinished batch must never be skipped on the next sweep."""
        store = MemoryDurabilityStore(clock=lambda: 0)
        await store.put_record("event", "a", 1, expires_at=60)
        await store.put_record("event", "b", 2, expires_at=15)
        await store.put_record("event", "b", 3, expires_at=45)
        self.assertEqual(await store.purge_expired_records(now=15, limit=1), 0)
        await store.put_record("event", "a", 4, expires_at=30)
        await store.put_record("run", "c", 5, expires_at=30)
        self.assertEqual(await store.purge_expired_records(now=30, limit=1), 1)
        self.assertEqual(await store.purge_expired_records(now=30, limit=2), 1)
        self.assertEqual(await store.purge_expired_records(now=44, limit=2), 0)
        self.assertEqual(await store.purge_expired_records(now=45, limit=2), 1)

    async def test_codec_keeps_plaintext_out_of_the_store(self) -> None:
        store = MemoryDurabilityStore()
        records = DurableRecords(store, codec=_Base64Codec())
        written = await records.put_record("tool", "run/1/call/a", {"secret": "4111"}, due_at=1.0)
        raw = await store.get_record("tool", "run/1/call/a")
        self.assertEqual(written.value, {"secret": "4111"})
        self.assertNotIn("4111", json.dumps(raw.value))
        self.assertEqual((await records.get_record("tool", "run/1/call/a")).value, {"secret": "4111"})
        claimed = await records.claim_due_records("tool", now=2.0, lease_seconds=5, limit=1)
        self.assertEqual(claimed[0].value, {"secret": "4111"})

    async def test_codec_failures_do_not_leak_payloads(self) -> None:
        store = MemoryDurabilityStore()
        await DurableRecords(store, codec=_Base64Codec()).put_record("tool", "k", {"secret": "4111"})
        with self.assertRaises(DurabilityCodecError) as caught:
            await DurableRecords(store, codec=_BrokenCodec()).get_record("tool", "k")
        self.assertNotIn("4111", str(caught.exception))
        self.assertIsNone(caught.exception.__cause__)
        self.assertTrue(caught.exception.__suppress_context__)

    async def test_tier_one_store_supports_recording_only(self) -> None:
        store = _TierOneStore()
        records = DurableRecords(store)
        self.assertEqual((durability_tier(store), records.tier), (1, 1))
        self.assertIsNotNone(await records.put_record("tool", "k", 1, if_absent=True))
        with self.assertRaisesRegex(DurabilityTierError, "claim_due needs a tier 2"):
            await records.claim_due_records("task", now=1.0, lease_seconds=1, limit=1)

    async def test_conflicts_are_reported_without_raising(self) -> None:
        records = DurableRecords(MemoryDurabilityStore())
        await records.put_record("tool", "k", 1)
        self.assertIsNone(await records.put_record("tool", "k", 2, if_absent=True))
        self.assertFalse(await records.delete_record("tool", "missing"))

    def test_rejects_objects_that_are_not_stores_or_codecs(self) -> None:
        with self.assertRaises(TypeError):
            DurableRecords(object())  # type: ignore[arg-type]
        with self.assertRaises(TypeError):
            DurableRecords(MemoryDurabilityStore(), codec=object())  # type: ignore[arg-type]


class ValidationTests(unittest.IsolatedAsyncioTestCase):
    """Argument checks shared by every built-in store."""

    def test_prefix_upper_bound_orders_after_every_prefixed_key(self) -> None:
        self.assertEqual(prefix_upper_bound("run/"), "run0")
        self.assertEqual(prefix_upper_bound("a퟿"), "a")
        self.assertEqual(prefix_upper_bound("a\U0010ffff"), "b")
        self.assertIsNone(prefix_upper_bound(""))

    async def test_bad_kinds_keys_and_limits_fail_before_writing(self) -> None:
        store = MemoryDurabilityStore()
        for kind, key in (("Bad", "k"), ("tool", ""), ("tool", "a\x00b"), ("tool", "x" * 1025)):
            with self.subTest(kind=kind, key=key[:8]), self.assertRaises(ValueError):
                await store.put_record(kind, key, 1)
        with self.assertRaises(ValueError):
            await store.list_records("tool", "", limit=0)
        with self.assertRaises(ValueError):
            await store.claim_due_records("tool", now=1.0, lease_seconds=0, limit=1)

    async def test_values_are_detached_copies(self) -> None:
        store = MemoryDurabilityStore()
        value = {"items": [1]}
        await store.put_record("tool", "k", value)
        value["items"].append(2)
        read = await store.get_record("tool", "k")
        read.value["items"].append(3)
        self.assertEqual((await store.get_record("tool", "k")).value, {"items": [1]})

    async def test_injected_clock_controls_expiry(self) -> None:
        moment = [100.0]
        store = MemoryDurabilityStore(clock=lambda: moment[0])
        await store.put_record("tool", "k", 1, expires_at=150.0)
        self.assertIsNotNone(await store.get_record("tool", "k"))
        moment[0] = 151.0
        self.assertIsNone(await store.get_record("tool", "k"))


if __name__ == "__main__":
    unittest.main()

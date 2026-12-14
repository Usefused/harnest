"""Reusable conformance checks shipped for custom durability store providers."""

from __future__ import annotations

import asyncio
import time
from typing import Any
import uuid

from .durability import (
    ClaimControls,
    DurabilityStore,
    LeasedDurabilityStore,
    Record,
    durability_tier,
)


_VALUE = {"text": "héllo ✓", "items": [1, 2.5, True, None], "nested": {"a": {"b": []}}}


class DurabilityStoreConformanceMixin:
    """Subclass with ``unittest.IsolatedAsyncioTestCase`` and override ``make_store``.

    ``make_store`` must return an unstarted, empty store for every test (a new
    file, schema or key prefix): claim checks assume no other due records.
    Lease and admission checks run only for stores advertising the relevant tier.
    """

    store: Any
    space: str

    async def make_store(self) -> DurabilityStore:
        """Override to return an unstarted store; register backend cleanup yourself."""

        raise NotImplementedError("override make_store to return the store under test")

    async def asyncSetUp(self) -> None:
        """Start a fresh provider and choose a unique key prefix for this test."""

        self.space = "conformance-" + uuid.uuid4().hex + "/"
        self.store = await self.make_store()
        await self.store.start()
        self.addAsyncCleanup(self.store.close)

    def key(self, name: str) -> str:
        """Scope a key to this test so parallel and repeated runs never collide."""

        return self.space + name

    def require_tier_two(self) -> LeasedDurabilityStore:
        """Skip leasing checks for stores that only implement tier 1."""

        if durability_tier(self.store) < 2:
            self.skipTest("store implements tier 1 only")
        return self.store

    async def test_controlled_claims_share_and_fence_capacity(self) -> None:
        """Only one lane gets the shared slot, even when replicas race."""
        if durability_tier(self.store) < 3:
            self.skipTest("store does not implement tier three")
        controls = ClaimControls(concurrency_key=self.key("group"), rate_limit=1, period_seconds=10)
        now = time.time()
        lanes = ("work.a", "work.b")
        for kind in lanes:
            await self.store.put_record(kind, self.key("job"), {}, due_at=now)

        async def claim(kind: str, offset: float) -> tuple[Record, ...]:
            """Simulate a worker on its own queue."""
            return await self.store.claim_due_records_controlled(
                kind, now=now + offset, limit=2, lease_seconds=20, controls=controls
            )

        results = await asyncio.gather(*(claim(kind, 0) for kind in lanes))
        (job,) = [row for batch in results for row in batch]
        other = next(kind for kind in lanes if kind != job.kind)
        self.assertFalse(
            await self.store.update_claim_permit(
                job.kind, controls=controls, lease_token="stale", now=now, expires_at=None
            )
        )
        self.assertTrue(
            await self.store.update_claim_permit(
                job.kind, controls=controls, lease_token=job.lease_token, now=now, expires_at=None
            )
        )
        self.assertEqual(await claim(other, 5), ())
        self.assertEqual(len(await claim(other, 10)), 1)

    async def test_controlled_claims_renew_and_recover_expired_slots(self) -> None:
        """A renewal delays takeover until the new deadline."""
        if durability_tier(self.store) < 3:
            self.skipTest("store does not implement tier three")
        controls = ClaimControls(concurrency_key=self.key("group"))
        now = time.time()
        for key in ("a", "b"):
            await self.store.put_record("work", self.key(key), {}, due_at=now)
        claim = self.store.claim_due_records_controlled
        options = dict(limit=2, lease_seconds=10, controls=controls)
        (job,) = await claim("work", now=now, **options)
        self.assertTrue(
            await self.store.update_claim_permit(
                "work",
                controls=controls,
                lease_token=job.lease_token,
                now=now + 5,
                expires_at=now + 20,
            )
        )
        self.assertEqual(await claim("work", now=now + 15, **options), ())
        self.assertEqual(len(await claim("work", now=now + 20, **options)), 1)

    async def test_put_get_round_trip_and_versions(self) -> None:
        """Values round-trip as JSON and each write increments the version."""

        first = await self.store.put_record("journal", self.key("a"), _VALUE)
        self.assertEqual((first.value, first.version), (_VALUE, 1))
        second = await self.store.put_record("journal", self.key("a"), {"v": 2}, due_at=5.0)
        read = await self.store.get_record("journal", self.key("a"))
        self.assertEqual((second.version, read.value, read.due_at), (2, {"v": 2}, 5.0))
        self.assertIsNone(await self.store.get_record("journal", self.key("missing")))

    async def test_kinds_isolate_identical_keys(self) -> None:
        """The same key in two kinds is two records."""

        await self.store.put_record("journal", self.key("same"), 1)
        await self.store.put_record("step", self.key("same"), 2)
        values = [
            (await self.store.get_record(kind, self.key("same"))).value
            for kind in ("journal", "step")
        ]
        self.assertEqual(values, [1, 2])

    async def test_if_absent_has_one_winner(self) -> None:
        """Concurrent insert-if-missing calls create exactly one record."""

        results = await asyncio.gather(
            *(
                self.store.put_record(
                    "journal", self.key("once"), {"writer": index}, if_absent=True
                )
                for index in range(8)
            )
        )
        winners = [result for result in results if result is not None]
        stored = await self.store.get_record("journal", self.key("once"))
        self.assertEqual(len(winners), 1)
        self.assertEqual(stored.value, winners[0].value)

    async def test_expected_version_fences_stale_writers(self) -> None:
        """Only a writer holding the current version can replace a record."""

        created = await self.store.put_record("run", self.key("r"), {"status": "running"})
        results = await asyncio.gather(
            *(
                self.store.put_record(
                    "run", self.key("r"), {"writer": index}, expected_version=created.version
                )
                for index in range(6)
            )
        )
        self.assertEqual(sum(result is not None for result in results), 1)
        stale = await self.store.put_record(
            "run", self.key("r"), {}, expected_version=created.version
        )
        missing = await self.store.put_record("run", self.key("none"), {}, expected_version=1)
        self.assertIsNone(stale)
        self.assertIsNone(missing)

    async def test_conflicting_conditions_and_bad_values_are_rejected(self) -> None:
        """Contradictory options and non-JSON values fail before writing."""

        with self.assertRaises(ValueError):
            await self.store.put_record("run", self.key("x"), 1, if_absent=True, expected_version=1)
        with self.assertRaises(TypeError):
            await self.store.put_record("run", self.key("x"), {"bad": object()})
        with self.assertRaises((TypeError, ValueError)):
            await self.store.put_record("run", self.key("x"), float("nan"))
        self.assertIsNone(await self.store.get_record("run", self.key("x")))

    async def test_expired_records_are_invisible_and_replaceable(self) -> None:
        """Retention hides a record from reads and lets insert-if-missing replace it."""

        past = time.time() - 60
        await self.store.put_record("journal", self.key("old"), 1, expires_at=past)
        self.assertIsNone(await self.store.get_record("journal", self.key("old")))
        replaced = await self.store.put_record("journal", self.key("old"), 2, if_absent=True)
        self.assertEqual(replaced.value, 2)

    async def test_keys_keep_special_characters(self) -> None:
        """Separators and SQL wildcard characters are ordinary key text."""

        keys = [self.key(name) for name in ("a/b:c", "100%_done", "ünï/çødé", "x'y\"z")]
        for index, key in enumerate(keys):
            await self.store.put_record("journal", key, index)
        values = [(await self.store.get_record("journal", key)).value for key in keys]
        self.assertEqual(values, list(range(len(keys))))

    async def test_lease_fields_are_written_with_the_record(self) -> None:
        """Put stores the given lease and clears it when omitted."""

        leased = await self.store.put_record(
            "run", self.key("l"), {}, lease_token="owner", lease_expires_at=time.time() + 30
        )
        cleared = await self.store.put_record(
            "run", self.key("l"), {}, expected_version=leased.version
        )
        self.assertEqual(leased.lease_token, "owner")
        self.assertIsNone(cleared.lease_token)
        with self.assertRaises(ValueError):
            await self.store.put_record("run", self.key("l"), {}, lease_token="half")

    async def test_delete_honours_version(self) -> None:
        """Deletion reports whether it removed a live record at the given version."""

        store = self.require_tier_two()
        created = await store.put_record("wait", self.key("d"), 1)
        self.assertFalse(
            await store.delete_record("wait", self.key("d"), expected_version=created.version + 1)
        )
        self.assertTrue(
            await store.delete_record("wait", self.key("d"), expected_version=created.version)
        )
        self.assertFalse(await store.delete_record("wait", self.key("d")))

    async def test_list_filters_prefix_and_pages_in_key_order(self) -> None:
        """Listing is prefix-exact, ordered, bounded and resumable."""

        store = self.require_tier_two()
        for name in ("run/b", "run/a", "run/c", "runner/x", "run/%"):
            await store.put_record("event", self.key(name), name)
        await store.put_record("event", self.key("run/gone"), 0, expires_at=time.time() - 1)
        await store.put_record("step", self.key("run/other-kind"), 0)
        first = await store.list_records("event", self.key("run/"), limit=2)
        second = await store.list_records(
            "event", self.key("run/"), limit=2, cursor=first.next_cursor
        )
        names = [record.value for record in (*first.records, *second.records)]
        self.assertEqual(names, ["run/%", "run/a", "run/b", "run/c"])
        self.assertIsNone(second.next_cursor)

    async def test_claim_due_leases_earliest_due_once(self) -> None:
        """Claims respect due time, order, limit and existing leases."""

        store = self.require_tier_two()
        kind = "task"
        now = time.time()
        await store.put_record(kind, self.key("later"), 2, due_at=now + 3600)
        await store.put_record(kind, self.key("second"), 1, due_at=now - 5)
        await store.put_record(kind, self.key("first"), 0, due_at=now - 10)
        await store.put_record(kind, self.key("never"), 3)
        claimed = await self._claim_mine(store, kind, now, limit=1)
        again = await self._claim_mine(store, kind, now, limit=10)
        self.assertEqual([record.key for record in claimed], [self.key("first")])
        self.assertEqual([record.key for record in again], [self.key("second")])
        self.assertTrue(claimed[0].lease_token)
        self.assertEqual(claimed[0].version, 2)

    async def test_concurrent_claims_never_share_a_record(self) -> None:
        """Parallel claimers split due records without duplicates."""

        store = self.require_tier_two()
        kind = "cron"
        now = time.time()
        for index in range(5):
            await store.put_record(kind, self.key(f"due{index}"), index, due_at=now - 1)
        batches = await asyncio.gather(
            *(self._claim_mine(store, kind, now, limit=2) for _ in range(6))
        )
        keys = [record.key for batch in batches for record in batch]
        self.assertEqual(sorted(keys), sorted(self.key(f"due{index}") for index in range(5)))

    async def test_expired_lease_is_reclaimed_and_old_owner_fenced(self) -> None:
        """After a lease expires a new owner wins and the old owner can no longer write or renew."""

        store = self.require_tier_two()
        start = time.time()
        await store.put_record("run", self.key("crash"), {"status": "running"}, due_at=start - 1)
        first = (await self._claim_mine(store, "run", start, limit=1, lease=1.0))[0]
        self.assertEqual(await self._claim_mine(store, "run", start + 0.5, limit=1), ())
        second = (await self._claim_mine(store, "run", start + 2, limit=1))[0]
        self.assertNotEqual(first.lease_token, second.lease_token)
        stale = await store.put_record("run", self.key("crash"), {}, expected_version=first.version)
        renewed = await store.renew_record_lease(
            "run", self.key("crash"), lease_token=first.lease_token, now=start + 2, lease_seconds=5
        )
        self.assertIsNone(stale)
        self.assertIsNone(renewed)

    async def test_renew_extends_only_the_current_lease(self) -> None:
        """Renewal moves the expiry forward and bumps the version."""

        store = self.require_tier_two()
        now = time.time()
        await store.put_record("task", self.key("hb"), 1, due_at=now - 1)
        claimed = (await self._claim_mine(store, "task", now, limit=1))[0]
        renewed = await store.renew_record_lease(
            "task", self.key("hb"), lease_token=claimed.lease_token, now=now + 1, lease_seconds=60
        )
        wrong = await store.renew_record_lease(
            "task", self.key("hb"), lease_token="not-owner", now=now + 1, lease_seconds=60
        )
        self.assertEqual(renewed.version, claimed.version + 1)
        self.assertAlmostEqual(renewed.lease_expires_at, now + 61, places=3)
        self.assertIsNone(wrong)

    async def test_purge_expired_is_bounded(self) -> None:
        """Purging deletes expired records in limited batches and keeps live ones."""

        store = self.require_tier_two()
        past = time.time() - 10
        for index in range(3):
            await store.put_record("journal", self.key(f"old{index}"), index, expires_at=past)
        await store.put_record("journal", self.key("live"), 1, expires_at=time.time() + 3600)
        removed = await store.purge_expired_records(now=time.time(), limit=2)
        rest = await store.purge_expired_records(now=time.time(), limit=1000)
        self.assertEqual(removed, 2)
        self.assertGreaterEqual(rest, 1)
        self.assertIsNotNone(await store.get_record("journal", self.key("live")))

    async def _claim_mine(
        self,
        store: LeasedDurabilityStore,
        kind: str,
        now: float,
        *,
        limit: int,
        lease: float = 30.0,
    ) -> tuple[Record, ...]:
        """Claim through the store and keep only records created by this test."""

        claimed = await store.claim_due_records(kind, now=now, lease_seconds=lease, limit=limit)
        return tuple(record for record in claimed if record.key.startswith(self.space))


__all__ = ["DurabilityStoreConformanceMixin"]

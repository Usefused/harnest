"""Run identical feedback storage, inbox and outbox scenarios on SQLite and PostgreSQL."""

import asyncio
import os
from pathlib import Path
import sqlite3
import tempfile
import time
import unittest
from unittest.mock import patch
from uuid import uuid4

from harnest.feedback import (
    FeedbackKey,
    FeedbackQuery,
    PostgresFeedbackStore,
    SQLiteFeedbackStore,
    StaleFeedback,
    Vote,
)

_DSN = os.environ.get("HARNEST_TEST_POSTGRES_DSN")


class _Conformance:
    """Verify externally observable storage behavior across independent connections."""

    async def asyncSetUp(self):
        self.agent = "test_" + uuid4().hex
        self.key = FeedbackKey(self.agent, "first", "owner")
        self.vote = Vote(rating="negative", reason="incomplete", comment="private")
        self.store = self.make_store()
        await self.store.start()
        self.addAsyncCleanup(self.store.close)
        self.peer = self.make_store()
        await self.peer.start()
        self.addAsyncCleanup(self.peer.close)
        await self.store.register(self.key, int(time.time()) + 3600)

    async def test_review_filters_pagination_and_stale_edits(self):
        for name in ("second", "third", "unrated"):
            key = FeedbackKey(self.agent, name, "owner")
            await self.store.register(key, int(time.time()) + 3600)
            if name != "unrated":
                await self.store.replace(key, Vote(rating="positive"), 0)
        await self.store.replace(self.key, self.vote, 0)
        query = FeedbackQuery(self.agent, "", limit=1)
        page = await self.peer.inbox(query)
        self.assertEqual(
            (page.positive, page.negative, page.eligible, page.pending), (2, 1, 4, 3)
        )
        self.assertTrue(page.more)
        first = page.items[0]
        more = await self.store.inbox(
            FeedbackQuery(self.agent, "", before=(first.updated_at, first.response_id))
        )
        self.assertEqual(len(more.items), 2)
        self.assertNotIn(first.response_id, [item.response_id for item in more.items])
        self.assertEqual(
            (await self.peer.inbox(FeedbackQuery(self.agent, "other"))).eligible, 0
        )
        await self.peer.review(self.agent, "", "first", 1, True)
        matched = await self.store.inbox(
            FeedbackQuery(
                self.agent, "", rating="negative", reason="incomplete", reviewed=True
            )
        )
        self.assertEqual([item.vote for item in matched.items], [self.vote])
        await self.store.replace(self.key, Vote(rating="positive"), 1)
        with self.assertRaises(StaleFeedback):
            await self.peer.review(self.agent, "", "first", 1, True)
        self.assertEqual((await self.peer.inbox(query)).pending, 3)
        await self.store.replace(self.key, None, 2)
        self.assertEqual((await self.peer.inbox(query)).pending, 2)
        self.assertEqual((await self.peer.read(self.key)).revision, 3)
        self.assertIsNone((await self.peer.read(self.key)).vote)
        self.assertEqual(
            set(await self.peer.read_many(self.agent, "owner", ("first", "third"))),
            {"first", "third"},
        )

    async def test_one_winner_and_ordered_leased_retries(self):
        listeners = ("consumer",)
        results = await asyncio.gather(
            self.store.replace_and_enqueue(self.key, self.vote, 0, listeners),
            self.peer.replace_and_enqueue(
                self.key, Vote(rating="positive"), 0, listeners
            ),
            return_exceptions=True,
        )
        self.assertEqual(
            sum(isinstance(result, StaleFeedback) for result in results), 1
        )
        state = await self.peer.read(self.key)
        await self.peer.replace_and_enqueue(self.key, state.vote, 1, listeners)
        await self.peer.replace_and_enqueue(
            self.key, Vote(rating="negative", reason="wrong_tool"), 1, listeners
        )
        await self.peer.replace_and_enqueue(self.key, None, 2, listeners)
        claims = await asyncio.gather(
            self.store.claim(self.agent, listeners),
            self.peer.claim(self.agent, listeners),
        )
        self.assertEqual(claims.count(None), 1)
        first = next(item for item in claims if item)
        self.assertEqual(first.event.kind, "created")
        self.assertNotIn("private", repr(first))
        with patch(
            "harnest.feedback_database.time.time", return_value=time.time() + 31
        ):
            retry = await self.peer.claim(self.agent, listeners)
            self.assertEqual(first.context.event_id, retry.context.event_id)
            self.assertFalse(await self.store.finish(first, True))
            self.assertTrue(await self.peer.finish(retry, True))
        for kind in ("updated", "withdrawn"):
            claim = await self.store.claim(self.agent, listeners)
            self.assertEqual(claim.event.kind, kind)
            await self.store.finish(claim, True)
        self.assertIsNone(await self.peer.claim(self.agent, listeners))

    async def test_failed_listener_is_bounded_and_independent(self):
        listeners = ("healthy", "broken")
        await self.store.replace_and_enqueue(self.key, self.vote, 0, listeners)
        await self.store.replace_and_enqueue(self.key, None, 1, listeners)
        now = time.time()
        for attempt in range(1, 6):
            with patch("harnest.feedback_database.time.time", return_value=now):
                delivery = await self.peer.claim(self.agent, ("broken",))
                self.assertEqual(delivery.context.attempt, attempt)
                self.assertEqual(delivery.event.revision, 1)
                self.assertTrue(await self.peer.finish(delivery, False))
                if attempt < 5:
                    self.assertIsNone(await self.store.claim(self.agent, ("broken",)))
                now += 2**attempt
        # A terminal failure releases later revisions for that listener only.
        self.assertEqual(
            (await self.peer.claim(self.agent, ("broken",))).event.revision, 2
        )
        for revision in (1, 2):
            job = await self.store.claim(self.agent, ("healthy",))
            self.assertEqual((job.context.attempt, job.event.revision), (1, revision))
            await self.store.finish(job, True)

    async def test_failure_rolls_back_vote_and_pending_jobs_expire(self):
        with self.assertRaises(self.duplicate_error):
            await self.store.replace_and_enqueue(
                self.key, self.vote, 0, ("duplicate", "duplicate")
            )
        self.assertEqual((await self.peer.read(self.key)).revision, 0)
        await self.store.replace_and_enqueue(self.key, self.vote, 0, ("listener",))
        with patch(
            "harnest.feedback_database.time.time", return_value=time.time() + 4000
        ):
            self.assertIsNone(await self.peer.claim(self.agent, ("listener",)))
            self.assertEqual(
                (await self.store.inbox(FeedbackQuery(self.agent, ""))).eligible, 0
            )
            with self.assertRaises(KeyError):
                await self.peer.read(self.key)


class SQLiteFeedbackTests(_Conformance, unittest.IsolatedAsyncioTestCase):
    duplicate_error = sqlite3.IntegrityError

    def make_store(self):
        if not hasattr(self, "path"):
            self.path = (
                Path(self.enterContext(tempfile.TemporaryDirectory())) / "test.db"
            )
        return SQLiteFeedbackStore(self.path)

    async def test_upgrade_original_votes_without_extending_expiry(self):
        previous = self.path.with_name("legacy.db")
        expiry = int(time.time()) + 2000
        db = sqlite3.connect(previous)
        with db:
            db.execute(
                "CREATE TABLE feedback(agent TEXT,response TEXT,owner TEXT,expires INTEGER,revision INTEGER,vote TEXT)"
            )
            db.execute(
                "INSERT INTO feedback VALUES(?,?,?,?,?,?)",
                (self.agent, "first", "owner", expiry, 4, self.vote.model_dump_json()),
            )
        db.close()
        store = SQLiteFeedbackStore(previous)
        await store.start()
        value = await store.read(self.key)
        self.assertEqual(
            (value.vote, value.revision, value.expires_at), (self.vote, 4, expiry)
        )
        await store.close()


@unittest.skipUnless(_DSN, "set HARNEST_TEST_POSTGRES_DSN for PostgreSQL feedback")
class PostgresFeedbackTests(_Conformance, unittest.IsolatedAsyncioTestCase):
    def make_store(self):
        return PostgresFeedbackStore(
            _DSN,
            setup_schema=not hasattr(self, "store"),
            pool_options={"min_size": 1, "max_size": 3},
        )

    async def asyncSetUp(self):
        import asyncpg

        self.duplicate_error = asyncpg.UniqueViolationError
        await super().asyncSetUp()
        self.addAsyncCleanup(
            self.store._pool.execute,
            "DELETE FROM harnest_feedback WHERE agent=$1",
            self.agent,
        )

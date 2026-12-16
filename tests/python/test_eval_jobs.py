"""Exercise SQL evaluation identity, migration and deferred job ownership across consumers."""

import asyncio
from contextlib import closing
from dataclasses import replace
import os
from pathlib import Path
import sqlite3
import tempfile
import time
import unittest
from unittest.mock import patch
from uuid import uuid4

from harnest._eval_database import _SCHEMA
from harnest.evals import (
    AssignedMetric,
    EvaluationAssignment,
    EvaluationResult,
    Evidence,
    PostgresEvalStore,
    SQLiteEvalStore,
    Score,
)


def pending(response="turn", *, configuration="baseline", version="1"):
    """Model retained evidence available only while an assignment is pending."""
    return EvaluationResult(
        agent="support",
        response_id=response,
        revision="r1",
        completed_at=int(time.time() * 1000),
        outcome="completed",
        elapsed_ms=1,
        total_tokens=None,
        tool_count=0,
        tool_error=False,
        mode="defer",
        reason="audit",
        selected=True,
        configuration=configuration,
        policy_version=version,
        assignment=EvaluationAssignment(
            metrics=(AssignedMetric(metric="quality", version="2", threshold=0.8),),
            evidence=Evidence("approved", "private answer"),
        ),
    )


SCORE = Score(metric="quality", version="2", status="scored", score=0.9)


class DeferredJobs:
    async def asyncSetUp(self):
        self.namespace = "jobs_" + uuid4().hex
        self.store = self.database(self.namespace)
        self.peer = self.database(self.namespace)
        self.other = self.database(self.namespace + "_other")
        for db in (self.store, self.peer, self.other):
            await db.start()
            self.addAsyncCleanup(db.close)

    async def test_policy_identity_filter_and_keyset_cursor(self):
        """Overlapping policies, versions and occurrences must not mask one another."""
        first = pending()
        rows = (
            first,
            first.model_copy(update={"configuration": "archive"}),
            first.model_copy(update={"policy_version": "2"}),
            first.model_copy(update={"occurrence_id": "second_call"}),
        )
        for row in rows:
            self.assertTrue(await self.store.save_evaluation(row))
            self.assertFalse(await self.peer.save_evaluation(row))
        page = await self.peer.evaluations("support", limit=2)
        self.assertEqual((page.eligible, page.pending, page.responses), (4, 4, 1))
        next_page = await self.peer.evaluations(
            "support", cursor=page.next_cursor, limit=2
        )
        self.assertIsNone(next_page.next_cursor)
        self.assertCountEqual((*page.items, *next_page.items), rows)
        filters = dict(configuration="baseline", policy_version="1")
        page = await self.peer.evaluations("support", **filters)
        self.assertEqual(page.pending, 2)
        self.assertCountEqual(page.items, (rows[0], rows[3]))
        claims = await self.store.claim_evaluations("support", **filters)
        self.assertCountEqual([lease.result for lease in claims], page.items)
        self.assertEqual(await self.peer.claim_evaluations("support", **filters), ())
        self.assertEqual(len(await self.peer.claim_evaluations("support")), 2)
        self.assertEqual(await self.other.claim_evaluations("support"), ())

    async def test_disjoint_bounded_claims_and_idempotent_acknowledgement(self):
        for n in range(10):
            await self.store.save_evaluation(pending(str(n)))
        left, right = await asyncio.gather(
            *(
                db.claim_evaluations("support", limit=5)
                for db in (self.store, self.peer)
            )
        )
        self.assertEqual((len(left), len(right)), (5, 5))
        self.assertEqual(len({x.result.record_id for x in (*left, *right)}), 10)
        self.assertEqual(len({x.token for x in (*left, *right)}), 10)
        lease = left[0]
        self.assertFalse(await self.other.complete_evaluation(lease, scores=[SCORE]))
        self.assertFalse(
            await self.peer.retry_evaluation(replace(lease, token=left[1].token))
        )
        commits = await asyncio.gather(
            *(
                db.complete_evaluation(lease, scores=[SCORE])
                for db in (self.store, self.peer)
            )
        )
        self.assertEqual(sum(commits), 1)
        self.assertFalse(await self.peer.retry_evaluation(lease))
        self.assertIsNone(await self.peer.renew_evaluation(lease))
        page = await self.peer.evaluations("support")
        self.assertEqual((page.pending, page.scored, page.errors), (9, 1, 0))

    async def test_completion_validates_against_stored_assignment_and_rolls_back(self):
        row = pending()
        assignment = EvaluationAssignment(
            metrics=(
                *row.assignment.metrics,
                AssignedMetric(metric="safety", version="1"),
            ),
            evidence=row.assignment.evidence,
        )
        await self.store.save_evaluation(
            row.model_copy(update={"assignment": assignment})
        )
        (lease,) = await self.store.claim_evaluations("support")
        failed = Score(metric="safety", version="1", status="error")
        for scores in (
            (),
            [SCORE],
            [SCORE, SCORE],
            [failed, SCORE.model_copy(update={"version": "3"})],
        ):
            with self.assertRaises(ValueError):
                await self.peer.complete_evaluation(lease, scores=scores)
        self.assertEqual((await self.store.evaluations("support")).pending, 1)
        tampered = replace(lease, result=row.model_copy(update={"reason": "modified"}))
        self.assertTrue(
            await self.peer.complete_evaluation(tampered, scores=[failed, SCORE])
        )
        page = await self.store.evaluations("support")
        self.assertEqual((page.pending, page.scored, page.errors), (0, 1, 1))
        (stored,) = page.items
        self.assertEqual(stored.reason, "audit")
        self.assertEqual(
            stored.scores, (SCORE.model_copy(update={"threshold": 0.8}), failed)
        )
        self.assertIsNone(stored.assignment)
        self.assertNotIn("private answer", stored.model_dump_json())

    async def test_lease_expiry_renewal_and_retry(self):
        await self.store.save_evaluation(pending())
        now = int(time.time())
        with patch("harnest._eval_jobs.time.time", return_value=now) as clock:
            (lease,) = await self.store.claim_evaluations("support", lease_seconds=2)
            self.assertEqual(lease.attempt, 1)
            clock.return_value += 1
            renewed = await self.store.renew_evaluation(lease, lease_seconds=5)
            self.assertEqual(renewed.expires_at, (now + 6) * 1000)
            clock.return_value += 2
            self.assertEqual(await self.peer.claim_evaluations("support"), ())
            clock.return_value += 3
            self.assertFalse(
                await self.store.complete_evaluation(renewed, scores=[SCORE])
            )
            self.assertIsNone(await self.store.renew_evaluation(lease))
            (replacement,) = await self.peer.claim_evaluations("support")
            self.assertEqual(replacement.attempt, 2)
            self.assertNotEqual(replacement.token, renewed.token)
            self.assertFalse(await self.store.retry_evaluation(renewed))
            self.assertTrue(
                await self.store.retry_evaluation(replacement, delay_seconds=5)
            )
            self.assertFalse(
                await self.store.complete_evaluation(replacement, scores=[SCORE])
            )
            self.assertEqual(await self.peer.claim_evaluations("support"), ())
            clock.return_value += 5
            (final,) = await self.peer.claim_evaluations("support")
            self.assertEqual(final.attempt, 3)

    async def test_lease_cannot_extend_retention(self):
        row = pending()
        await self.store.save_evaluation(row)
        expiry = row.completed_at // 1000 + 30 * 86400
        with patch("harnest._eval_jobs.time.time", return_value=expiry - 1) as clock:
            (lease,) = await self.peer.claim_evaluations("support")
            self.assertEqual(lease.expires_at, expiry * 1000)
            clock.return_value = expiry
            self.assertIsNone(await self.peer.renew_evaluation(lease))
            self.assertFalse(
                await self.store.complete_evaluation(lease, scores=[SCORE])
            )
            self.assertEqual(await self.store.claim_evaluations("support"), ())


class SQLiteJobs(DeferredJobs, unittest.IsolatedAsyncioTestCase):
    def database(self, namespace):
        if not hasattr(self, "path"):
            self.path = (
                Path(self.enterContext(tempfile.TemporaryDirectory())) / "jobs.db"
            )
        return SQLiteEvalStore(self.path, namespace=namespace)

    async def test_old_rows_migrate_without_losing_pending_work(self):
        row = pending(configuration=None, version=None)
        path = self.path.with_name("old.db")
        with closing(sqlite3.connect(path)) as db, db:
            db.executescript(_SCHEMA)
            db.execute(
                "INSERT INTO harnest_online VALUES(?,?,?,?,?,?,?,?,?,?,?,?)",
                (
                    self.namespace,
                    row.agent,
                    row.response_id,
                    row.completed_at,
                    row.revision,
                    row.reason,
                    row.mode,
                    1,
                    0,
                    0,
                    row.completed_at // 1000 + 86400,
                    row.model_dump_json(
                        exclude={
                            "configuration",
                            "policy_version",
                            "capture",
                            "occurrence_id",
                        }
                    ),
                ),
            )
        store = SQLiteEvalStore(path, namespace=self.namespace)
        self.addAsyncCleanup(store.close)
        await store.start()
        self.assertFalse(await store.save_evaluation(row))
        (claim,) = await store.claim_evaluations("support")
        self.assertEqual(claim.result, row)
        self.assertTrue(await store.complete_evaluation(claim, scores=[SCORE]))

    async def test_batch_query_count_and_audit(self):
        for n in range(10):
            await self.store.save_evaluation(pending(str(n)))
        statements = []
        connect = sqlite3.connect

        def traced(*args, **kwargs):
            db = connect(*args, **kwargs)
            db.set_trace_callback(statements.append)
            return db

        with patch("harnest._eval_jobs._AUDIT") as audit:
            with patch("sqlite3.connect", side_effect=traced):
                claims = await self.peer.claim_evaluations("support")
            self.assertEqual(len(claims), 10)
            self.assertEqual(sum("harnest_online" in sql for sql in statements), 1)
            with self.assertRaises(ValueError):
                await self.peer.complete_evaluation(claims[0], scores=[])
            audit.info.assert_called_once_with(
                "eval.job", operation="claim", trigger="evaluator", outcome="committed"
            )
            audit.warning.assert_called_once_with(
                "eval.job", operation="complete", trigger="evaluator", outcome="failed"
            )
            self.assertNotIn(claims[0].token, repr(audit.mock_calls))
            self.assertNotIn("private answer", repr(audit.mock_calls))


@unittest.skipUnless(
    os.environ.get("HARNEST_TEST_POSTGRES_DSN"), "set HARNEST_TEST_POSTGRES_DSN"
)
class PostgresJobs(DeferredJobs, unittest.IsolatedAsyncioTestCase):
    def database(self, namespace):
        return PostgresEvalStore(
            os.environ["HARNEST_TEST_POSTGRES_DSN"],
            namespace=namespace,
            pool_options={"min_size": 1, "max_size": 2},
        )

    async def asyncSetUp(self):
        await super().asyncSetUp()
        self.addAsyncCleanup(
            self.store._pool.execute,
            "DELETE FROM harnest_online WHERE space=$1",
            self.namespace,
        )

"""Exercise production selection, independent retention, SQL budgets and offline scoring."""

import asyncio
from dataclasses import replace
from datetime import datetime, timezone
import os
from pathlib import Path
import tempfile
import time
from types import SimpleNamespace
import unittest
from unittest.mock import AsyncMock, patch
from uuid import uuid4

from fastapi.testclient import TestClient

from harnest import evals
from harnest._eval_worker import WorkerGroup
from harnest._eval_scoring import selected
from harnest.evals import CaptureRecord, ToolActivity
from harnest.evals import (
    AssignedMetric,
    EvaluationAssignment,
    EvaluationDecision as Decision,
    EvaluationResult,
    Evidence,
    Judge,
    Metric,
    MetricScore,
    PostgresEvalStore,
    SQLiteEvalStore,
    evaluate_capture,
)
from harnest.extension_loader import ExtensionDiscoveryError, discover_extensions
from harnest.neutral_runtime import create_neutral_app
from harnest.runtime_auth import AuthPrincipal
from test_neutral_runtime import ApprovalDriver, FakeDriver
from _session_store_fixture import write_session_store


def captured():
    return CaptureRecord(
        "turn",
        datetime.now(timezone.utc).isoformat(),
        "support",
        "response",
        ("rule",),
        "completed",
        "private input",
        "private answer",
        (ToolActivity("pay", {"secret": 1}, True, True),),
        conversation_id="key",
    )


def summary(name="turn"):
    return EvaluationResult(
        agent="support",
        response_id=name,
        revision="v1",
        completed_at=int(time.time() * 1000),
        outcome="completed",
        elapsed_ms=1,
        total_tokens=None,
        tool_count=0,
        tool_error=False,
        mode="sample",
        reason="baseline",
        selected=False,
    )


class SQLContract:
    async def asyncSetUp(self):
        self.namespace = "test_" + uuid4().hex
        self.store = self.database(self.namespace)
        await self.store.start()
        self.addAsyncCleanup(self.store.close)
        self.peer = self.database(self.namespace)
        await self.peer.start()
        self.addAsyncCleanup(self.peer.close)

    async def test_pending_assignment_is_atomic_filterable_and_versioned(self):
        """Read pending work from another connection without replay or duplicate rows."""
        assignment = EvaluationAssignment(
            metrics=(AssignedMetric(metric="helpful", version="2"),),
            evidence=Evidence("sanitized", "approved"),
        )
        row = summary().model_copy(update={"mode": "defer", "assignment": assignment, "selected": True})
        self.assertTrue(await self.store.save_evaluation(row))
        self.assertFalse(await self.peer.save_evaluation(row))
        await self.store.save_evaluation(summary("skipped"))
        page = await self.peer.evaluations("support", mode="defer")
        self.assertEqual(page.items, (row,))
        self.assertEqual((page.eligible, page.pending, page.selected, page.scored, page.errors), (1, 1, 1, 0, 0))
        self.assertEqual((await self.peer.evaluations("support", mode="skip")).pending, 0)
        self.assertEqual((await self.peer.evaluations("other", mode="defer")).items, ())

    async def test_capture_only_conversation_retention_and_scoring(self):
        first = captured()
        last = replace(
            first,
            id="z",
            content="redacted",
            input_text="approved",
            output_text="sanitized",
            tool_calls=(),
        )
        for item in (
            first,
            last,
            replace(first, id="other", conversation_id="elsewhere"),
        ):
            await self.store.append(item)
        self.assertEqual(len(await self.peer.list()), 3)
        (start,) = await self.peer.conversation("key", limit=1)
        self.assertEqual(start.input_text, "")
        self.assertIsNone(start.tool_calls[0].arguments)
        self.assertEqual(await self.peer.conversation("key", after=start), [last])
        (score,) = await evaluate_capture(start, metrics=["tool_success"])
        self.assertEqual(score.score, 0)
        metric = Metric(
            "text",
            lambda e: (
                float(e.evidence.output_text == "sanitized") if e.evidence else None
            ),
        )
        self.assertIsNone((await evaluate_capture(last, metrics=[metric]))[0].score)
        self.assertEqual(
            (await evaluate_capture(last, metrics=[metric], project=lambda e: e))[
                0
            ].score,
            1,
        )
        self.assertEqual((await self.peer.evaluations("support")).eligible, 0)
        with patch(
            "harnest._eval_database.time.time", return_value=time.time() + 31 * 86400
        ):
            self.assertEqual(await self.store.list(), [])

    async def test_shared_budgets_and_scoped_result_pages(self):
        calls = await asyncio.gather(
            *(db.reserve_call("support", 3, 1) for db in (self.store, self.peer))
        )
        self.assertEqual(sum(calls), 1)
        self.assertTrue(await self.peer.reserve_call("support", 4, 1))
        row = summary()
        writes = await asyncio.gather(
            *(db.save_evaluation(row) for db in (self.store, self.peer))
        )
        self.assertEqual(sum(writes), 1)
        await self.store.save_evaluation(row.model_copy(update={"response_id": "z"}))
        page = await self.peer.evaluations("support", limit=1, revision="v1")
        self.assertEqual(page.eligible, 2)
        self.assertEqual(page.items[0].response_id, "z")
        self.assertEqual(
            (await self.peer.evaluations("support", cursor=page.next_cursor)).items,
            (row,),
        )
        self.assertEqual((await self.peer.evaluations("another")).eligible, 0)
        self.assertEqual(
            (await self.peer.evaluations("support", reason="other")).eligible, 0
        )
        with patch(
            "harnest._eval_database.time.time", return_value=time.time() + 31 * 86400
        ):
            self.assertEqual((await self.peer.evaluations("support")).eligible, 0)


class SQLiteTests(SQLContract, unittest.IsolatedAsyncioTestCase):
    def database(self, namespace):
        if not hasattr(self, "path"):
            self.path = (
                Path(self.enterContext(tempfile.TemporaryDirectory())) / "eval.db"
            )
        return SQLiteEvalStore(self.path, namespace=namespace)

    async def test_page_query_count_and_namespace(self):
        import sqlite3

        other = self.database("another")
        for n in range(6):
            await self.store.save_evaluation(summary(str(n)))
        self.assertEqual((await other.evaluations("support")).eligible, 0)
        statements = []
        connect = sqlite3.connect

        def traced(*args, **kwargs):
            db = connect(*args, **kwargs)
            db.set_trace_callback(statements.append)
            return db

        with patch("sqlite3.connect", side_effect=traced):
            self.assertEqual(len((await self.store.evaluations("support")).items), 6)
        self.assertEqual(sum(s.startswith("SELECT") for s in statements), 2)

    async def test_judge_budget_missing_evidence_and_output_validation(self):
        with patch.dict(os.environ, OPENAI_BASE_URL="https://gateway.invalid/v1"):
            judge = Metric("answer", Judge("model", "quality"), version="2", threshold=0.8)
        record = replace(captured(), content="redacted")
        options = dict(
            metrics=[judge],
            project=lambda e: Evidence("safe", "reply"),
            store=self.store,
            max_calls_per_day=1,
        )
        with patch(
            "harnest._eval_scoring._judge", new_callable=AsyncMock, return_value=0.9
        ) as invoke:
            self.assertEqual(
                (await evaluate_capture(captured(), **options))[0].status,
                "missing_evidence",
            )
            self.assertEqual((await evaluate_capture(record, **options))[0].score, 0.9)
            self.assertEqual(
                (await evaluate_capture(record, **options))[0].status, "budget"
            )
            invoke.assert_awaited_once()
            self.assertEqual(invoke.await_args.args[1], Evidence("safe", "reply"))

        async def slow(event):
            await asyncio.sleep(1)

        metrics = [
            Metric("bad", lambda e: float("nan")),
            Metric("slow", slow),
            Metric("none", lambda e: None),
        ]
        values = await evaluate_capture(record, metrics=metrics, timeout_seconds=0.05)
        self.assertEqual(
            [item.status for item in values], ["error", "timeout", "unscored"]
        )


@unittest.skipUnless(
    os.environ.get("HARNEST_TEST_POSTGRES_DSN"), "set HARNEST_TEST_POSTGRES_DSN"
)
class PostgresTests(SQLContract, unittest.IsolatedAsyncioTestCase):
    def database(self, namespace):
        return PostgresEvalStore(
            os.environ["HARNEST_TEST_POSTGRES_DSN"],
            namespace=namespace,
            pool_options={"min_size": 1, "max_size": 3},
            setup_schema=not hasattr(self, "store"),
        )

    async def asyncSetUp(self):
        await super().asyncSetUp()
        for table in ("harnest_online", "harnest_captures", "harnest_judge_budget"):
            self.addAsyncCleanup(
                self.store._pool.execute,
                f"DELETE FROM {table} WHERE space=$1",
                self.namespace,
            )


class Auth:
    async def authenticate(self, connection):
        name = connection.headers.get("x-user", "alice")
        return AuthPrincipal(name, {"harnest:evals:review": name == "reviewer"})


class OnlineTests(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.store = SQLiteEvalStore(self.root / "data.db", namespace="test")
        self.driver = FakeDriver()

    def app(self, selector=None, *, capture=False, request_timeout=300, **policy):
        """Serve the test driver with independent evaluation and request deadlines."""
        listeners = []
        if selector:
            @evals.online(name="online", store="quality", **policy)
            def choose(event):
                return selector(event)

            listeners.append(SimpleNamespace(phase="eval_online", callback=choose))
        if capture:
            @evals.online(name="captures", store="quality", conversation_secret=b"a" * 32)
            def retain(event):
                return evals.capture(tool_calls=event.tool_calls, conversation_id=event.conversation_id)

            listeners.append(SimpleNamespace(phase="eval_online", callback=retain))

        # Local selector probes close over test state. Exercise the real IPC path in DiscoveryTests.
        self.group = WorkerGroup([listener.callback for listener in listeners], {"quality": self.store})
        self.group.start = lambda: None
        with patch("harnest._eval_online_runtime.ProcessDispatcher", return_value=self.group):
            return create_neutral_app(
                self.driver,
                request_timeout=request_timeout,
                lifecycle_extensions=listeners,
                custom_stores={"quality": self.store},
                authenticator=Auth(),
                playground_enabled=False,
                live_enabled=True,
            )

    def test_discovery_and_invalid_settings(self):
        write_session_store(self.root)
        tree = self.root / "lifecycle"
        code = """from harnest import evals
@evals.online(name="test", store="quality")
def first(event): return None
"""
        file = tree / "evals_improvement.py"
        file.write_text(code)
        with self.assertRaisesRegex(ExtensionDiscoveryError, "storage.custom"):
            discover_extensions(tree, framework="adk")
        (tree / "quality.py").write_text(f"""from harnest import lifecycle
from harnest.evals import SQLiteEvalStore
@lifecycle.storage.custom("quality")
def database(): return SQLiteEvalStore({str(self.root / "db")!r},namespace="prod")
""")
        config = discover_extensions(tree, framework="adk")
        self.assertIn("eval_online", [item.phase for item in config.listeners])
        file.write_text(code + code.replace("def first", "def second"))
        with self.assertRaisesRegex(ExtensionDiscoveryError, "duplicate online evaluation"):
            discover_extensions(tree, framework="adk")
        file.write_text(code)
        file.rename(tree / "quality_checks.py")
        self.assertIn("eval_online", [item.phase for item in discover_extensions(tree, framework="adk").listeners])
        with patch.dict(os.environ, OPENAI_BASE_URL="https://gateway.invalid/v1"):
            judge = Judge("model", "rubric")
        for kw in (
            dict(queue_size=0),
            dict(metrics=[Metric("rubric", judge)]),
            dict(metrics=[Metric("completed", lambda e: 0)]),
        ):
            with self.assertRaises(ValueError):
                evals.online(name="test", store="quality", **kw)

    def test_deterministic_selection(self):
        for rate in (True, -0.1, 1.1, float("nan")):
            with self.assertRaises(ValueError):
                Decision.sample(rate=rate, metrics=["completed"])
        for rate in (0, 0.5, 1):
            rule = Decision.sample(rate=rate, metrics=["completed"])
            values = [selected("agent", str(i), rule) for i in range(100)]
            self.assertEqual(
                values, [selected("agent", str(i), rule) for i in range(100)]
            )
            self.assertAlmostEqual(sum(values), 100 * rate, delta=20)

    def test_defer_validation(self):
        """Bound external assignments and reject ambiguous or unsafe declarations."""
        for metrics in ([], "name", ["a", "a"], ["bad name"], {"a": ""}, [f"m{i}" for i in range(65)]):
            with self.subTest(metrics=metrics), self.assertRaises((TypeError, ValueError)):
                Decision.defer(metrics=metrics)
        with self.assertRaises(ValueError):
            evals.online(name="test", store="quality", conversation_secret=b"short")
        with self.assertRaises(ValueError):
            Decision("rule", ("completed",), "test", retain_evidence=True)
        with self.assertRaises(TypeError):
            Decision.defer(metrics=["a"], retain_evidence="true")

    def test_defer_without_scoring_or_retaining_text(self):
        """Select both an external check and registered metrics without judging or exporting."""
        check = AsyncMock(return_value=1)
        local = Judge.function("accuracy", check, version="3")
        metrics = [Metric.from_judge(local, threshold=0.8)]
        app = self.app(
            lambda event: Decision.defer(metrics=["accuracy", "helpful", "completed"], reason="audit"),
            metrics=metrics, project=lambda evidence: evidence, max_calls_per_day=1,
        )
        with (
            patch.object(self.store, "reserve_call", new_callable=AsyncMock) as reserve,
            patch("harnest._eval_worker.scores", new_callable=AsyncMock) as score,
            patch("harnest._eval_exports.OnlineExports.publish") as publish,
            TestClient(app) as client,
        ):
            response = client.post("/responses", json={"input": "private"}).json()
        check.assert_not_awaited()
        reserve.assert_not_awaited()
        score.assert_not_awaited()
        publish.assert_not_called()
        page = asyncio.run(self.store.evaluations("fake-agent", mode="defer"))
        row, = page.items
        self.assertEqual((row.response_id, row.reason, row.scores), (response["id"], "audit", ()))
        self.assertEqual(row.assignment.status, "pending")
        self.assertIsNone(row.assignment.conversation_id)
        self.assertIsNone(row.assignment.evidence)
        self.assertNotIn("private", row.model_dump_json())
        self.assertEqual([(m.metric, m.version, m.threshold) for m in row.assignment.metrics],
                         [("accuracy", "3", 0.8), ("helpful", "1", None), ("completed", "1", 1)])
        self.assertEqual(asyncio.run(self.store.list()), [])

    def test_deferred_external_metrics_keep_only_explicit_projection_in_store(self):
        """Allow store readers to receive approved evidence while keeping review content-free."""
        def choose(event):
            return Decision.defer(metrics={"external": "2026.1"}, retain_evidence=True)

        app = self.app(choose, project=lambda text: Evidence("approved-input", "approved-output"),
                       capture=True, conversation_secret=b"a" * 32)
        with TestClient(app) as client:
            first = client.post("/responses", json={"input": "private"}).json()
            client.post("/responses", json={"input": "again", "sessionId": first["sessionId"]}).raise_for_status()
            path = "/evaluations/online?mode=defer"
            self.assertEqual(client.get(path).status_code, 403)
            for _ in range(80):
                review = client.get(path, headers={"x-user": "reviewer"})
                if review.json()["pending"] == 2:
                    break
                time.sleep(0.025)
            self.assertEqual(review.json()["pending"], 2)
            assignment = review.json()["items"][0]["assignment"]
            self.assertEqual(assignment["metrics"][0]["version"], "2026.1")
            self.assertNotIn("evidence", assignment)
            self.assertNotIn("approved", review.text)
        rows = asyncio.run(self.store.evaluations("fake-agent", mode="defer")).items
        captures = asyncio.run(self.store.list())
        self.assertEqual({row.assignment.conversation_id for row in rows}, {captures[0].conversation_id})
        self.assertIsNotNone(captures[0].conversation_id)
        self.assertEqual(rows[0].assignment.evidence, Evidence("approved-input", "approved-output"))
        for secret in ("private", first["sessionId"], "alice"):
            self.assertNotIn(secret, rows[0].model_dump_json())

    def test_mixed_selector_requires_no_scorer_for_external_checks(self):
        """Only deferred checks may reference metrics that run outside this service."""
        decisions = {
            "later": Decision.defer(metrics=["external"], retain_evidence=True),
            "invalid": Decision.evaluate(metrics=["external"]),
            "now": Decision.evaluate(metrics=["completed"]),
        }

        def select(event):
            return decisions[event.metadata["action"]]

        with TestClient(self.app(select, metadata_keys=["action"])) as client:
            for action in decisions:
                client.post("/responses", json={"input": "question", "metadata": {"action": action}}).raise_for_status()
        page = asyncio.run(self.store.evaluations("fake-agent"))
        self.assertEqual((page.eligible, page.selected, page.pending, page.scored, page.errors), (2, 2, 1, 1, 0))
        pending = next(row for row in page.items if row.mode == "defer")
        self.assertIsNone(pending.assignment.evidence)

    def test_timeout_keeps_selection_facts_without_retaining_input(self):
        """A timed-out driver cannot supply the selector's conversation or metadata."""
        def choose(event):
            if event.transport == "response" and event.metadata == {"review": True}:
                return Decision.defer(metrics=["quality"], retain_evidence=True)
            return Decision.skip()

        async def stall(request):
            await asyncio.Event().wait()

        app = self.app(
            choose, request_timeout=0.2, metadata_keys=("review",),
            conversation_secret=b"a" * 32, project=lambda text: Evidence("safe", "safe"),
        )
        data = {"input": "private", "metadata": {"review": True, "other": "private"}}
        with TestClient(app) as client:
            first = client.post("/responses", json=data).json()
            with patch.object(self.driver, "invoke", new=stall):
                failed = client.post("/responses", json={**data, "sessionId": first["sessionId"]})
                self.assertEqual(failed.status_code, 504)
        page = asyncio.run(self.store.evaluations("fake-agent", mode="defer"))
        self.assertEqual((page.pending, page.scored), (2, 0))
        turns = {row.outcome: row.assignment for row in page.items}
        self.assertIsNotNone(turns["completed"].conversation_id)
        self.assertEqual(turns["failed"].conversation_id, turns["completed"].conversation_id)
        self.assertIsNone(turns["failed"].evidence)
        self.assertNotIn("private", page.model_dump_json())

    def test_capture_only_and_grouped_conversations(self):
        with TestClient(self.app(capture=True)) as client:
            self.assertIn(
                "onlineEvaluations", client.get("/agent").json()["endpoints"]
            )
            first = client.post("/responses", json={"input": "question"}).json()
            client.post(
                "/responses", json={"input": "again", "sessionId": first["sessionId"]}
            ).raise_for_status()
            client.post("/responses", json={"input": "new"}).raise_for_status()
        items = asyncio.run(self.store.list())
        self.assertEqual(len({item.conversation_id for item in items}), 2)
        self.assertEqual(len(items), 3)
        self.assertNotIn("question", str(items))
        self.assertFalse(asyncio.run(self.store.evaluations("fake-agent")).eligible)

    def test_combined_review_and_privacy(self):
        seen = []

        def choose(event):
            seen.append(event)
            return (
                Decision.evaluate(metrics=["calls"], reason="echo")
                if event.used_tool("echo")
                else Decision.skip()
            )

        def metric(event):
            self.assertIsNone(event.tool_calls[0].arguments)
            self.assertIsNone(event.evidence)
            return MetricScore(0.75, "private")

        app = self.app(
            choose,
            capture=True,
            metadata_keys=["tier"],
            metrics=[Metric("calls", metric, threshold=0.8)],
        )
        with TestClient(app) as client:
            result = client.post(
                "/responses",
                json={
                    "input": "private",
                    "metadata": {"tier": "top", "private": "hidden"},
                },
            ).json()
            path = "/evaluations/online"
            self.assertEqual(client.get(path).status_code, 403)
            client.headers.update({"x-user": "reviewer"})
            self.assertEqual(client.head(path).status_code, 204)
            for _ in range(80):
                page = client.get(path)
                if page.json()["scored"]:
                    break
                time.sleep(0.025)
            self.assertNotIn("private", page.text)
            self.assertEqual(page.headers["cache-control"], "no-store")
            (row,) = page.json()["items"]
            self.assertEqual(row["response_id"], result["id"])
            self.assertEqual(row["scores"][0]["score"], 0.75)
        self.assertEqual(dict(seen[0].metadata), {"tier": "top"})
        self.assertEqual(len(asyncio.run(self.store.list())), 1)

    def test_terminal_only_and_no_replay(self):
        async def rule(event):
            return Decision.evaluate(metrics=["completed"])

        self.driver = ApprovalDriver()
        with TestClient(self.app(rule)) as client:
            pending = client.post("/responses", json={"input": "prompt"}).json()
            self.assertEqual(
                asyncio.run(self.store.evaluations("fake-agent")).eligible, 0
            )
            client.post(
                "/approvals/" + pending["requiredAction"]["id"],
                json={"decision": "approve"},
            ).raise_for_status()
            client.get(
                "/responses/" + pending["id"],
                params={"sessionId": pending["sessionId"]},
            ).raise_for_status()
        result = asyncio.run(self.store.evaluations("fake-agent"))
        self.assertEqual((result.eligible, result.scored), (1, 1))
        self.assertEqual(result.items[0].response_id, pending["id"])

    def test_stream_and_live(self):
        """Keep the initiating transport available to the selector on each stream."""
        transports = []

        def select(event):
            transports.append(event.transport)
            return Decision.sample(rate=0, metrics=["completed"])

        with TestClient(self.app(select)) as client:
            client.post(
                "/responses", json={"input": "hello", "stream": True}
            ).raise_for_status()
            with client.websocket_connect("/live") as socket:
                socket.send_json({"type": "connect"})
                socket.receive_json()
                socket.send_json(
                    {"type": "response.create", "requestId": "1", "input": "test"}
                )
                while socket.receive_json()["type"] != "response.completed":
                    pass
                socket.send_json({"type": "session.close"})
        result = asyncio.run(self.store.evaluations("fake-agent"))
        self.assertEqual((result.eligible, result.selected), (0, 0))
        self.assertCountEqual(transports, ["stream", "live"])
        self.assertEqual(asyncio.run(self.store.list()), [])

    def test_projection_failure_closed(self):
        def broken(text):
            raise ValueError("private")

        with TestClient(
            self.app(lambda e: Decision.evaluate(metrics=["completed"]), project=broken)
        ) as client:
            self.assertEqual(
                client.post("/responses", json={"input": "private"}).json()[
                    "outputText"
                ],
                "hello",
            )
        result = asyncio.run(self.store.evaluations("fake-agent"))
        self.assertEqual(self.group.workers[0].failed, 1)
        self.assertFalse(result.items)
        self.assertEqual(result.selected, 0)

    def test_selection_is_independent_of_capture_and_survives_bad_rules(self):
        def choose(event):
            if event.metadata.get("sensitive"):
                return Decision.skip(reason="sensitive")
            return Decision.evaluate(metrics=["unknown"])

        with TestClient(
            self.app(choose, capture=True, metadata_keys=["sensitive"])
        ) as client:
            for flag in (True, False):
                client.post(
                    "/responses",
                    json={"input": "prompt", "metadata": {"sensitive": flag}},
                ).raise_for_status()
        page = asyncio.run(self.store.evaluations("fake-agent"))
        worker = self.group.workers[0]
        self.assertEqual((worker.failed, worker.skipped), (1, 1))
        self.assertEqual((page.selected, page.eligible), (0, 0))
        self.assertEqual(len(asyncio.run(self.store.list())), 2)

    def test_saturation_never_waits_for_judge_or_replays_agent(self):
        import threading

        started = threading.Event()
        release = threading.Event()

        def blocked(event):
            started.set()
            release.wait(4)
            return 1.0

        def select(event):
            return Decision.evaluate(metrics=["slow"])

        with TestClient(
            self.app(
                select, queue_size=1, concurrency=1, metrics=[Metric("slow", blocked)]
            )
        ) as client:
            try:
                client.post("/responses", json={"input": "1"}).raise_for_status()
                self.assertTrue(started.wait(2))
                for value in ("2", "3"):
                    self.assertEqual(
                        client.post("/responses", json={"input": value}).json()[
                            "outputText"
                        ],
                        "hello",
                    )
                response = client.get(
                    "/evaluations/online", headers={"x-user": "reviewer"}
                )
                self.assertEqual(response.headers["X-Harnest-Online-Dropped"], "1")
            finally:
                release.set()
        self.assertEqual(len(self.driver.invocations), 3)
        self.assertEqual(asyncio.run(self.store.evaluations("fake-agent")).scored, 2)

    def test_model_transport_sees_only_projected_text(self):
        import sys

        message = SimpleNamespace(content="0.75")
        invoke = AsyncMock(
            return_value=SimpleNamespace(choices=[SimpleNamespace(message=message)])
        )
        with patch.dict(os.environ, OPENAI_MODEL="team/judge", OPENAI_BASE_URL="https://gateway.invalid/v1"):
            judge = Metric("quality", Judge(rubric="Rate relevance"), version="2", threshold=0.8)

        def select(event):
            self.assertEqual(event.evidence, Evidence("filtered", "safe reply"))
            return Decision.evaluate(metrics=["quality"])

        app = self.app(
            select,
            metrics=[judge],
            max_calls_per_day=1,
            project=lambda e: Evidence("filtered", "safe reply"),
        )
        with (
            patch.dict(sys.modules, {"litellm": SimpleNamespace(acompletion=invoke)}),
            TestClient(app) as client,
        ):
            client.post(
                "/responses", json={"input": "sensitive prompt"}
            ).raise_for_status()
        invoke.assert_awaited_once()
        arguments = invoke.await_args.kwargs
        self.assertEqual(arguments["model"], "openai/team/judge")
        self.assertEqual(arguments["api_base"], "https://gateway.invalid/v1")
        self.assertNotIn("sensitive prompt", str(arguments))
        self.assertIn("safe reply", str(arguments))
        self.assertNotIn("tools", arguments)
        self.assertEqual(arguments["num_retries"], 0)
        result = asyncio.run(self.store.evaluations("fake-agent"))
        self.assertEqual(result.items[0].scores[0].score, 0.75)

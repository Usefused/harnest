"""Exercise production policy isolation, dynamic registry attribution and capture storage."""

import asyncio
from dataclasses import replace
from datetime import datetime, timedelta, timezone
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import patch

from fastapi.testclient import TestClient

from harnest import evals
from harnest._eval_components import production_driver
from harnest._eval_handoff import Frame, Origin, tool_events
from harnest._tool_call import active_observations
from harnest._eval_worker import Turn, WorkerGroup, _tool_activity
from harnest.evals import (
    CaptureRecord,
    LocalCaptureStore,
    ToolActivity,
    default_redactor,
    redact_text,
)
from harnest.extension_loader import discover_extensions
from harnest.neutral_runtime import create_neutral_app
from test_neutral_runtime import FakeDriver
from test_eval_online import Auth
from _session_store_fixture import write_session_store


STORAGE = """
import json
import os
from pathlib import Path
from harnest import evals, lifecycle

root = Path(__file__).parents[2]

class Connector:
    async def start(self): pass
    async def close(self): pass
    def save_evaluation(self, record):
        (root / record.id).write_text(json.dumps(dict(record.to_json(), pid=os.getpid())))
    def resolve(self, call):
        if not (root / 'registry').exists():
            return None
        if call.client == (root / 'registry').read_text():
            return evals.RegistryEntry("billing", "refund", ("payments.refund",), revision="v2")

@lifecycle.storage.custom("archive")
def connector(): return Connector()

@lifecycle.storage.custom("quality")
def database(): return evals.SQLiteEvalStore(root / 'quality.sqlite', namespace='tests')

"""

POLICIES = (
    STORAGE
    + """
@evals.online(store="archive", registry="archive", capture_session_id=True, metadata_keys=("tier",))
def archive(event: evals.Event):
    matches = [call for call in event.mcp_calls if "payments.refund" in call.labels]
    if not matches:
        (root / 'skipped').touch()
        return None
    return evals.defer(metrics=["review"], capture={
        "trace_id": event.trace_id, "session_id": event.session_id, "user_id": event.user_id,
        "refunds": matches, "metadata": event.metadata,
    })

@evals.online(store="quality")
async def quality(event):
    return evals.evaluate(metrics=["tool_success"])

@evals.on_tool_call(store="quality", capture_session_id=True)
async def calls(call: evals.ToolCall):
    if call.client:
        return evals.capture(call=call, tool=call.name, duration=call.duration_ms, trace_id=call.trace_id)

@evals.online(store="quality")
def broken(event):
    raise RuntimeError("sensitive")
"""
)


class MixedDriver(FakeDriver):
    async def invoke(self, request):
        """Exercise the same observer as the portable managed tool boundary."""
        observer = active_observations()
        for client in (None, "gateway", "unrelated"):
            observer.begin("refund", client=client).finish("committed", True)
        return await super().invoke(request)


class DiscoveryTests(unittest.TestCase):
    def test_full_forwarding_drains_each_response_once(self) -> None:
        """Preserve correlation and structural tool facts through the real pipe."""
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        write_session_store(root)
        tree = root / "lifecycle"
        (tree / "quality").mkdir()
        (tree / "quality" / "check.py").write_text(
            STORAGE
            + """
@evals.online(store="archive", sample_rate=1, metadata_keys=("index",), concurrency=1)
def check(event):
    (tool,) = event.tool_calls
    assert tool.arguments is None and tool.result is None and event.evidence is None
    return evals.capture(metadata=event.metadata, tool=tool.name)
"""
        )
        config = discover_extensions(tree, framework="adk")
        app = create_neutral_app(
            FakeDriver(),
            lifecycle_extensions=config.listeners,
            custom_stores=config.storage_registry.custom,
            playground_enabled=False,
        )
        expected = {}
        with TestClient(app) as client:
            for index in range(32):
                response = client.post(
                    "/responses",
                    json={"input": "private", "metadata": {"index": index, "omit": "secret"}},
                )
                response.raise_for_status()
                expected[response.json()["id"]] = {"metadata": {"index": index}, "tool": "echo"}
        # The lifespan drain must deliver the last pending frames without a sleep.
        records = [
            json.loads(path.read_text()) for path in root.iterdir() if len(path.name) == 64
        ]
        self.assertEqual(len(records), 32)
        self.assertEqual({r["response_id"]: r["capture"] for r in records}, expected)

    def test_dynamic_registry_and_isolated_delivery(self):
        """An updated registry can select a call on the same running agent and process."""
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        write_session_store(root)
        tree = root / "lifecycle"
        (tree / "quality").mkdir()
        (tree / "quality" / "review.py").write_text(POLICIES)
        config = discover_extensions(tree, framework="adk")
        stores = config.storage_registry.custom
        driver = MixedDriver()
        app = create_neutral_app(
            driver,
            lifecycle_extensions=config.listeners,
            custom_stores=stores,
            authenticator=Auth(),
            playground_enabled=False,
        )
        with (
            patch(
                "harnest._eval_online_runtime.trace_ids",
                return_value=("a" * 32, "b" * 16),
            ),
            TestClient(app) as client,
        ):
            for index in range(2):
                if index:
                    (root / "registry").write_text("gateway")
                response = client.post(
                    "/responses",
                    json={"input": "private", "metadata": {"tier": 1, "x": "secret"}},
                )
                self.assertEqual(response.json()["outputText"], "hello")
                for _ in range(150):
                    page = asyncio.run(stores["quality"].evaluations("fake-agent"))
                    if page.eligible == (index + 1) * 3 and (root / "skipped").exists():
                        break
                    time.sleep(0.025)
                self.assertTrue((root / "skipped").exists())
                self.assertEqual(page.eligible, (index + 1) * 3)
                self.assertEqual((page.responses, page.scored), (index + 1, index + 1))
            page = client.get(
                "/evaluations/online?configuration=calls&policy_version=1",
                headers={"x-user": "reviewer"},
            )
            self.assertEqual(page.status_code, 200)
            self.assertEqual(page.json()["responses"], 2)
            self.assertEqual(len(page.json()["items"]), 4)
            self.assertNotIn("capture", page.json()["items"][0])
            self.assertNotIn("gateway", page.text)
            self.assertEqual(
                set(page.json()["configurations"]), {"quality", "calls", "broken"}
            )
        for row in asyncio.run(
            stores["quality"].evaluations("fake-agent", configuration="calls")
        ).items:
            self.assertEqual(row.capture["tool"], "refund")
            self.assertEqual(row.capture["trace_id"], "a" * 32)
            self.assertNotIn("session_id", row.capture["call"])
        archives = [
            json.loads(file.read_text())
            for file in root.iterdir()
            if len(file.name) == 64
        ]
        (record,) = archives
        self.assertNotEqual(record["pid"], os.getpid())
        self.assertEqual(record["response_id"], response.json()["id"])
        self.assertEqual(record["tool_count"], 1)
        data = record["capture"]
        self.assertEqual(data["session_id"], response.json()["sessionId"])
        self.assertEqual(data["trace_id"], "a" * 32)
        self.assertEqual(data["metadata"], {"tier": 1})
        self.assertNotIn("user_id", data)
        (call,) = data["refunds"]
        self.assertEqual(call["labels"], ["payments.refund"])
        self.assertEqual(
            (call["client"], call["server_id"], call["registry_revision"]),
            ("gateway", "billing", "v2"),
        )
        for private in ("private", "secret", "unrelated"):
            self.assertNotIn(private, str(record))
        self.assertEqual(len(driver.invocations), 2)

    def test_worker_restart(self):
        """Recover on the same server after a child failure without replaying a response."""
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        write_session_store(root)
        tree = root / "lifecycle"
        (tree / "quality").mkdir()
        (tree / "quality" / "restart.py").write_text(
            STORAGE
            + """
@evals.online(store="quality")
def restart(event):
    if not (root / 'crashed').exists():
        (root / 'crashed').touch()
        os._exit(2)
    return evals.evaluate(metrics=["completed"])

class Journal(Connector):
    async def start(self):
        with (root / 'starts').open('a') as file:
            print(os.getpid(), file=file)

@lifecycle.storage.custom("journal")
def tracker(): return Journal()

@evals.online(store="journal")
def witness(event): pass
"""
        )
        config = discover_extensions(tree, framework="adk")
        driver = FakeDriver()
        stores = config.storage_registry.custom
        app = create_neutral_app(
            driver,
            lifecycle_extensions=config.listeners,
            custom_stores=stores,
            playground_enabled=False,
        )
        with TestClient(app) as client:
            client.post("/responses", json={"input": "first"}).raise_for_status()
            starts = root / "starts"
            for _ in range(250):
                if starts.exists() and len(starts.read_text().splitlines()) >= 2:
                    break
                time.sleep(0.025)
            self.assertEqual(len(set(starts.read_text().splitlines())), 2)
            response = client.post("/responses", json={"input": "second"}).json()
        page = asyncio.run(stores["quality"].evaluations("fake-agent"))
        self.assertEqual([item.response_id for item in page.items], [response["id"]])
        self.assertEqual(len(driver.invocations), 2)

    def test_stalled_writer_does_not_block_serving_or_live_scoring(self):
        """A real child drops excess work while responses and another policy complete."""
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        write_session_store(root)
        tree = root / "lifecycle"
        (tree / "quality").mkdir()
        (tree / "quality" / "slow.py").write_text(
            STORAGE
            + """
import time

class SlowConnector(Connector):
    def save_evaluation(self, record):
        (root / 'entered').touch()
        for _ in range(500):
            if (root / 'release').exists():
                return
            time.sleep(0.01)
        (root / 'expired').touch()

@lifecycle.storage.custom("stalled")
def slow_store(): return SlowConnector()

@evals.online(store="stalled", queue_size=1, concurrency=1)
def slow(event):
    return evals.capture()

@evals.online(store="quality")
def fast(event):
    return evals.evaluate(metrics=["completed"])
"""
        )
        config = discover_extensions(tree, framework="adk")
        driver = FakeDriver()
        app = create_neutral_app(
            driver,
            lifecycle_extensions=config.listeners,
            authenticator=Auth(),
            custom_stores=config.storage_registry.custom,
            playground_enabled=False,
        )
        with TestClient(app) as client:
            try:
                client.post("/responses", json={"input": "first"}).raise_for_status()
                for _ in range(150):
                    if (root / "entered").exists():
                        break
                    time.sleep(0.02)
                self.assertTrue((root / "entered").exists())
                for index in range(4):
                    response = client.post("/responses", json={"input": str(index)})
                    self.assertEqual(response.json()["outputText"], "hello")
                for _ in range(100):
                    page = client.get(
                        "/evaluations/online", headers={"x-user": "reviewer"}
                    )
                    if page.headers["X-Harnest-Online-Persisted"] == "5":
                        break
                    time.sleep(0.02)
                self.assertEqual(page.json()["scored"], 5)
                self.assertEqual(page.headers["X-Harnest-Online-Dropped"], "3")
                self.assertEqual(len(driver.invocations), 5)
                self.assertFalse((root / "expired").exists())
            finally:
                (root / "release").touch()


class PolicyTests(unittest.IsolatedAsyncioTestCase):
    def test_plain_server_does_not_load_online_evaluation(self):
        """A fresh server must handle traffic without online evaluation dependencies."""
        probe = """
import sys
from fastapi.testclient import TestClient
from test_neutral_runtime import FakeDriver, create_neutral_app

with TestClient(create_neutral_app(FakeDriver(), playground_enabled=False)) as client:
    assert client.post("/responses", json={"input": "hello"}).status_code == 200
    assert "onlineEvaluations" not in client.get("/agent").json()["endpoints"]
    assert client.get("/evaluations/online").status_code == 404
loaded = {name for name in sys.modules if name.startswith("harnest._eval_")}
assert not loaded - {"harnest._eval_components", "harnest._eval_runner_config"}, loaded
"""
        result = subprocess.run(
            [sys.executable, "-c", probe], cwd=Path(__file__).parent,
            env={**os.environ, "HARNEST_EVAL_ONLINE": "on"}, capture_output=True, text=True,
        )
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_absent_registration_and_off_switch(self):
        """Avoid constructing a dispatcher or replacing the driver while disabled."""
        from types import SimpleNamespace

        driver = FakeDriver()
        with patch("harnest._eval_online_runtime.ProcessDispatcher") as dispatch:
            self.assertEqual(production_driver(driver, [], {}), (driver, None))
            with patch.dict(os.environ, HARNEST_EVAL_ONLINE="off"):
                self.assertEqual(
                    production_driver(
                        driver,
                        [SimpleNamespace(phase="eval_online", callback=None)],
                        {},
                    ),
                    (driver, None),
                )
            dispatch.assert_not_called()

    def test_policy_enabled_only_after_packaging(self):
        """An environment-dependent opt-in needs a rebuild if the worker was omitted."""
        from types import SimpleNamespace

        @evals.online(name="review", store="db")
        def review(event):
            return None

        listeners = [SimpleNamespace(phase="eval_online", callback=review)]
        with patch.dict(sys.modules, {"harnest._eval_capture_runtime": None}):
            with patch.dict(os.environ, HARNEST_EVAL_ONLINE="on"):
                with self.assertRaisesRegex(RuntimeError, "Recompile with an active"):
                    production_driver(FakeDriver(), listeners, {})

    def test_early_rejection_touches_no_trace_or_tool_facts(self):
        """A zero sample avoids projection, activation and handoff for both scopes."""
        from harnest._eval_online_runtime import OnlineRuntime

        @evals.online(name="zero", store="db", sample_rate=0)
        def reject(event):
            raise AssertionError()

        with (
            patch("harnest._eval_online_runtime.ProcessDispatcher") as dispatcher,
            patch("harnest._eval_online_runtime.trace_ids") as trace,
        ):
            runtime = OnlineRuntime("agent", [reject], {"db": object()})
            runtime.begin(
                "id",
                user_id="user",
                session_id="session",
                metadata={},
                transport="response",
            )
            runtime.finish("id", {"status": "completed"})
            dispatcher.return_value.offer.assert_not_called()
            trace.assert_not_called()

    def test_session_deletion_releases_only_the_owners_pending_observation(self) -> None:
        """Reuse receipt capacity without scoring deleted work or dropping another tenant."""
        from harnest._eval_online_runtime import OnlineRuntime
        from harnest.response_status import InMemoryResponseStatusStore

        @evals.online(name="review", store="db")
        def review(event):
            """Select every eligible response for this test."""
            return None

        with patch("harnest._eval_online_runtime.ProcessDispatcher") as dispatcher:
            online = OnlineRuntime("agent", [review], {"db": object()})
            receipts = InMemoryResponseStatusStore(online=online, max_responses=2)
            for user in ("alice", "bob"):
                receipts.begin(response_id=user, user_id=user, session_id="shared", metadata={})
            receipts.discard_session(user_id="alice", session_id="shared")
            receipts.begin(response_id="new", user_id="alice", session_id="shared", metadata={})
            # A delayed completion must have lost its original evaluation context.
            online.finish("alice", {"status": "completed"})
            dispatcher.return_value.offer.assert_not_called()
            self.assertEqual(
                receipts.get(response_id="bob", user_id="bob", session_id="shared")["status"],
                "in_progress",
            )
            online.finish("bob", {"status": "completed"})
            dispatcher.return_value.offer.assert_called_once()

    def test_shared_handoff_omits_unsampled_text(self):
        """A full-coverage peer does not increase a narrower policy's content access."""
        from types import SimpleNamespace
        from harnest._eval_online_runtime import OnlineRuntime

        @evals.online(name="full", store="db")
        def structural(event):
            return None

        @evals.online(
            name="sample", store="db", sample_rate=0.01, project=lambda value: value
        )
        def text(event):
            return None

        with (
            patch("harnest._eval_online_runtime.ProcessDispatcher") as dispatcher,
            patch("harnest._eval_online_runtime._sample", return_value=0.9),
        ):
            runtime = OnlineRuntime("agent", [structural, text], {"db": object()})
            runtime.begin(
                "id",
                user_id="user",
                session_id="session",
                metadata={},
                transport="response",
            )
            runtime.observe(SimpleNamespace(invocation_id="id", input="secret"), ())
            runtime.finish("id", {"status": "completed", "outputText": "secret"})
            dispatcher.return_value.offer.assert_called_once()
            self.assertIsNone(
                dispatcher.return_value.offer.call_args.args[0].evidence
            )

    def test_rule_sampling_and_disable(self):
        """Authored sampling overrides the environment while the off switch wins globally."""
        event = evals.Event(agent_name="agent", invocation_id="id", status="completed")
        with patch.dict(os.environ, HARNEST_EVAL_CAPTURE_SAMPLE_RATE="1"):
            self.assertTrue(event.capture_sample())
            self.assertFalse(event.capture_sample(0))
        with patch.dict(os.environ, HARNEST_EVAL_CAPTURE="off"):
            self.assertFalse(event.capture_enabled)
            self.assertFalse(event.capture_sample(1))

    def test_return_decisions_are_plain_callable_results(self):
        """Unit-test a customer's policy with no discovery, store, or running worker."""

        @evals.online(store="quality")
        def check(event: evals.Event):
            if event.failed:
                return evals.evaluate(
                    metrics=["completed"], capture={"trace_id": event.trace_id}
                )
            if (event.total_tokens or 0) > 10000:
                return evals.capture(model=event.model, tokens=event.total_tokens)
            if event.duration_ms and event.duration_ms > 5000:
                return evals.defer(metrics={"accuracy": "v2"})
            return None

        event = evals.Event(
            agent_name="agent", invocation_id="response", status="completed"
        )
        self.assertIsNone(check(event))
        failed = check(replace(event, status="failed", trace_id="abc"))
        self.assertEqual(
            (failed.metrics, failed.capture), (("completed",), {"trace_id": "abc"})
        )
        expensive = check(replace(event, model="model", total_tokens=15000))
        self.assertEqual(expensive.capture, {"model": "model", "tokens": 15000})
        self.assertEqual(check(replace(event, elapsed_ms=5600)).versions, ("v2",))
        self.assertTrue(event.sample(1))
        self.assertFalse(event.sample(0))
        self.assertEqual(event.sample(0.3), replace(event, elapsed_ms=300).sample(0.3))
        with self.assertRaises(ValueError):
            event.sample(1.1)

    def test_model_uses_reported_output_only(self):
        """An input metadata key cannot overwrite the last reported model."""
        from harnest._eval_online_runtime import _reported_model

        payload = {
            "metadata": {"model": "caller"},
            "output": [{"type": "message", "model": "other"}],
        }
        self.assertIsNone(_reported_model(payload))
        payload["output"].extend(
            [{"type": "agent_metadata", "model": name} for name in ("first", "last")]
        )
        self.assertEqual(_reported_model(payload), "last")

    def test_unapproved_capture_data_is_rejected(self):
        """A policy can only select authorized records, projected text and bounded JSON."""
        from harnest._eval_projection import project_capture

        event = evals.Event(
            agent_name="agent",
            invocation_id="response",
            status="completed",
            evidence=evals.Evidence("safe", "approved"),
            metadata={"tier": "gold"},
        )
        cyclic = []
        cyclic.append(cyclic)
        for fields in (
            {"session_id": "owner"},
            {"metadata": {"private": True}},
            {"evidence": evals.Evidence("other", "text")},
            {"unserializable": object()},
            {"tokens": float("nan")},
            {"tool_calls": [evals.ToolActivity("other")]},
            {"details": cyclic},
            {"long": "x" * 513},
            {"large": ["x" * 512] * 300},
        ):
            with (
                self.subTest(key=next(iter(fields))),
                self.assertRaises((ValueError, TypeError)),
            ):
                project_capture(fields, event, event)
        data, calls = project_capture(
            {"evidence": event.evidence, "details": {"tier": "gold"}}, event, event
        )
        self.assertEqual(calls, ())
        self.assertEqual(data["evidence"]["output_text"], "approved")

    async def test_captured_call_subset_gates_scoring_with_or_without_retention(self):
        """A failed unrelated tool does not affect the chosen tool's success metric."""
        first = evals.ToolObservation(
            "call.1", "refund", "committed", False, 10, True, 1, client="payments"
        )
        second = replace(
            first, id="call.2", outcome="failed", error=True, client="other"
        )
        seen = []

        def metric(event):
            seen.append((event.session_id, event.mcp_calls, event.tool_error))
            return 1.0

        @evals.online(
            store="db", capture_session_id=True, metrics=[evals.Metric("check", metric)]
        )
        async def refunds(event):
            return evals.evaluate(
                metrics=["check"],
                capture={
                    "session_id": event.session_id,
                    "refunds": [
                        call for call in event.mcp_calls if call.client == "payments"
                    ],
                },
            )

        turn = Turn(
            evals.Event(agent_name="a", invocation_id="turn", status="completed"),
            10,
            observations=(first, second),
            session="owner",
        )
        (worker,) = WorkerGroup([refunds], {"db": object()}).workers
        result = await worker.evaluate(turn)
        self.assertEqual(result.capture["session_id"], "owner")
        self.assertEqual(result.tool_count, 1)
        self.assertNotIn("other", result.model_dump_json())
        with patch.dict(os.environ, HARNEST_EVAL_CAPTURE="off"):
            unretained = await worker.evaluate(turn)
        self.assertIsNone(unretained.capture)
        self.assertEqual(seen, [(None, (first,), False)] * 2)
        await worker.close()

    def test_orphan_and_idless_tool_results(self):
        """An unrelated explicit ID cannot hide another call's error."""
        tools = _tool_activity(
            tool_events(
                [
                    {"type": "tool_call", "name": "echo", "id": "one"},
                    {
                        "type": "tool_result",
                        "name": "echo",
                        "id": "two",
                        "status": "error",
                    },
                    {"type": "tool_result", "name": "echo", "output": {"value": 3}},
                ]
            )
        )
        self.assertEqual(
            [(item.name, item.error) for item in tools],
            [("echo", False), ("echo", True)],
        )

    async def test_tool_callback_receives_one_resolved_attempt(self):
        """Call policies see a single enriched call and can sample repeated occurrences."""

        class Catalog:
            def resolve(self, call):
                return evals.RegistryEntry("billing", "refund", ("payments.refund",))

        observed = []

        @evals.on_tool_call(store="db", registry="catalog", capture_user_id=True)
        def failures(call: evals.ToolCall):
            observed.append(call)
            if call.failed and "payments.refund" in call.labels:
                return evals.capture(
                    tool=call.name, duration=call.duration_ms, server=call.server_id
                )

        (worker,) = WorkerGroup(
            [failures], {"db": object(), "catalog": Catalog()}
        ).workers
        call = evals.ToolObservation(
            "call.1", "refund", "failed", True, 15, True, 10, client="gateway"
        )
        turn = Turn(
            evals.Event(agent_name="a", invocation_id="turn", status="failed"),
            completed=10,
            observations=(call,),
            occurrence=call.id,
            user="owner",
            session="secret",
        )
        result = await worker.evaluate(turn)
        self.assertEqual(
            result.capture, {"tool": "refund", "duration": 15, "server": "billing"}
        )
        self.assertEqual(result.occurrence_id, call.id)
        self.assertNotIn("owner", result.model_dump_json())
        (view,) = observed
        self.assertIsInstance(view, evals.ToolCall)
        self.assertEqual(view.user_id, "owner")
        self.assertIsNone(view.session_id)
        cohort = [replace(view, id=f"call.{n}").sample(0.5) for n in range(100)]
        self.assertEqual(set(cohort), {True, False})
        self.assertEqual(cohort[1], view.sample(0.5))
        await worker.close()

    async def test_forged_identity_rejected_and_custom_write_retried(self):
        """Reject unauthorized owner capture and preserve a write ID across transient retries."""
        attempts = []
        callbacks = []

        class Archive:
            async def save_evaluation(self, record):
                attempts.append(record.id)
                if len(attempts) == 1:
                    raise OSError()

        @evals.online(store="archive")
        def safe(event):
            callbacks.append(event.invocation_id)
            return evals.capture()

        @evals.online(store="archive")
        def invalid(event):
            return evals.capture(session_id="forged")

        group = WorkerGroup([safe, invalid], {"archive": Archive()})
        group.offer(Frame(Origin("agent", "one"), "completed", 10))
        await group.close()
        self.assertEqual(callbacks, ["one"])
        self.assertEqual(len(attempts), 2)
        self.assertEqual(len(set(attempts)), 1)
        self.assertEqual(group.workers[1].failed, 1)


class LocalCaptureStoreTests(unittest.TestCase):
    def record(self, captured_at, record_id="r1"):
        """Create an explicitly team-redacted record for persistence checks."""
        return CaptureRecord(
            id=record_id,
            captured_at=captured_at.isoformat(),
            agent_name="refunds",
            invocation_id="inv",
            reasons=("rule",),
            status="completed",
            input_text="hi",
            output_text="hello",
            tool_calls=(ToolActivity("refund", {"order": 1}, {"ok": True}),),
            content="redacted",
        )

    def test_omitted_content_is_removed_from_disk_and_readback(self):
        """The JSON boundary strips payloads even when callers bypass runtime capture."""
        record = replace(self.record(datetime.now(timezone.utc)), content="omitted")
        with tempfile.TemporaryDirectory() as directory:
            store = LocalCaptureStore(directory)

            async def scenario():
                """Persist and reload using the actual JSON Lines store."""
                await store.start()
                await store.append(record)
                return await store.list()

            (loaded,) = asyncio.run(scenario())
            serialized = json.loads(next(Path(directory).glob("*.jsonl")).read_text())
        self.assertEqual(loaded, default_redactor(record))
        self.assertEqual(serialized, loaded.to_json())
        self.assertEqual(serialized["content"], "omitted")
        self.assertEqual(serialized["inputText"], "")
        self.assertEqual(serialized["outputText"], "")
        self.assertIsNone(serialized["toolCalls"][0]["arguments"])
        self.assertIsNone(serialized["toolCalls"][0]["result"])
        self.assertNotIn("redacted", serialized)

    def test_missing_or_invalid_content_marker_cannot_retain_payloads(self):
        """Legacy heuristic markers never imply that a team redactor ran."""
        raw = self.record(datetime.now(timezone.utc)).to_json()
        raw.pop("content")
        raw["redacted"] = True
        loaded = CaptureRecord.from_json(raw)
        self.assertEqual(loaded.content, "omitted")
        self.assertEqual((loaded.input_text, loaded.output_text), ("", ""))
        self.assertEqual(loaded.tool_calls, (ToolActivity("refund"),))
        with self.assertRaisesRegex(ValueError, "content"):
            CaptureRecord.from_json(dict(raw, content="unknown"))

    def test_compatibility_helpers_omit_instead_of_guessing_personal_data(self):
        """Existing imports remain available without performing pattern detection."""
        record = self.record(datetime.now(timezone.utc))
        omitted = default_redactor(record)
        self.assertEqual(omitted.content, "omitted")
        self.assertEqual((omitted.input_text, omitted.output_text), ("", ""))
        self.assertEqual(omitted.tool_calls, (ToolActivity("refund"),))
        self.assertEqual(redact_text("ordinary prose, a name, or ana@example.com"), "")

    def test_round_trip_newest_first_and_since_filter(self):
        with tempfile.TemporaryDirectory() as directory:
            store = LocalCaptureStore(directory)
            now = datetime.now(timezone.utc)

            async def scenario():
                await store.start()
                await store.append(self.record(now - timedelta(minutes=5), "old"))
                await store.append(self.record(now, "new"))
                everything = await store.list()
                recent = await store.list(since=now - timedelta(minutes=1))
                return everything, recent

            everything, recent = asyncio.run(scenario())

        self.assertEqual([item.id for item in everything], ["new", "old"])
        self.assertEqual([item.id for item in recent], ["new"])
        self.assertEqual(everything[0].tool_calls[0].name, "refund")

    def test_retention_removes_old_day_files(self):
        with tempfile.TemporaryDirectory() as directory:
            stale = Path(directory) / "2000-01-01.jsonl"
            stale.write_text("{}\n", encoding="utf-8")

            asyncio.run(LocalCaptureStore(directory, retention_days=30).start())

            self.assertFalse(stale.exists())


if __name__ == "__main__":
    unittest.main()

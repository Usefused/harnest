"""Replay boundaries through native tool calls, queued tasks and compiled units."""

import asyncio
import os
from pathlib import Path
import tempfile
import time
from types import SimpleNamespace
import unittest
from unittest.mock import AsyncMock

from fastapi.testclient import TestClient

from harnest import durable
from harnest._durability_records import DurableRecords
from harnest._journal import Execution, execution
from harnest.bundle import compile_application
from harnest.compiled_units_bindings import UnitDescriptor, UnitInvoker, EffectApplier
from harnest.durability import MemoryDurabilityStore
from harnest.neutral_runtime import create_neutral_app
from harnest.runtime import _runtime_driver
from harnest.runtime_event_log import response_events_for
from harnest.runtime_task_store import ProviderTaskRuntimeManager
from harnest.task import MemoryTaskStore

from _crash_recovery import write_agent
import _subagent_fixture as fixture
from test_subagent import _write_agent, FRAMEWORKS
from test_task_store_runtime import application_for


def _client(root, framework):
    """Use SQLite journals with real managed framework drivers and offline models."""
    app = compile_application(root, entrypoint="agent:root_agent", framework=framework)
    api = create_neutral_app(
        _runtime_driver(app), playground_enabled=False, response_events=response_events_for(app)
    )
    return TestClient(api)


def _fixture(root, framework, *, child=False):
    """Exercise two different waits at stable positions in the same tool."""
    if child:
        _write_agent(root, framework)
        (root / "lifecycle/checkpoints.py").unlink()
    else:
        write_agent(root, framework)
        (root / "lifecycle/storage.py").write_text("""from harnest import lifecycle
from harnest.store import MemoryStore
@lifecycle.storage.sessions
def sessions(): return MemoryStore()
""")
        (root / "tools/charge.py").write_text(f'''from harnest import durable
from harnest.agent import tool
@tool
async def charge(topic: str) -> str:
    """Apply a side effect only once."""
    def stage():
        with open({str(root / "journal")!r}, "a") as stream:
            print("one", file=stream)
        return "charged"
    result = await durable.step("stage",stage)
    assert await durable.wait_for_signal("ready",timeout=30) == 123
    await durable.sleep(.05)
    return result
''')
    (root / "config.yaml").write_text(f"""spec:
  durability:
    store: sqlite
    path: {root}/data.db
    recovery: {{leaseSeconds: 2, maxAttempts: 2}}
""")


def _poll(client, body):
    """Bound observation time without retrying the submitted operation."""
    for _ in range(80):
        current = client.get(
            "/responses/" + body["id"], params={"sessionId": body["sessionId"]}
        ).json()
        if current.get("status") != "in_progress":
            return current
        time.sleep(0.05)
    return current


class NativeWaitTests(unittest.TestCase):
    """Check automatic suspension, owner isolation, and replay on both adapters."""

    def test_signal_timer_and_private_steps(self):
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                _fixture(root, framework)
                with _client(root, framework) as client:
                    body = client.post("/responses", json={"input": "charge"}).json()
                    self.assertEqual(body.get("status"), "in_progress", body)
                    path = "/responses/" + body["id"]
                    url = path + "/signals/ready"
                    data = {"payload": 123}
                    self.assertEqual(
                        client.post(url + "?sessionId=wrong", json=data).status_code, 404
                    )
                    self.assertEqual(client.post(url, json=data).status_code, 200)
                    self.assertEqual(client.post(url, json=data).status_code, 404)
                    final = _poll(client, body)
                    self.assertEqual(final.get("outputText"), "root saw: charged", final)
                    steps = client.get(
                        path + "/steps", params={"sessionId": body["sessionId"]}
                    ).json()["steps"]
                    self.assertEqual([s["name"] for s in steps], ["stage"])
                    self.assertEqual(set(steps[0]), {"name", "completedAt"})
                    self.assertEqual((root / "journal").read_text(), "one\n")

    def test_nested_client_output(self):
        """Repeat approval and typed client submission inside nested child sessions."""
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                _fixture(root, framework, child=True)
                with _client(root, framework) as client:
                    body = client.post("/responses", json={"input": "interact"}).json()
                    url = "/approvals/" + body["requiredAction"]["id"]
                    next_action = client.post(url, json={"decision": "approve"}).json()
                    self.assertIn("requiredAction", next_action, next_action)
                    action = next_action["requiredAction"]
                    self.assertEqual(action["type"], "client_tool")
                    url = "/client-tools/" + action["id"]
                    self.assertEqual(client.post(url, json={"output": {}}).status_code, 409)
                    output = {"output": {"text": "selected"}}
                    reply = client.post(url, json=output)
                    self.assertEqual(reply.status_code, 200, reply.text)
                    self.assertIn("selected", _poll(client, body)["outputText"])
                    self.assertEqual(client.post(url, json=output).status_code, 404)

    @unittest.skipUnless(
        os.getenv("HARNEST_TEST_POSTGRES_DSN"), "requires shared PostgreSQL sessions"
    )
    def test_replace_server_while_waiting(self):
        """Close every runtime resource and recompile before accepting the answer."""
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                _fixture(root, framework, child=True)
                (root / "lifecycle/sessions.py").write_text("""import os
from harnest import lifecycle
from harnest.store import PostgresStore
@lifecycle.storage.sessions
def sessions(): return PostgresStore(os.environ["HARNEST_TEST_POSTGRES_DSN"])
""")
                with _client(root, framework) as client:
                    body = client.post("/responses", json={"input": "approve"}).json()
                    identity = body["requiredAction"]["id"]
                with _client(root, framework) as client:
                    pending = _poll(client, body)
                    self.assertEqual(pending["requiredAction"]["id"], identity)
                    answer = client.post("/approvals/" + identity, json={"decision": "approve"})
                    self.assertEqual(answer.status_code, 200, answer.text)
                    final = _poll(client, body)
                    self.assertEqual(final.get("status"), "completed", final)

    def test_rejected_child_never_runs(self):
        """A denial ends the original response without replaying the protected tool."""
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as tmp:
                fixture.JOURNAL.clear()
                root = Path(tmp)
                _fixture(root, framework, child=True)
                with _client(root, framework) as client:
                    body = client.post("/responses", json={"input": "approve"}).json()
                    url = "/approvals/" + body["requiredAction"]["id"]
                    answer = client.post(url, json={"decision": "deny"})
                    self.assertEqual(answer.json()["status"], "denied")
                    self.assertEqual(_poll(client, body)["status"], "denied")
                    self.assertEqual(
                        client.post(url, json={"decision": "approve"}).status_code, 404
                    )
                    self.assertEqual(fixture.entries("approved_work"), [])

    def test_child_approval(self):
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as tmp:
                fixture.JOURNAL.clear()
                root = Path(tmp)
                _fixture(root, framework, child=True)
                with _client(root, framework) as client:
                    body = client.post("/responses", json={"input": "approve"}).json()
                    self.assertEqual(body.get("status"), "requires_action", body)
                    identity = body["requiredAction"]["id"]
                    self.assertTrue(identity.startswith("dur_"))
                    self.assertEqual(fixture.entries("approved_work"), [])
                    answer = client.post("/approvals/" + identity, json={"decision": "approve"})
                    self.assertEqual(answer.status_code, 200, answer.text)
                    final = _poll(client, body)
                    self.assertEqual(final.get("status"), "completed", final)
                    self.assertEqual(fixture.entries("approved_work"), [True])


class WorkerReplayTests(unittest.IsolatedAsyncioTestCase):
    """Exercise plain function replay without a session or model."""

    async def test_poll_during_approval_replay(self):
        """A consumed approval stays pollable before and after the owner resumes."""
        from harnest.checkpoint import PendingAction, RunScope
        from harnest.runtime_durable_actions import pending

        scope = RunScope("app", "user", "session", "response")
        action = PendingAction("human_approval", "dur_1", "approval")
        waiting = SimpleNamespace(status="waiting", pending_action=action)
        running = SimpleNamespace(status="running", pending_action=None)
        checkpoints = SimpleNamespace(get_run=AsyncMock(side_effect=[waiting, waiting, running, None]))
        alias = SimpleNamespace(value={"kind": "timer", "key": "key"})
        answered = SimpleNamespace(value={"session": "session", "run": "response", "payload": "approve"})
        records = SimpleNamespace(get_record=AsyncMock(side_effect=[alias, answered, None]))
        owner = SimpleNamespace(_application_id="app", _records=records, _checkpoints=checkpoints)
        coordinator = SimpleNamespace(external_continuations=SimpleNamespace(run_owner=owner))

        for stage in ("answered", "consumed", "running"):
            with self.subTest(stage=stage):
                result = await pending(coordinator, "user", "session", "response")
                checkpoints.get_run.assert_awaited_with(scope=scope)
                self.assertEqual(result["status"], "in_progress")
                self.assertNotIn("requiredAction", result)
        self.assertIsNone(await pending(coordinator, "user", "other", "response"))

    async def test_tool_and_model_recording_policy(self):
        """Record successes, skip fresh reads, and disable model recording by default."""
        from harnest.agent import tool
        from harnest._tool_call import tool_call_scope
        from harnest._journal import model_key, model_read, model_write

        app = SimpleNamespace(name="test")
        calls = []

        @tool
        async def charge() -> str:
            """Record a single attempt."""
            calls.append("charge")
            return "done"

        @tool(journal=False)
        async def balance() -> str:
            """Read a fresh balance."""
            calls.append("balance")
            return "done"

        records = DurableRecords(MemoryDurabilityStore())
        for attempt in range(2):
            with (
                execution(Execution(app, records, "user", "session", "run")),
                tool_call_scope("native"),
            ):
                self.assertEqual(await charge(), "done")
                self.assertEqual(await balance(), "done")
                app.journal_models = False
                self.assertIsNone(model_key("agent", "model", []))
                app.journal_models = True
                key = model_key("agent", "model", [])
                if not attempt:
                    await model_write(key, "agent", {"text": "stored"})
                self.assertEqual(await model_read(key), {"text": "stored"})
        self.assertEqual(calls, ["charge", "balance", "balance"])

    async def test_python_signal_is_owner_scoped(self):
        """Other principals cannot discover a task wait or submit a result."""
        import harnest
        from harnest._wake import Parked

        records = DurableRecords(MemoryDurabilityStore())
        app = SimpleNamespace(name="test")
        with execution(Execution(app, records, "user", "session", "job", task=True)):
            with self.assertRaises(Parked):
                await durable.wait_for_signal("answer")
        for user in ("foreign", "user"):
            with execution(Execution(app, records, user, "another", "caller", task=True)):
                accepted = await harnest.signal("job", "answer", 23)
            if user == "foreign":
                self.assertFalse(accepted)
            elif accepted:
                break
        self.assertTrue(accepted)
        with execution(Execution(app, records, "user", "another", "caller", task=True)):
            self.assertFalse(await harnest.signal("job", "answer", 24))

    async def test_cancelling_indefinite_wait_removes_signal(self):
        """A cancelled task must stop accepting answers even without a timeout."""
        import harnest

        async def deliver(value):
            """Wait for the account to become available."""
            return await durable.wait_for_signal("account")

        store = MemoryTaskStore()
        authored, app = application_for(deliver, store, max_retries=0)
        manager = ProviderTaskRuntimeManager(app)
        await manager.start()
        self.addAsyncCleanup(manager.close)
        handle = await authored.defer(value="unused")
        async with asyncio.timeout(3):
            while await handle.status() != "waiting":
                await asyncio.sleep(0.05)
        job = await store.get_task(application_id=app.name, job_id=handle.id)
        self.assertTrue(await handle.cancel())
        with execution(Execution(app, store.records, job.user_id, "other", "caller", task=True)):
            self.assertFalse(await harnest.signal(handle.id, "account", "late"))

    async def test_signal_claimed_before_task_suspends(self):
        """An early answer survives the running-to-waiting transition without a lease delay."""
        from harnest._wake import deliver

        async def respond(value):
            """Return the first signal received by this job."""
            return await durable.wait_for_signal(value)

        store = MemoryTaskStore()
        authored, app = application_for(respond, store, max_retries=0)
        suspend = store.suspend_task

        async def signal_first(job):
            """Force a competing worker to see the answer before the task is parked."""
            saved = await deliver(store.records, app.name, job.user_id, job.job_id, "ready", 42)
            self.assertIsNotNone(saved)
            await store.wake_tasks(app.name, time.time())
            await suspend(job)

        store.suspend_task = signal_first
        manager = ProviderTaskRuntimeManager(app)
        await manager.start()
        self.addAsyncCleanup(manager.close)
        handle = await authored.defer(value="ready")
        async with asyncio.timeout(0.85):
            while await handle.status() != "succeeded":
                await asyncio.sleep(0.01)
        self.assertEqual(await handle.result(), 42)

    async def test_wait_releases_attempt(self):
        seen = []

        async def deliver(value):
            """Append once even though the worker enters this task twice."""
            await durable.step("stage", seen.append, value)
            await durable.sleep(0.05)
            return value

        store = MemoryTaskStore()
        authored, app = application_for(deliver, store, max_retries=0)
        manager = ProviderTaskRuntimeManager(app)
        await manager.start()
        self.addAsyncCleanup(manager.close)
        handle = await authored.defer(value="done")
        async with asyncio.timeout(4):
            while await handle.status() not in {"failed", "succeeded"}:
                await asyncio.sleep(0.05)
        self.assertEqual(await handle.result(), "done")
        self.assertEqual(seen, ["done"])
        row = await store.get_task(application_id=app.name, job_id=handle.id)
        self.assertEqual(row.attempt, 1)

    async def test_timeout_fails_without_an_extra_retry(self):
        """The worker must interrupt a blocked async function on a tier-two timer."""

        async def deliver(value):
            """Exceed the short worker deadline."""
            await asyncio.sleep(2)
            return value

        store = MemoryTaskStore()
        authored, app = application_for(deliver, store, timeout=0.05, max_retries=0)
        manager = ProviderTaskRuntimeManager(app)
        await manager.start()
        self.addAsyncCleanup(manager.close)
        handle = await authored.defer(value="late")
        async with asyncio.timeout(2):
            while await handle.status() != "failed":
                await asyncio.sleep(0.05)

    async def test_priority_and_shared_limit(self):
        """A high priority queue takes the first slot while other keys remain runnable."""
        from harnest._record_work import RecordWork
        from harnest.durability import ClaimControls
        from test_task_store_redis import _job

        def lane(name, priority):
            controls = ClaimControls(concurrency_key="shared", priority=priority)
            return SimpleNamespace(
                name=name, queue="default", definition=SimpleNamespace(controls=controls)
            )

        store = RecordWork(
            DurableRecords(MemoryDurabilityStore()), [lane("high", 10), lane("low", 1)]
        )
        for name in ("low", "default", "high"):
            await store.enqueue_task(_job(name, task_name=name))
        claims = await store.claim_tasks(
            application_id="app", queues=("default",), now=12, lease_seconds=10, limit=3
        )
        self.assertEqual([row.job_id for row in claims], ["high", "default"])
        await store.finish_task(
            application_id="app",
            job_id="high",
            lease_token=claims[0].lease_token,
            now=13,
            status="completed",
        )
        (row,) = await store.claim_tasks(
            application_id="app", queues=("default",), now=14, lease_seconds=10
        )
        self.assertEqual(row.job_id, "low")

    async def test_compiled_unit_records_success_across_invokers(self):
        records = DurableRecords(MemoryDurabilityStore())
        runner = AsyncMock()
        runner.call.return_value = {"done": 23}
        descriptor = UnitDescriptor(
            "charge", "task", "Charge", {}, False, {"durable": True}, "tasks/charge.go", "go"
        )
        for _ in range(2):
            with execution(
                Execution(
                    SimpleNamespace(name="test"), records, "user", "session", "run", task=True
                )
            ):
                result = await UnitInvoker(runner, EffectApplier(), 10).invoke(
                    descriptor, {}, approvals=False
                )
                self.assertEqual(result, 23)
        runner.call.assert_awaited_once()

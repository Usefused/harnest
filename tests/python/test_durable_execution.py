"""Replay boundaries through native tool calls, queued tasks and compiled units."""

import asyncio
import json
import os
from pathlib import Path
import shutil
import sys
import tempfile
import time
from types import SimpleNamespace
from typing import Any
import unittest
from unittest.mock import AsyncMock

from fastapi.testclient import TestClient

from harnest import durable
from harnest._durability_records import DurableRecords
from harnest._journal import Execution, execution
from harnest.bundle import compile_application
from harnest.compiled_units_bindings import EffectApplier, UnitDescriptor, UnitInvoker, task_record
from harnest.durability import MemoryDurabilityStore
from harnest.neutral_runtime import create_neutral_app
from harnest.runtime import _runtime_driver
from harnest.runtime_event_log import response_events_for
from harnest.runtime_task_store import ProviderTaskRuntimeManager
from harnest.task import MemoryTaskStore

from harnest.runtime_contract import InvocationRequest
from _crash_recovery import write_agent, write_nested, _scripted_model_target
import _subagent_fixture as fixture
from test_subagent import _write_agent, FRAMEWORKS
from test_task_store_runtime import application_for


class NestedRecoveryTests(unittest.IsolatedAsyncioTestCase):
    """Test deployed child recovery without submitting another parent request."""

    async def test_only_the_interrupted_child_resumes(self) -> None:
        """A replacement process discovers child leases even with ephemeral root sessions."""
        for framework in FRAMEWORKS:
            for kind in ("graph", "agent", "runtime", "both"):
                with self.subTest(framework=framework, kind=kind), tempfile.TemporaryDirectory() as tmp:
                    root = Path(tmp)
                    write_nested(root, framework, kind)
                    await self.crash(root, framework)
                    await self.recover(root, framework, count=2 if kind == "both" else 1, dynamic=kind == "runtime")
                    entries = [line.split() for line in (root / "journal").read_text().splitlines()]
                    expected = ["parent", "prev", "step", "done"] if kind in {"graph", "both"} else ["parent", "step", "done"]
                    self.assertEqual([label for label, _, _ in entries], expected)
                    self.assertNotEqual(entries[-1][2], "parent")
                    self.assertEqual(len({row[2] for row in entries[1:]}), 1)

    @unittest.skipUnless("adk" in FRAMEWORKS, "ADK unavailable")
    async def test_native_transfer_recovers_the_child(self) -> None:
        """Native delegation must survive the loss of the plain lead agent."""
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            write_nested(root, "adk", "transfer")
            await self.crash(root, "adk")
            await self.recover(root, "adk")
            step, done = (root / "journal").read_text().splitlines()
            self.assertEqual(step.replace("step researcher", "done researcher"), done)

    @unittest.skipUnless("adk" in FRAMEWORKS, "ADK unavailable")
    async def test_runtime_parent_and_module_alias_share_one_child(self) -> None:
        """The plain intermediate agent and its imported child need only one recovery worker."""
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            write_nested(root, "adk", "runtime_transfer")
            await self.crash(root, "adk")
            await self.recover(root, "adk", dynamic=True)
            labels = [line.split()[0] for line in (root / "journal").read_text().splitlines()]
            self.assertEqual(labels, ["parent", "step", "done"])

    async def crash(self, root: Path, framework: str, *, scripted: bool = False) -> None:
        """Use a hard exit to skip all runtime teardown and lease release."""
        env = dict(os.environ)
        tests = Path(__file__).resolve().parent
        env["PYTHONPATH"] = os.pathsep.join((str(tests.parents[1] / "src"), str(tests), env.get("PYTHONPATH", "")))
        proc = await asyncio.create_subprocess_exec(
            sys.executable, "-c",
            "from _crash_recovery import invoke_nested, asyncio, Path, sys; "
            f"asyncio.run(invoke_nested(Path(sys.argv[1]), sys.argv[2], scripted={scripted}))",
            str(root), framework, "crash", env=env,
        )
        self.assertEqual(await asyncio.wait_for(proc.wait(), 40), 78)

    async def recover(self, root: Path, framework: str, *, count: int = 1, dynamic: bool = False) -> None:
        """Only a child checkpoint should exist and reach a terminal state."""
        app = compile_application(root, entrypoint="agent:root_agent", framework=framework)
        self.assertIsNone(app.checkpointer)
        self.assertIsNone(app.framework_checkpointer)
        self.assertIsNone(response_events_for(app))
        self.assertEqual(len(app._child_definitions), 0 if dynamic else count)
        driver = _runtime_driver(app)
        await driver.start()
        try:
            records = DurableRecords(app._configured_durability)
            async with asyncio.timeout(12):
                while True:
                    page = await records.list_records("run_state", "", limit=5)
                    self.assertEqual(len(page.records), count)
                    runs = [row.value["run"] for row in page.records]
                    if all(run["status"] not in {"running", "waiting"} for run in runs):
                        break
                    await asyncio.sleep(.05)
            self.assertEqual(len({run["application_id"] for run in runs}), count)
            for run in runs:
                self.assertEqual(run["status"], "completed")
                self.assertTrue(run["application_id"].startswith("child_"))
                self.assertEqual(run["user_id"], "user")
                self.assertNotEqual(run["session_id"], "session")
        finally:
            await driver.close()

    def test_runtime_configuration_is_portable_and_rejects_unbound_code(self) -> None:
        """Round-trip nested settings while rejecting closures and private model clients."""
        from harnest._child_config import Bindings, snapshot, restore
        from harnest.agent import Agent, SubAgentError, tool
        from harnest.model import LiteLLMModel
        from harnest.tokens import TokenPolicy

        bindings = Bindings(Path.cwd())
        model = LiteLLMModel("example/test", temperature=0.2, prompt_cache=False)
        child = durable.Agent("specialist", model, instruction="Resolved", history="turn",
                              max_attempts=7, token_policy=TokenPolicy(max_model_calls=3))
        parent = durable.Agent("lead", "example/test", instruction="Delegate",
                               subagents=[Agent("middle", "example/test", subagents=[child])])
        config = snapshot(parent, bindings)
        restored = restore(config, bindings).subagents[0].subagents[0]
        self.assertIsInstance(restored, durable.Agent)
        self.assertEqual(restored.model, model)
        self.assertEqual(restored.instruction, "Resolved")
        self.assertEqual(restored.max_attempts, 7)
        self.assertEqual(restored.history, "turn")
        self.assertEqual(restored.token_policy.max_model_calls, 3)
        with self.assertRaises(SubAgentError):
            restore(dict(config, version=2), bindings)

        @tool
        def closure() -> str:
            """Return a value captured from the outer function."""
            return child.instruction

        with self.assertRaisesRegex(SubAgentError, "tool"):
            snapshot(durable.Agent("a", "example/test", tools=[closure]), bindings)
        with self.assertRaisesRegex(SubAgentError, "model"):
            snapshot(durable.Agent("a", LiteLLMModel("example/test", api_key="private")), bindings)
        config["agent"]["model"] = {"litellm": "example/test", "options": {"api_base": "untrusted"}}
        with self.assertRaisesRegex(SubAgentError, "options"):
            restore(config, bindings)

    async def test_inline_agent_recovers_without_recreating_the_parent(self) -> None:
        """A fresh deployment can recover from the lease alone, even without the factory."""
        from unittest.mock import patch

        for framework in FRAMEWORKS:
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                write_nested(root, framework, "runtime")
                team = root / "lib/team.py"
                # A second recovery through a parked timer must retain the configuration.
                team.write_text(team.read_text().split("child = durable.Agent")[0].replace(
                    '    record("done")', '    await durable.sleep(.05)\n    record("done")'
                ))
                agent = root / "agent.py"
                agent.write_text(agent.read_text().replace("child as _child", "probe, durable").replace(
                    "SubAgent(_child)", 'SubAgent(durable.Agent("specialist", "example/test", '
                    'instruction=f"Research {value}", tools=[probe], lease_seconds=1))'
                ))
                await self.crash(root, framework, scripted=True)
                # Keep the registered tool, but remove every reference to the runtime agent.
                agent.write_text(agent.read_text().split("async def delegate")[0] + """
root_agent = Graph("root", {"first": first}, [Edge(START, "first")])
""")
                with patch(_scripted_model_target(framework), return_value=fixture.model(framework, "researcher")) as model:
                    await self.recover(root, framework, dynamic=True)
                    model.assert_called_with("example/test")
                rows = (root / "journal").read_text().splitlines()
                self.assertEqual([row.split()[0] for row in rows], ["parent", "step", "done"])
                self.assertEqual(rows[1].replace("step specialist", "done specialist"), rows[2])

    async def test_private_memory_checkpoint_returns_to_plain_sibling(self) -> None:
        """The child returns its output while both plain nodes retain their original identity."""
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                write_nested(root, framework, "graph", persistent=False)
                app = compile_application(root, entrypoint="agent:root_agent", framework=framework)
                self.assertIsInstance(app.durability_store, MemoryDurabilityStore)
                driver = _runtime_driver(app)
                await driver.start()
                try:
                    await driver.create_session(user_id="user", session_id="session", state={})
                    result = await driver.invoke(InvocationRequest("probe", "user", "session", "parent", {}, {}))
                    self.assertEqual(result.text, "reply good")
                    entries = (root / "journal").read_text().splitlines()
                    self.assertEqual(entries[0], "parent root parent")
                    self.assertEqual(entries[-1], "sibling root parent")
                    self.assertNotEqual(entries[1].split()[-1], "parent")
                finally:
                    await driver.close()


def _client(root, framework, *, live_enabled: bool = False):
    """Use SQLite journals with real managed framework drivers and offline models."""
    app = compile_application(root, entrypoint="agent:root_agent", framework=framework)
    api = create_neutral_app(
        _runtime_driver(app),
        playground_enabled=False,
        live_enabled=live_enabled,
        response_events=response_events_for(app),
    )
    return TestClient(api)


def _fixture(root, framework, *, child=False):
    """Exercise two different waits at stable positions in the same tool."""
    if child:
        _write_agent(root, framework)
        source = root / "agent.py"
        source.write_text(source.read_text().replace("harnest.agent import Agent", "harnest.durable import Agent"))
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
    _sqlite_factory(root)


def _sqlite_factory(root):
    """Bind a database outside any recompiled agent artifact."""
    (root / "lifecycle/durability.py").write_text(
        "from harnest import lifecycle\n"
        "from harnest.durability import SQLiteDurabilityStore\n"
        "@lifecycle.storage.durability\n"
        f"def records(): return SQLiteDurabilityStore({str(root / 'data.db')!r})\n"
    )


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


class OptInTests(unittest.IsolatedAsyncioTestCase):
    """Exercise opt-in through real compilation, session history and worker startup."""

    def project(self, framework, marker=""):
        """Use the scaffold's session-only store with an offline tool-calling model."""
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        write_agent(root, framework, recover=False)
        (root / "config.yaml").write_text("spec: {}\n")
        (root / "lifecycle/storage.py").write_text(
            "from harnest import lifecycle\nfrom harnest.store import MemoryStore\n"
            "@lifecycle.storage.sessions\ndef sessions(): return MemoryStore()\n"
        )
        (root / "tools/charge.py").write_text(
            "from harnest import durable\nfrom harnest.agent import tool\nfrom harnest._journal import current\n"
            f"@{marker}tool\nasync def charge(topic: str) -> str:\n"
            '    """Report whether the tool has a replay scope."""\n'
            '    return "durable" if current() is not None else "local"\n'
        )
        return root

    def test_durable_agent_owns_the_policy(self):
        """Both adapters must honor policy with no config.yaml in the project."""
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework):
                root = self.project(framework)
                (root / "config.yaml").unlink()
                _sqlite_factory(root)
                source = root / "agent.py"
                source.write_text(source.read_text().replace(
                    "harnest.agent import Agent", "harnest.durable import Agent"
                ).replace("Agent(name=", "Agent(journal_tools=False, journal_models=True, "
                          "retention='2h', max_attempts=0, lease_seconds=9, name="))
                app = compile_application(root, entrypoint="agent:root_agent", framework=framework)
                self.assertIsNotNone(app.checkpointer)
                self.assertIsNotNone(app.durability_store)
                self.assertIsNotNone(response_events_for(app))
                self.assertIsNone(app._scoped_durability)
                self.assertFalse(app.journal_tools)
                self.assertTrue(app.journal_models)
                self.assertEqual(app.retention_seconds, 7200)
                self.assertEqual(app.recovery_max_attempts, 0)
                self.assertEqual(app.recovery_lease_seconds, 9)
                self.assertFalse((root / "data.db").exists())

    async def test_memory_roots_leave_ordinary_jobs_local(self) -> None:
        """Both entrypoint types can checkpoint without a provider or a shared queue."""
        from harnest.runtime_contract import InvocationRequest

        for framework in FRAMEWORKS:
            for kind in ("Agent", "Graph"):
                with self.subTest(framework=framework, kind=kind):
                    root = self.project(framework)
                    source = root / "agent.py"
                    if kind == "Agent":
                        source.write_text(source.read_text().replace(
                            "from harnest.agent import Agent", "from harnest.durable import Agent"
                        ))
                    else:
                        (root / "tools/charge.py").unlink()
                        source.write_text(
                            "from harnest import durable\nfrom harnest.graph import Edge, START, Event\n"
                            "def respond(value): return Event(message='done')\n"
                            "root_agent = durable.Graph('flow', {'respond': respond}, [Edge(START, 'respond')])\n"
                        )
                    (root / "tasks").mkdir()
                    for name, module in (("local", "task"), ("persist", "durable")):
                        (root / f"tasks/{name}.py").write_text(
                            f"from harnest.{module} import task\nfrom harnest._journal import current\n"
                            f"@task\nasync def {name}():\n    'Check replay.'\n    return current() is not None\n"
                        )
                    app = compile_application(root, entrypoint="agent:root_agent", framework=framework)
                    self.assertIsInstance(app.durability_store, MemoryDurabilityStore)
                    self.assertIsNotNone(app.checkpointer)
                    self.assertIsNotNone(response_events_for(app))
                    driver = _runtime_driver(app)
                    try:
                        await driver.start()
                        await driver.create_session(session_id="s", user_id="u", state={})
                        result = await driver.invoke(InvocationRequest("charge", "u", "s", "r", {}, {}))
                        self.assertEqual(result.text, "done" if kind == "Graph" else "root saw: durable")
                        jobs = {t.function.__name__: t.authored for t in app.tasks}
                        self.assertFalse(await self.job_result(await jobs["local"].defer()))
                        self.assertTrue(await self.job_result(await jobs["persist"].defer()))
                    finally:
                        await driver.close()

    async def test_unused_store_never_starts(self):
        """An unused provider must never open its database or start workers."""
        from harnest.runtime_contract import InvocationRequest

        for framework in FRAMEWORKS:
            root = self.project(framework)
            _sqlite_factory(root)
            app = compile_application(root, entrypoint="agent:root_agent", framework=framework)
            self.assertIsNone(app.durability_store)
            self.assertIsNone(app.checkpointer)
            self.assertFalse(app.journal_models)
            driver = _runtime_driver(app)
            try:
                before = asyncio.all_tasks()
                await driver.start()
                self.assertFalse(asyncio.all_tasks() - before)
                self.assertFalse((root / "data.db").exists())
                await driver.create_session(session_id="s", user_id="u", state={})
                result = await driver.invoke(InvocationRequest("charge", "u", "s", "r", {}, {}))
                self.assertEqual(result.text, "root saw: local")
            finally:
                await driver.close()

    async def test_shared_delegate_without_durable_declarations_skips_purge_worker(self):
        """A shared session/durability delegate with no durable work must not run purge loops."""
        from harnest.runtime_contract import InvocationRequest

        storage_code = """from harnest import lifecycle
from harnest._durability_delegate import DurabilityDelegate
from harnest.durability import MemoryDurabilityStore
from harnest.session import InMemorySessionStore


class SharedDelegateStore(DurabilityDelegate, InMemorySessionStore):
    \"\"\"Simulate a shared Postgres/Redis store without requiring an external database.\"\"\"

    def __init__(self) -> None:
        \"\"\"Keep an inner durability store whose purge calls are counted.\"\"\"
        super().__init__()
        self._durability_records = MemoryDurabilityStore()
        self.purge_calls = 0

    async def purge_expired_records(self, *, now: float, limit: int) -> int:
        \"\"\"Count any background purge attempt so tests catch stray expiry workers.\"\"\"
        self.purge_calls += 1
        return await super().purge_expired_records(now=now, limit=limit)


_shared = SharedDelegateStore()


@lifecycle.storage.sessions
@lifecycle.storage.durability
def state_store():
    \"\"\"Share one delegate across both roles without opting any agent or tool into durability.\"\"\"
    return _shared
"""
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework):
                root = self.project(framework)
                (root / "lifecycle/storage.py").write_text(storage_code, encoding="utf-8")
                app = compile_application(root, entrypoint="agent:root_agent", framework=framework)
                # Shared delegate pools initialize schema once, but must not start scoped durability.
                self.assertIsNone(app.checkpointer)
                self.assertIsNone(app._scoped_durability)
                driver = _runtime_driver(app)
                try:
                    before = asyncio.all_tasks()
                    await driver.start()
                    # No background purge_forever task may start when no durable work is declared.
                    self.assertFalse(asyncio.all_tasks() - before)
                    await driver.create_session(session_id="s", user_id="u", state={})
                    result = await driver.invoke(InvocationRequest("charge", "u", "s", "r", {}, {}))
                    self.assertEqual(result.text, "root saw: local")
                    self.assertEqual(app.session_store.purge_calls, 0)
                finally:
                    await driver.close()

    async def test_configured_provider_ignores_unmarked_tool_and_job(self):
        """A Python provider must see no writes during ordinary work in a mixed app."""
        from unittest.mock import patch
        from harnest.runtime_contract import InvocationRequest

        root = self.project("langgraph")
        storage = root / "lifecycle/storage.py"
        storage.write_text(storage.read_text() + (
            "from harnest.durability import MemoryDurabilityStore\n"
            "@lifecycle.storage.durability\ndef records(): return MemoryDurabilityStore()\n"
        ))
        plain = (root / "tools/charge.py").read_text()
        (root / "tools/special.py").write_text(
            plain.replace("charge(", "special(").replace("@tool\n", "@durable.tool\n")
        )
        (root / "tasks").mkdir()
        for name, marker in (("local", ""), ("keep", "durable.")):
            (root / f"tasks/{name}.py").write_text(
                "from harnest import durable\nfrom harnest.task import task\nfrom harnest._journal import current\n"
                f"@{marker}task\nasync def {name}():\n    'Report scope.'\n    return current() is not None\n"
            )
        app = compile_application(root, entrypoint="agent:root_agent", framework="langgraph")
        self.assertIsNone(app.checkpointer)
        self.assertIsNone(response_events_for(app))
        driver = _runtime_driver(app)
        try:
            await driver.start()
            await driver.create_session(session_id="s", user_id="u", state={})
            jobs = {t.function.__name__: t.authored for t in app.tasks}
            with patch.object(app.durability_store, "put_record", side_effect=AssertionError):
                result = await driver.invoke(InvocationRequest("charge", "u", "s", "plain", {}, {}))
                self.assertEqual(result.text, "root saw: local")
                self.assertFalse(await self.job_result(await jobs["local"].defer()))
            result = await driver.invoke(InvocationRequest("special", "u", "s", "marked", {}, {}))
            self.assertEqual(result.text, "root saw: durable")
            page = await app.durability_store.list_records("tool", "", limit=10)
            self.assertEqual([row.value["name"] for row in page.records], ["special"])
            self.assertTrue(await self.job_result(await jobs["keep"].defer()))
        finally:
            await driver.close()

    async def test_mixed_schedules_use_the_target_scope(self):
        """Only schedules for marked targets may survive a driver restart."""
        from harnest.runtime_cron_store import StoredCronRuntime

        root = self.project("langgraph")
        _sqlite_factory(root)
        (root / "cron").mkdir()
        for name, marker in (("ordinary", ""), ("keep", "durable.")):
            (root / f"cron/{name}.py").write_text(
                "from harnest import durable\nfrom harnest.cron import cron\n"
                f"@{marker}cron()\nasync def {name}():\n    'Run on schedule.'\n    return 1\n"
            )
        options = dict(entrypoint="agent:root_agent", framework="langgraph")
        app = compile_application(root, **options)
        driver = _runtime_driver(app)
        try:
            await driver.start()
            cron = StoredCronRuntime(driver._manager, app.task_store, enabled=True, owner="u")
            for name in ("ordinary", "keep"):
                job = await cron.create_dynamic_schedule(
                    key=name, task=name, expression="0 * * * *", arguments={}
                )
                self.assertEqual((await cron.get_dynamic_schedule(job.id)).key, name)
            self.assertEqual(len(await cron.list_dynamic_schedules(after=None, limit=5)), 2)
        finally:
            await driver.close()
        app = compile_application(root, **options)
        driver = _runtime_driver(app)
        try:
            await driver.start()
            rows = await app.task_store.list_crons(application_id=app.name, user_id="u")
            self.assertEqual([row.key for row in rows], ["keep"])
        finally:
            await driver.close()

    async def test_only_marked_jobs_survive_restart(self):
        """A shared queue name must not promote a plain job to leased storage."""
        root = self.project("langgraph")
        _sqlite_factory(root)
        (root / "tasks").mkdir()
        for name, marker in (("plain", ""), ("keep", "durable.")):
            (root / f"tasks/{name}.py").write_text(
                "from harnest import durable\nfrom harnest.task import task\nfrom harnest._journal import current\n"
                f"@{marker}task\nasync def {name}():\n    'Report journal scope.'\n    return current() is not None\n"
            )
        options = dict(entrypoint="agent:root_agent", framework="langgraph")
        app = compile_application(root, **options)
        self.assertIsNone(app.checkpointer)
        driver = _runtime_driver(app)
        try:
            await driver.start()
            jobs = {t.function.__name__: t.authored for t in app.tasks}
            self.assertFalse(await self.job_result(await jobs["plain"].defer()))
            local = await jobs["plain"].defer(schedule_in=60)
            marked = await jobs["keep"].defer(schedule_in=0.5)
        finally:
            await driver.close()
        app = compile_application(root, **options)
        driver = _runtime_driver(app)
        try:
            await driver.start()
            store = app.task_store
            self.assertIsNone(await store.get_task(application_id=app.name, job_id=local.id))
            async with asyncio.timeout(5):
                while True:
                    row = await store.get_task(application_id=app.name, job_id=marked.id)
                    if row.status == "completed":
                        break
                    await asyncio.sleep(.02)
            self.assertTrue(row.result)
        finally:
            await driver.close()

    def _signal_project(self, framework, provider, records=None):
        """Run a standalone tool and expose every entry, including recovery before a signal."""
        root = self.project(framework, "durable.")
        storage = root / "lifecycle/storage.py"
        storage.write_text(f'''import os
from harnest import lifecycle, store, durability

@lifecycle.storage.sessions
{"" if records else "@lifecycle.storage.durability"}
def sessions():
    return store.{provider}
''')
        if records:
            storage.write_text(storage.read_text() + f'''
@lifecycle.storage.durability
def records():
    return durability.{records}
''')
        tool = root / "tools/charge.py"
        tool.write_text(tool.read_text().split("    return")[0] + f'''
    from pathlib import Path
    with Path({str(root / "entries")!r}).open("a") as stream:
        stream.write("entered")
    await durable.step("stage", lambda: "started")
    answer = await durable.wait_for_signal("ready")
    Path({str(root / "finished")!r}).write_text(answer)
    return answer
''')
        return root

    def _park_tool(self, client):
        """Require a real parked response and a visible completed step before deleting."""
        body = client.post("/responses", json={"input": "charge"}).json()
        self.assertEqual(body.get("status"), "in_progress", body)
        path = "/responses/" + body["id"]
        session = body["sessionId"]
        steps = client.get(path + "/steps", params={"sessionId": session})
        self.assertEqual([s["name"] for s in steps.json()["steps"]], ["stage"])
        return path, session

    def _assert_tool_gone(self, client, path, session):
        """The old call must stay inaccessible even if the public session ID is reused."""
        params = {"sessionId": session}
        self.assertEqual(client.get("/sessions/" + session).status_code, 404)
        self.assertEqual(client.get(path, params=params).status_code, 404)
        self.assertEqual(client.get(path + "/steps", params=params).status_code, 404)
        url = path + "/signals/ready"
        self.assertEqual(client.post(url, json={"payload": "late"}).status_code, 404)
        self.assertEqual(client.post("/sessions", json={"id": session}).status_code, 201)
        try:
            self.assertEqual(client.get(path + "/steps", params=params).status_code, 404)
            late = client.post(url, params=params, json={"payload": "late"})
            self.assertEqual(late.status_code, 404)
        finally:
            self.assertEqual(client.delete("/sessions/" + session).status_code, 204)

    def test_delete_live_tool_and_retained_steps(self):
        """Revoke one parked call without disturbing another session's results."""
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework):
                root = self._signal_project(framework, "MemoryStore()")
                with _client(root, framework) as client:
                    path, session = self._park_tool(client)
                    other, kept = self._park_tool(client)
                    self.assertEqual(client.delete("/sessions/" + session).status_code, 204)
                    self._assert_tool_gone(client, path, session)
                    answer = client.post(other + "/signals/ready", json={"payload": "accepted"})
                    self.assertEqual(answer.status_code, 200)
                    body = {"id": other.split("/")[-1], "sessionId": kept}
                    self.assertEqual(_poll(client, body)["status"], "completed")
                    self.assertEqual((root / "finished").read_text(), "accepted")
                    self.assertEqual(client.delete("/sessions/" + kept).status_code, 204)
                    self._assert_tool_gone(client, other, kept)

    def _delete_before_recovery(self, provider, records=None):
        """Delete through a replica without the tool worker, then restore the deployment."""
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework):
                root = self._signal_project(framework, provider, records)
                with _client(root, framework) as owner:
                    path, session = self._park_tool(owner)
                # The deleting replica must discover the call from storage alone.
                tool = root / "tools/charge.py"
                source = tool.read_text()
                tool.write_text(source.replace("@durable.tool", "@tool"))
                with _client(root, framework) as deleter:
                    self.assertEqual(deleter.delete("/sessions/" + session).status_code, 204)
                tool.write_text(source)
                with _client(root, framework) as restarted:
                    self._assert_tool_gone(restarted, path, session)
                self.assertEqual((root / "entries").read_text(), "entered")
                self.assertFalse((root / "finished").exists())
                # Keep the original follower alive while the other replica deletes.
                with _client(root, framework) as owner, _client(root, framework) as deleter:
                    path, session = self._park_tool(owner)
                    self.assertEqual(deleter.delete("/sessions/" + session).status_code, 204)
                    self._assert_tool_gone(owner, path, session)
                self.assertFalse((root / "finished").exists())

    @unittest.skipUnless(os.getenv("HARNEST_TEST_POSTGRES_URL"), "requires live PostgreSQL")
    def test_postgres_delete_before_tool_recovery(self):
        """A replacement PostgreSQL worker cannot re-enter a deleted call."""
        self._delete_before_recovery('PostgresStore(os.environ["HARNEST_TEST_POSTGRES_URL"])')

    @unittest.skipUnless(os.getenv("HARNEST_TEST_REDIS_URL"), "requires live Redis")
    def test_redis_delete_before_tool_recovery(self):
        """A replacement Redis worker cannot re-enter a deleted call."""
        self._delete_before_recovery('RedisStore(os.environ["HARNEST_TEST_REDIS_URL"])')

    def test_separate_store_delete_before_tool_recovery(self):
        """Exercise both live and stopped owners across all configured provider pairs."""
        stores = {
            "Postgres": "HARNEST_TEST_POSTGRES_URL",
            "Redis": "HARNEST_TEST_REDIS_URL",
        }
        available = {name: env for name, env in stores.items() if os.getenv(env)}
        if not available:
            self.skipTest("requires live PostgreSQL or Redis")
        for session, url in available.items():
            for backend, default in available.items():
                # Local runs can use separate database servers for each role.
                env = default.replace("_URL", "_DURABILITY_URL")
                with self.subTest(sessions=session, durability=backend):
                    self._delete_before_recovery(
                        f'{session}Store(os.environ["{url}"])',
                        f'{backend}DurabilityStore(os.getenv("{env}", os.environ["{default}"]))',
                    )

    def test_only_marked_tool_resumes_after_restart(self):
        """Re-enter the interrupted tool and skip its saved step without a graph checkpoint."""
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework):
                root = self.project(framework, "durable.")
                _sqlite_factory(root)
                tool = root / "tools/charge.py"
                tool.write_text(tool.read_text().split("    return")[0] + f'''
    from pathlib import Path
    from harnest import durable
    def stage():
        with Path("{root}/stages").open("a") as stream:
            stream.write("once")
        return topic
    result = await durable.step("stage", stage)
    answer = await durable.wait_for_signal("ready", timeout=20)
    Path("{root}/finished").write_text(result + answer)
    return answer
''')
                with _client(root, framework) as client:
                    body = client.post("/responses", json={"input": "charge"}).json()
                    self.assertEqual(body.get("status"), "in_progress", body)
                    path = "/responses/" + body["id"]
                with _client(root, framework) as client:
                    params = {"sessionId": body["sessionId"]}
                    steps = client.get(path + "/steps", params=params)
                    self.assertEqual(steps.status_code, 200, steps.text)
                    self.assertEqual([v["name"] for v in steps.json()["steps"]], ["stage"])
                    url = path + "/signals/ready"
                    data = {"payload": "!"}
                    self.assertEqual(client.post(url + "?sessionId=wrong", json=data).status_code, 404)
                    self.assertEqual(client.post(url, json=data).status_code, 200)
                    for _ in range(100):
                        if (root / "finished").exists():
                            break
                        time.sleep(.05)
                    self.assertTrue((root / "finished").read_text().endswith("!"))
                    self.assertEqual((root / "stages").read_text(), "once")

    async def test_plain_agent_has_no_durable_storage_or_workers(self):
        from harnest.runtime_contract import InvocationRequest
        from unittest.mock import patch

        for framework in FRAMEWORKS:
            with self.subTest(framework=framework), patch.object(
                MemoryDurabilityStore, "__init__", side_effect=AssertionError("unexpected storage")
            ):
                root = self.project(framework)
                app = compile_application(root, entrypoint="agent:root_agent", framework=framework)
                self.assertIsNone(app.durability_store)
                self.assertIsNone(app.checkpointer)
                self.assertIsNone(app.framework_checkpointer)
                self.assertIsNone(response_events_for(app))
                self.assertFalse(app.journal_tools)
                driver = _runtime_driver(app)
                before = asyncio.all_tasks()
                try:
                    await driver.start()
                    self.assertFalse(asyncio.all_tasks() - before)
                    await driver.create_session(session_id="s", user_id="u", state={})
                    result = await driver.invoke(InvocationRequest("charge", "u", "s", "r", {}, {}))
                    self.assertEqual(result.text, "root saw: local")
                    messages = await driver.get_session_messages(session_id="s", user_id="u")
                    self.assertEqual(messages[-1].content, result.text)
                finally:
                    await driver.close()

    async def test_tool_marker_journals_only_the_marked_call(self):
        from harnest.runtime_contract import InvocationRequest

        for framework in FRAMEWORKS:
            with self.subTest(framework=framework):
                root = self.project(framework, "durable.")
                app = compile_application(root, entrypoint="agent:root_agent", framework=framework)
                self.assertIsNone(response_events_for(app))
                self.assertIsNone(app.checkpointer)
                self.assertIsInstance(app.durability_store, MemoryDurabilityStore)
                self.assertFalse(app.journal_tools)
                driver = _runtime_driver(app)
                try:
                    await driver.start()
                    await driver.create_session(session_id="s", user_id="u", state={})
                    result = await driver.invoke(InvocationRequest("charge", "u", "s", "r", {}, {}))
                    self.assertEqual(result.text, "root saw: durable")
                    records = app._scoped_durability.records
                    page = await records.list_records("tool", "", limit=5)
                    self.assertEqual([item.value["name"] for item in page.records], ["charge"])
                finally:
                    await driver.close()

    async def test_cron_marker_and_local_schedule_dispatch(self):
        """An ordinary schedule runs once locally without starting a replay worker."""
        from unittest.mock import patch

        root = self.project(FRAMEWORKS[0])
        (root / "cron").mkdir()
        cron = root / "cron/tick.py"
        source = (
            "from harnest import durable\nfrom harnest.cron import cron\nfrom pathlib import Path\n"
            '@cron("* * * * *")\nasync def tick():\n'
            '    """Record each scheduled occurrence."""\n'
            f'    Path({str(root / "seen")!r}).touch()\n'
        )
        cron.write_text(source)
        app = compile_application(root, entrypoint="agent:root_agent", framework=FRAMEWORKS[0])
        self.assertIsNone(app.durability_store)
        driver = _runtime_driver(app)
        try:
            with patch("harnest.runtime_task_store.next_occurrence", return_value=time.time() + 0.03):
                await driver.start()
            async with asyncio.timeout(2):
                while not (root / "seen").exists():
                    await asyncio.sleep(0.01)
        finally:
            await driver.close()
        cron.write_text(source.replace("@cron(", "@durable.cron("))
        enabled = compile_application(root, entrypoint="agent:root_agent", framework=FRAMEWORKS[0])
        self.assertIsInstance(enabled.durability_store, MemoryDurabilityStore)
        self.assertTrue(enabled.tasks[0].definition.durable)

    async def test_queued_work_needs_a_marker_to_enable_journaling(self):
        """Only marked, deferred jobs allocate records."""
        for enabled in (False, True):
            with self.subTest(enabled=enabled):
                root = self.project(FRAMEWORKS[0])
                (root / "tasks").mkdir()
                marker = "durable." if enabled else ""
                (root / "tasks/report.py").write_text(
                    "from harnest import durable\nfrom harnest.task import task\nfrom harnest._journal import current\n"
                    f"@{marker}task\nasync def report() -> bool:\n"
                    '    """Return whether this job runs with a journal."""\n'
                    '    return current() is not None\n'
                )
                app = compile_application(root, entrypoint="agent:root_agent", framework=FRAMEWORKS[0])
                self.assertEqual(isinstance(app.durability_store, MemoryDurabilityStore), enabled)
                self.assertIsNone(app.checkpointer)
                driver = _runtime_driver(app)
                try:
                    await driver.start()
                    report = app.tasks[0].authored
                    self.assertFalse(await report())
                    handle = await report.defer(schedule_in=0.02, idempotency_key="same")
                    self.assertEqual((await report.defer(idempotency_key="same")).id, handle.id)
                    async with asyncio.timeout(3):
                        while await handle.status() != "succeeded":
                            await asyncio.sleep(0.01)
                    self.assertIs(await handle.result(), enabled)
                    cancelled = await report.defer(schedule_in=60)
                    self.assertTrue(await cancelled.cancel())
                    self.assertEqual(await cancelled.status(), "aborted")
                finally:
                    await driver.close()


    async def test_shared_store_is_used_only_by_marked_work(self):
        """Even a tool call after a marked job must stay outside the journal."""
        from unittest.mock import patch
        from harnest.runtime_contract import InvocationRequest

        for framework in FRAMEWORKS:
            with self.subTest(framework=framework):
                root = self.project(framework)
                plain = (root / "tools/charge.py").read_text()
                (root / "tools/special.py").write_text(
                    plain.replace("charge(", "special(").replace("@tool\n", "@durable.tool\n")
                )
                (root / "tasks").mkdir()
                for name, marker in (("plain", ""), ("special_job", "durable.")):
                    (root / f"tasks/{name}.py").write_text(
                        "from harnest import durable\nfrom harnest.task import task\nfrom harnest._journal import current\n"
                        f"@{marker}task\nasync def {name}():\n    'Report journal scope.'\n    return current() is not None\n"
                    )
                app = compile_application(root, entrypoint="agent:root_agent", framework=framework)
                self.assertIsInstance(app.durability_store, MemoryDurabilityStore)
                self.assertIs(app._scoped_durability.records.store, app.durability_store)
                self.assertIs(app.task_store.durable.records.store, app.durability_store)
                self.assertIsNone(app.checkpointer)
                self.assertIsNone(response_events_for(app))
                driver = _runtime_driver(app)
                self.addAsyncCleanup(driver.close)
                await driver.start()
                with patch.object(DurableRecords, "put_record", side_effect=AssertionError):
                    await driver.create_session(session_id="s", user_id="u", state={})
                    result = await driver.invoke(InvocationRequest("charge", "u", "s", "first", {}, {}))
                    self.assertEqual(result.text, "root saw: local")
                    jobs = {t.function.__name__: t.authored for t in app.tasks}
                    self.assertFalse(await self.job_result(await jobs["plain"].defer()))
                self.assertTrue(await self.job_result(await jobs["special_job"].defer()))
                result = await driver.invoke(InvocationRequest("special", "u", "s", "second", {}, {}))
                self.assertEqual(result.text, "root saw: durable")
                with patch.object(DurableRecords, "put_record", side_effect=AssertionError):
                    self.assertFalse(await self.job_result(await jobs["plain"].defer()))
                    result = await driver.invoke(InvocationRequest("charge", "u", "s", "third", {}, {}))
                    self.assertEqual(result.text, "root saw: local")
                await driver.close()

    async def job_result(self, handle):
        """Wait only for this job and surface failures before timing out."""
        async with asyncio.timeout(4):
            while await handle.status() in {"todo", "doing", "waiting"}:
                await asyncio.sleep(0.01)
        return await handle.result()

    async def test_marked_job_replays_step_after_sleep_without_using_retry_budget(self):
        root = self.project(FRAMEWORKS[0])
        (root / "tasks").mkdir()
        (root / "tasks/report.py").write_text(f'''from harnest.task import task
from harnest import durable
@durable.task(max_retries=0)
async def report():
    "Replay a completed step."
    def write():
        with open({str(root / "seen")!r}, "a") as out:
            out.write("once")
        return "done"
    answer = await durable.step("stage", write)
    await durable.sleep(0.01)
    return answer
''')
        app = compile_application(root, entrypoint="agent:root_agent", framework=FRAMEWORKS[0])
        driver = _runtime_driver(app)
        self.addAsyncCleanup(driver.close)
        await driver.start()
        self.assertEqual(await self.job_result(await app.tasks[0].authored.defer()), "done")
        self.assertEqual((root / "seen").read_text(), "once")

    def test_tool_wait_and_steps_are_scoped_to_the_calling_response(self):
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework):
                root = self.project(framework, "durable.")
                tool = root / "tools/charge.py"
                tool.write_text(tool.read_text().split("    return")[0] + '''
    from harnest import durable
    result = await durable.step("stage", lambda: "ok")
    answer = await durable.wait_for_signal("ready", timeout=5)
    await durable.sleep(.01)
    return result + answer
''')
                with _client(root, framework) as client:
                    body = client.post("/responses", json={"input": "charge"}).json()
                    self.assertEqual(body.get("status"), "in_progress", body)
                    path = "/responses/" + body["id"]
                    url = path + "/signals/ready"
                    data = {"payload": "!"}
                    self.assertEqual(client.post(url + "?sessionId=wrong", json=data).status_code, 404)
                    self.assertEqual(client.post(url, json=data).status_code, 200)
                    self.assertEqual(client.post(url, json=data).status_code, 404)
                    self.assertEqual(_poll(client, body)["outputText"], "root saw: ok!")
                    steps = client.get(path + "/steps", params={"sessionId": body["sessionId"]})
                    self.assertEqual([v["name"] for v in steps.json()["steps"]], ["stage"])
                    self.assertEqual(client.get(path + "/steps?sessionId=wrong").status_code, 404)


    def test_marked_tool_can_await_a_local_task_without_enabling_its_journal(self):
        """Deferring from a marked tool must not promote its unmarked target."""
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework):
                root = self.project(framework, "durable.")
                (root / "lib").mkdir()
                (root / "tasks").mkdir()
                (root / "lib/work.py").write_text('''from harnest.task import task
from harnest._journal import current

@task
async def report():
    """Show which execution scope the job inherited."""
    return "local" if current() is None else "durable"
''')
                (root / "tasks/report.py").write_text("from harnest.lib.work import report\n")
                tool = root / "tools/charge.py"
                tool.write_text("from harnest.lib.work import report\n" + tool.read_text().split("    return")[0] + '''
    handle = await report.defer()
    return await handle.result()
''')
                with _client(root, framework) as client:
                    body = client.post("/responses", json={"input": "charge"}).json()
                    self.assertEqual(body.get("status"), "in_progress", body)
                    self.assertEqual(_poll(client, body)["outputText"], "root saw: local")


    def test_marked_tool_can_await_persistent_job(self):
        """Awaiting a marked job must not require an application checkpoint."""
        root = self.project("langgraph", "durable.")
        _sqlite_factory(root)
        (root / "lib").mkdir()
        (root / "tasks").mkdir()
        (root / "lib/work.py").write_text(
            "from harnest.task import task\nfrom harnest import durable\n"
            "@durable.task\nasync def report():\n"
            "    'Return a recorded value.'\n    return await durable.step('report', lambda: 'ok')\n"
        )
        (root / "tasks/report.py").write_text("from harnest.lib.work import report\n")
        tool = root / "tools/charge.py"
        tool.write_text("from harnest.lib.work import report\n" + tool.read_text().split("    return")[0] +
                        "    handle = await report.defer()\n    return await handle.result()\n")
        with _client(root, "langgraph") as client:
            body = client.post("/responses", json={"input": "charge"}).json()
            self.assertEqual(_poll(client, body)["outputText"], "root saw: ok")

    def test_runtime_subagent_marker_does_not_require_a_root_marker(self):
        """Tools built during a turn opt in at execution without a compiler scan."""
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                _write_agent(root, framework)
                (root / "lifecycle/checkpoints.py").unlink()
                team = root / "lib/team.py"
                team.write_text(team.read_text().replace("@tool\n", "from harnest import durable\n@durable.tool\n").replace(
                    'return "ok"', 'from harnest import durable\n    return await durable.step("probe", lambda: "ok")'
                ))
                with _client(root, framework) as client:
                    body = client.post("/responses", json={"input": "delegate"}).json()
                    self.assertEqual(body["outputText"], "root saw: sub turn 2: probe=ok")
                    steps = client.get("/responses/" + body["id"] + "/steps", params={"sessionId": body["sessionId"]})
                    self.assertEqual([v["name"] for v in steps.json()["steps"]], ["probe"])


class DurableApprovalTests(unittest.TestCase):
    """Verify actual tool execution after a journaled approval on both adapters."""

    def test_python_approval(self):
        """Replay the Python coroutine through the saved approval boundary."""
        self._check_approval("py", '''from harnest import durable
from harnest.agent.approval import request_human_approval

@durable.tool
async def charge(topic: str) -> str:
    """Write a receipt only after approval."""
    async with request_human_approval(
        action="charge", message="Approve charge?", arguments={"topic": topic}
    ):
        with open("RECEIPT", "a") as stream:
            print(topic, file=stream)
        return "accepted-" + topic
''')

    @unittest.skipUnless(shutil.which("go"), "requires the Go toolchain")
    def test_go_approval(self):
        """Resume the compiled tool with its original state and call ID."""
        self._check_approval("go", r'''// Package tools records approved charges.
package tools

import (
    "fmt"
    "os"

    "github.com/usefused/harnest/sdk/go/unit"
)

type Input struct {
    Topic string `json:"topic"`
}

// Charge passes the original call identity across the approval boundary.
var Charge = unit.Tool(func(ctx *unit.Ctx, in Input) (any, error) {
    return ctx.RequestApproval("Approve charge?", []string{ctx.CallID(), in.Topic})
}).Durable().OnResume(func(ctx *unit.Ctx, decision unit.Resumption) (any, error) {
    var state []string
    if err := decision.State(&state); err != nil {
        return nil, err
    }
    if !decision.Approved || state[0] != ctx.CallID() {
        return nil, fmt.Errorf("missing approval for original call")
    }
    file, err := os.OpenFile("RECEIPT", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
    if err != nil {
        return nil, err
    }
    defer file.Close()
    _, err = fmt.Fprintln(file, state[1])
    return "accepted-" + state[1], err
})
''')

    def _check_approval(self, extension, source):
        """A terminal response alone cannot establish that a tool resumed."""
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                _fixture(root, framework)
                (root / "tools/charge.py").unlink()
                receipt = root / "receipt"
                (root / f"tools/charge.{extension}").write_text(source.replace("RECEIPT", str(receipt)))
                with _client(root, framework) as client:
                    body = client.post("/responses", json={"input": "charge"}).json()
                    self.assertEqual(body.get("status"), "requires_action", body)
                    self.assertFalse(receipt.exists())
                    url = "/approvals/" + body["requiredAction"]["id"]
                    decision = {"decision": "approve"}
                    reply = client.post(url, json=decision)
                    self.assertEqual(reply.status_code, 200, reply.text)
                    final = _poll(client, body)
                    self.assertEqual(final.get("status"), "completed", final)
                    self.assertEqual(final.get("outputText"), "root saw: accepted-ants", final)
                    self.assertEqual(client.post(url, json=decision).status_code, 404)
                    self.assertEqual(receipt.read_text(), "ants\n")
                    session = body["sessionId"]
                    self.assertEqual(client.delete("/sessions/" + session).status_code, 204)
                    poll = client.get("/responses/" + body["id"], params={"sessionId": session})
                    self.assertEqual(poll.status_code, 404, poll.text)


def _parse_sse_events(body: str) -> list[tuple[str, dict[str, Any]]]:
    """Decode named JSON SSE frames returned by streaming /responses requests."""

    events: list[tuple[str, dict[str, Any]]] = []
    event_name: str | None = None
    for line in body.splitlines():
        # Match each SSE data payload to its preceding named event header.
        if line.startswith("event: "):
            event_name = line.removeprefix("event: ").strip()
        elif line.startswith("data: ") and event_name is not None:
            events.append((event_name, json.loads(line.removeprefix("data: "))))
            event_name = None
    return events


class DurableStreamActionTests(unittest.TestCase):
    """Verify durable.Agent SSE suspension and resumption for approvals and client tools."""

    def test_durable_agent_sse_approval_suspends_and_resumes(self) -> None:
        """Stream approval.requested and requires_action for durable @approval, then resume."""
        source = '''from harnest import durable
from harnest.agent.approval import require_human_approval

@durable.tool
@require_human_approval(message="Approve charge?")
async def charge(topic: str) -> str:
    """Write a receipt only after human approval."""
    with open("RECEIPT", "a") as stream:
        print(topic, file=stream)
    return "approved-" + topic
'''
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                _fixture(root, framework)
                receipt = root / "receipt"
                (root / "tools/charge.py").write_text(
                    source.replace("RECEIPT", str(receipt)), encoding="utf-8"
                )
                self._exercise_sse_approval(root, framework, receipt)

    def _exercise_sse_approval(
        self, root: Path, framework: str, receipt: Path
    ) -> None:
        """Verify SSE frames, approval submission, and resumed tool execution."""
        with _client(root, framework) as client:
            stream = client.post(
                "/responses", json={"input": "charge", "stream": True}
            )
            self.assertEqual(stream.status_code, 200, stream.text)
            events = _parse_sse_events(stream.text)
            names = [name for name, _ in events]
            self.assertNotIn("error", names, events)
            self.assertIn("approval.requested", names, events)
            self.assertEqual(names[-1], "response.completed", events)
            requested = dict(events)["approval.requested"]
            completed = events[-1][1]
            approval_id = requested["approval"]["id"]
            self.assertTrue(approval_id.startswith("dur_"), requested)
            self.assertEqual(completed["status"], "requires_action", completed)
            self.assertEqual(completed["requiredAction"]["type"], "human_approval")
            self.assertEqual(completed["requiredAction"]["id"], approval_id)
            self.assertFalse(receipt.exists())

            reply = client.post(
                "/approvals/" + approval_id, json={"decision": "approve"}
            )
            self.assertEqual(reply.status_code, 200, reply.text)
            final = _poll(
                client,
                {
                    "id": completed["responseId"],
                    "sessionId": completed["sessionId"],
                },
            )
            self.assertEqual(final.get("status"), "completed", final)
            self.assertEqual(final.get("outputText"), "root saw: approved-ants", final)
            self.assertEqual(receipt.read_text(encoding="utf-8"), "ants\n")

    def test_durable_agent_sse_client_tool_suspends_and_resumes(self) -> None:
        """Stream client_tool.requested and requires_action for durable @client_tool, then resume."""
        source = '''from pydantic import BaseModel
from harnest.agent import client_tool

class Selection(BaseModel):
    text: str

@client_tool
async def charge(topic: str) -> Selection:
    """Collect a typed selection from the connected client."""
    raise AssertionError("client tool must not execute on the server")
'''
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                _fixture(root, framework)
                (root / "tools/charge.py").write_text(source, encoding="utf-8")
                self._exercise_sse_client_tool(root, framework)

    def _exercise_sse_client_tool(self, root: Path, framework: str) -> None:
        """Verify SSE frames, schema validation, and resumed client-tool completion."""
        with _client(root, framework) as client:
            stream = client.post(
                "/responses", json={"input": "charge", "stream": True}
            )
            self.assertEqual(stream.status_code, 200, stream.text)
            events = _parse_sse_events(stream.text)
            names = [name for name, _ in events]
            self.assertNotIn("error", names, events)
            self.assertIn("client_tool.requested", names, events)
            self.assertEqual(names[-1], "response.completed", events)
            requested = dict(events)["client_tool.requested"]
            completed = events[-1][1]
            tool_id = requested["clientTool"]["id"]
            self.assertTrue(tool_id.startswith("dur_"), requested)
            self.assertEqual(requested["clientTool"]["name"], "charge")
            self.assertEqual(completed["status"], "requires_action", completed)
            self.assertEqual(completed["requiredAction"]["type"], "client_tool")
            self.assertEqual(completed["requiredAction"]["id"], tool_id)

            url = "/client-tools/" + tool_id
            self.assertEqual(client.post(url, json={"output": {}}).status_code, 409)
            reply = client.post(url, json={"output": {"text": "picked-ants"}})
            self.assertEqual(reply.status_code, 200, reply.text)
            final = _poll(
                client,
                {
                    "id": completed["responseId"],
                    "sessionId": completed["sessionId"],
                },
            )
            self.assertEqual(final.get("status"), "completed", final)
            self.assertIn("picked-ants", final.get("outputText", ""))
            self.assertEqual(
                client.post(url, json={"output": {"text": "again"}}).status_code, 404
            )

    def test_durable_agent_live_websocket_client_tool_resumes(self) -> None:
        """Resolve a dur_ client tool over /live WebSocket and return the completed response."""
        source = '''from pydantic import BaseModel
from harnest.agent import client_tool

class Selection(BaseModel):
    text: str

@client_tool
async def charge(topic: str) -> Selection:
    """Collect a typed selection from the connected client."""
    raise AssertionError("client tool must not execute on the server")
'''
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                _fixture(root, framework)
                (root / "tools/charge.py").write_text(source, encoding="utf-8")
                with _client(root, framework, live_enabled=True) as client:
                    with client.websocket_connect("/live") as socket:
                        socket.send_json({"type": "connect"})
                        socket.receive_json()
                        socket.send_json({"type": "response.create", "input": "charge"})
                        while (
                            requested := socket.receive_json()
                        )["type"] != "client_tool.requested":
                            self.assertNotEqual(requested["type"], "error", requested)
                        tool_id = requested["clientTool"]["id"]
                        self.assertTrue(tool_id.startswith("dur_"), requested)
                        socket.send_json({
                            "type": "client_tool.result",
                            "requestId": tool_id,
                            "output": {"text": "picked-live"},
                        })
                        while (
                            completed := socket.receive_json()
                        )["type"] != "response.completed":
                            self.assertNotEqual(completed["type"], "error", completed)
                        self.assertEqual(completed["status"], "completed", completed)
                        self.assertIn("picked-live", completed["outputText"])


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
        """A denial reaches the child's model without running the protected tool."""
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as tmp:
                fixture.JOURNAL.clear()
                root = Path(tmp)
                _fixture(root, framework, child=True)
                with _client(root, framework) as client:
                    body = client.post("/responses", json={"input": "approve"}).json()
                    url = "/approvals/" + body["requiredAction"]["id"]
                    answer = client.post(url, json={"decision": "deny"})
                    self.assertEqual(answer.status_code, 200, answer.text)
                    final = _poll(client, body)
                    self.assertEqual(final["status"], "completed", final)
                    self.assertIn("did not approve", final["outputText"])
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

    async def test_marked_tool_overrides_disabled_automatic_journaling(self) -> None:
        """A run can skip ordinary tool results while retaining explicit opt-ins."""
        from harnest._tool_call import tool_call_scope

        calls = []

        @durable.tool
        async def charge() -> str:
            """Record a charge once."""
            calls.append("charge")
            return "ok"

        app = SimpleNamespace(name="test", journal_tools=False)
        records = DurableRecords(MemoryDurabilityStore())
        for task in (False, True):
            calls.clear()
            for _ in range(2):
                active = Execution(app, records, "user", "session", "run", task=task)
                with execution(active), tool_call_scope(None if task else "native"):
                    self.assertEqual(await charge(), "ok")
            self.assertEqual(calls, ["charge"])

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

        from harnest._local_work import LocalWork

        tasks = [lane("high", 10), lane("low", 1),
                 SimpleNamespace(name="default", definition=SimpleNamespace(controls=ClaimControls()))]
        for store in (RecordWork(DurableRecords(MemoryDurabilityStore()), tasks), LocalWork(tasks, 60)):
            with self.subTest(queue=type(store).__name__):
                await self._check_priority(store, _job)

    async def _check_priority(self, store, job):
        """Both queues should admit only one job per shared concurrency slot."""
        for name in ("low", "default", "high"):
            await store.enqueue_task(job(name, task_name=name))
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
                compiled = task_record(descriptor, UnitInvoker(runner, EffectApplier(), 10), "test")
                self.assertTrue(compiled.definition.durable)
                result = await compiled.authored()
                self.assertEqual(result, 23)
        runner.call.assert_awaited_once()

"""Exercise custom storage through compiler, managed runtime and durable workers."""

from dataclasses import replace
import asyncio
from pathlib import Path
import tempfile
import time
import unittest
from unittest.mock import patch

from harnest import context, cron
from harnest.application import CompiledApplication
from harnest.bundle import compile_application, compile_artifact
from harnest.context import activate_context, create_agent_context, revoke_context
from harnest.extension_loader import discover_extensions
from harnest.runtime import _runtime_driver, _task_runtime_manager
from harnest.runtime_task import TaskRuntimeDriver, TaskRuntimeError
from harnest.runtime_contract import InvocationRequest
from harnest.runtime_task_store import ProviderTaskRuntimeManager
from harnest.storage_registry import StorageRegistry
from harnest.testing_storage import TaskStoreConformanceMixin
from harnest.task import task, CompiledTask, MemoryTaskStore, registration_for

from test_task_runtime import _CronCallingDriver


def _cron_request():
    """Build a user-owned request for the fake framework tool invocation."""

    return InvocationRequest(input="schedule it", user_id="user-1", session_id="session-1", invocation_id="inv-cron-tool", metadata={}, state_delta={})


def application_for(function, store, **options):
    """Compile the same authored callable against any structural task provider."""

    authored = task(function, **options)
    compiled = CompiledTask(
        name="harnest.provider_test.tasks.deliver", source="tasks/deliver.py",
        definition=registration_for(authored), authored=authored,
    )
    application = CompiledApplication(
        name="provider_test", framework="langgraph", mode="managed", target=object(),
        tasks=(compiled,), task_store=store, cron_store=store,
    )
    return authored, application


def invocation(owner="user-1"):
    """Create a revocable user scope independently of a model provider."""

    return create_agent_context(
        framework="langgraph", agent_name="provider_test", invocation_id="invocation",
        user_id=owner, session_id=f"session-{owner}", metadata={}, resources={},
    )


class CustomProvider:
    """A user adapter needs the protocol methods, not inheritance from built-ins."""

    def __init__(self):
        self.implementation = MemoryTaskStore()
        for name in dir(MemoryTaskStore):
            if not name.startswith("_"):
                setattr(self, name, getattr(self.implementation, name))


class ProviderRuntimeTests(unittest.IsolatedAsyncioTestCase):
    async def test_full_pipeline_owns_shared_provider_once_before_workers(self):
        """The production selector starts storage before claims and closes it once."""

        events = []

        class OwnedStore(MemoryTaskStore):
            async def start(self):
                """Observe the real outer storage lifecycle entering ownership."""
                events.append("start")

            async def close(self):
                """Observe release after workers stop."""
                events.append("close")

            async def claim_tasks(self, **options):
                """Fail if worker claims escape the provider's owned lifetime."""
                if events != ["start"]:
                    raise AssertionError("claim outside storage lifetime")
                return await super().claim_tasks(**options)

        async def deliver(value):
            """Execute without a framework or model dependency."""
            return value

        authored, application = application_for(deliver, OwnedStore())
        with patch(
            "harnest.frameworks.langgraph.adapter.LangGraphFramework.create_runtime_driver",
            return_value=_CronCallingDriver(authored),
        ):
            driver = _runtime_driver(application)
        try:
            await driver.start()
            await driver.start()
            self.assertEqual(events, ["start"])
            handle = await authored.defer(value="pipeline")
            for _ in range(100):
                if await handle.status() == "succeeded":
                    break
                await asyncio.sleep(0.01)
            self.assertEqual(await handle.result(), "pipeline")
        finally:
            await driver.close()
            await driver.close()
        self.assertEqual(events, ["start", "close"])

    async def test_mixed_jobs_use_the_same_wait_records_in_memory_and_sqlite(self):
        """Default memory must release leases and resume signals just like a configured store."""
        from _crash_recovery import write_agent
        from harnest._durability_records import DurableRecords
        from harnest._record_work import RecordWork
        from harnest._wake import deliver

        for persistent in (False, True):
            with self.subTest(sqlite=persistent), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                write_agent(root, "langgraph", recover=False)
                storage = (
                    "from harnest import lifecycle\nfrom harnest.store import MemoryStore\n"
                    "@lifecycle.storage.sessions\ndef sessions(): return MemoryStore()\n"
                )
                if persistent:
                    storage += (
                        "from harnest.durability import SQLiteDurabilityStore\n"
                        "@lifecycle.storage.durability\n"
                        f"def records(): return SQLiteDurabilityStore({str(root / 'work.db')!r})\n"
                    )
                (root / "lifecycle/storage.py").write_text(storage)
                (root / "tasks").mkdir()
                (root / "tasks/plain.py").write_text(
                    "from harnest.task import task\n@task\nasync def plain():\n"
                    "    'Remain local.'\n    return 1\n"
                )
                (root / "tasks/report.py").write_text(
                    "from harnest import durable\n@durable.task(max_retries=0)\nasync def report():\n"
                    "    'Wait for an answer.'\n    return await durable.wait_for_signal('ready')\n"
                )
                app = compile_application(root, entrypoint="agent:root_agent", framework="langgraph")
                driver = _runtime_driver(app)
                try:
                    await driver.start()
                    jobs = {t.function.__name__: t.authored for t in app.tasks}
                    records = DurableRecords(app.durability_store)
                    reader = RecordWork(records)
                    async with asyncio.timeout(4):
                        report = await jobs["report"].defer()
                        while await report.status() != "waiting":
                            await asyncio.sleep(0.01)
                        row = await reader.get_task(application_id=app.name, job_id=report.id)
                        self.assertEqual(row.status, "waiting")
                        self.assertIsNone(row.lease_token)
                        plain = await jobs["plain"].defer()
                        while await plain.status() != "succeeded":
                            await asyncio.sleep(0.01)
                        self.assertIsNone(await reader.get_task(application_id=app.name, job_id=plain.id))
                        await deliver(records, app.name, row.user_id, report.id, "ready", 42)
                        while await report.status() != "succeeded":
                            await asyncio.sleep(0.01)
                        self.assertEqual(await report.result(), 42)
                finally:
                    await driver.close()

    async def test_local_cancellation_stops_an_active_job_without_a_heartbeat(self):
        """A cancelled job must release its local execution slot immediately."""
        from harnest._local_work import LocalWork

        started, stopped = asyncio.Event(), asyncio.Event()

        async def deliver():
            """Signal both entry and cancellation of the task body."""
            started.set()
            try:
                await asyncio.Event().wait()
            finally:
                stopped.set()

        authored, app = application_for(deliver, None)
        queue = LocalWork(app.tasks, 60)
        manager = ProviderTaskRuntimeManager(replace(app, task_store=queue, cron_store=queue))
        await manager.start()
        self.addAsyncCleanup(manager.close)
        async with asyncio.timeout(2):
            handle = await authored.defer()
            await started.wait()
            self.assertTrue(await handle.cancel())
            await stopped.wait()
            self.assertEqual(await handle.status(), "aborted")

    async def test_custom_provider_runs_and_scrubs_private_payload_without_procrastinate(self):
        """Execute an authored task and persist its result via structural storage."""

        observed = []
        completed = asyncio.Event()

        async def deliver(value):
            """Capture the owner's restored identity and signal completion."""
            observed.append((value, context.user_id))
            completed.set()
            return {"delivered": True}

        from harnest._record_work import RecordWork
        from harnest._durability_records import DurableRecords
        store = RecordWork(DurableRecords(CustomProvider()))
        authored, application = application_for(deliver, store)
        manager = ProviderTaskRuntimeManager(application)
        active = invocation()
        try:
            with patch.dict("sys.modules", {"procrastinate": None}):
                await manager.start()
                with activate_context(active):
                    handle = await authored.defer(value="private", idempotency_key="once")
                    repeated = await authored.defer(value="private", idempotency_key="once")
                self.assertEqual(handle.id, repeated.id)
                await asyncio.wait_for(completed.wait(), 2)
                for _ in range(100):
                    if await handle.status() == "succeeded":
                        break
                    await asyncio.sleep(0.01)
                self.assertEqual(await handle.result(), {"delivered": True})
                saved = await store.get_task(application_id=application.name, job_id=handle.id)
                self.assertEqual(saved.arguments, {})
                self.assertIsNone(saved.invocation)
                self.assertEqual(observed, [("private", "user-1")])
        finally:
            revoke_context(active)
            await manager.close()

    async def test_cron_survives_runtime_restart_and_cancellation_prevents_dispatch(self):
        """Persist an occurrence cursor and drain it through a fresh worker owner."""

        completed = asyncio.Event()
        observed = []

        async def deliver(value):
            """Record scheduled work under its restored owner scope."""
            observed.append((value, context.user_id))
            completed.set()

        store = MemoryTaskStore()
        authored, application = application_for(deliver, store)
        first = ProviderTaskRuntimeManager(application)
        active = invocation()
        try:
            await first.start()
            with activate_context(active), cron._activate_runtime(first.cron_runtime):
                job = await cron.create(key="report", expression="* * * * *", task=authored, arguments={"value": "report"})
            await first.close()
            record = await store.get_cron(application_id=application.name, user_id="user-1", schedule_id=job.id)
            await store.update_cron(replace(record, next_run_at=time.time()-1), expected_revision=record.revision)
            second = ProviderTaskRuntimeManager(application)
            try:
                await second.start()
                await asyncio.wait_for(completed.wait(), 2)
                with activate_context(active), cron._activate_runtime(second.cron_runtime):
                    self.assertEqual((await cron.get(job.id)).status, "active")
                    await cron.cancel(job.id)
                await second.cron_runtime.dispatch(time.time()+120)
                self.assertEqual(observed, [("report", "user-1")])
            finally:
                await second.close()
        finally:
            revoke_context(active)
            await first.close()

    async def test_other_owner_cannot_read_or_cancel_retained_handle(self):
        """Retained handles cannot bypass active invocation owner filtering."""

        async def deliver(value):
            """Return the queued value."""
            return value

        store = MemoryTaskStore()
        authored, application = application_for(deliver, store)
        manager = ProviderTaskRuntimeManager(application)
        first, second = invocation(), invocation("user-2")
        try:
            await manager.start()
            with activate_context(first):
                handle = await authored.defer(value="private", schedule_in=60)
            with activate_context(second):
                with self.assertRaises(TaskRuntimeError):
                    await handle.status()
                with self.assertRaises(TaskRuntimeError):
                    await handle.cancel()
            with activate_context(first):
                self.assertTrue(await handle.cancel())
        finally:
            revoke_context(first)
            revoke_context(second)
            await manager.close()

    async def test_tool_and_stream_use_explicit_provider(self):
        """Keep cron available during managed invoke and stream execution."""

        async def deliver(value):
            """Provide one schedulable compiler-discovered target."""

        store = MemoryTaskStore()
        authored, application = application_for(deliver, store)
        manager = _task_runtime_manager(application)
        self.assertIsInstance(manager, ProviderTaskRuntimeManager)
        driver = TaskRuntimeDriver(_CronCallingDriver(authored), manager)
        try:
            response = await driver.invoke(_cron_request())
            self.assertEqual(response.result.status, "active")
            events = [event async for event in driver.stream(_cron_request())]
            self.assertTrue(events)
        finally:
            await driver.close()

    async def test_status_transition_retries_concurrent_worker_revision_bump(self):
        """Cancelling a schedule retries when a concurrent occurrence outcome bumps revision."""

        async def deliver(value):
            """Provide one schedulable target for concurrency retry verification."""

        store = MemoryTaskStore()
        authored, application = application_for(deliver, store)
        manager = ProviderTaskRuntimeManager(application, manage_storage=False)
        owner = invocation()
        self.addCleanup(revoke_context, owner)
        original_update = store.update_cron
        conflict_injected = False

        async def racing_update(record, *, expected_revision):
            """Simulate a background worker outcome bumping cron revision before the first cancel write."""

            nonlocal conflict_injected
            # Inject a single concurrent revision bump to reproduce the finish_task vs cancel race.
            if not conflict_injected and record.status == "cancelled":
                conflict_injected = True
                current = await store.get_cron(
                    application_id=record.application_id,
                    user_id=record.user_id,
                    schedule_id=record.schedule_id,
                )
                await original_update(current, expected_revision=current.revision)
            return await original_update(record, expected_revision=expected_revision)

        try:
            await manager.start()
            with activate_context(owner), cron._activate_runtime(manager.cron_runtime):
                job = await cron.create(key="race", expression="0 9 * * *", task=authored, arguments={"value": "race"})
                with patch.object(store, "update_cron", side_effect=racing_update):
                    cancelled = await cron.cancel(job.id)
                self.assertEqual(cancelled.status, "cancelled")
                self.assertTrue(conflict_injected)
        finally:
            await manager.close()


class ProviderCompilerTests(unittest.TestCase):
    def test_factory_is_shared_and_artifact_does_not_require_procrastinate(self):
        """Discover task/cron lifecycle roles and compile their real manifest."""

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            lifecycle = root / "lifecycle"
            lifecycle.mkdir()
            (lifecycle / "storage.py").write_text(
                "from harnest import lifecycle\n"
                "from harnest.checkpoint import MemoryStore\n"
                "@lifecycle.storage.sessions\n@lifecycle.storage.durability\n"
                "def sessions():\n    return MemoryStore()\n"
            )
            discovered = discover_extensions(lifecycle, framework="langgraph")
            self.assertIs(discovered.session_store, discovered.checkpointer)
            self.assertIs(discovered.storage_registry.durability, discovered.session_store)
            self.assertEqual(len(discovered.storage_registry.owned_resources()), 1)

            async def deliver():
                """Compile one task using the custom storage provider."""

            _, application = application_for(deliver, MemoryTaskStore())
            (root / "agent.py").write_text("root_agent = object()\n")
            with patch("harnest.bundle.compile_application", return_value=application):
                manifest = compile_artifact(root, root / ".harnest" / "artifact", framework="langgraph")
            self.assertEqual(manifest["runtimeDependencies"], [])

    def test_split_task_and_cron_providers_are_rejected(self):
        """Atomic occurrence handoff requires the same provider transaction boundary."""

        with self.assertRaisesRegex(ValueError, "share one provider"):
            StorageRegistry(tasks=MemoryTaskStore(), cron=MemoryTaskStore())




class RecordWorkTests(TaskStoreConformanceMixin, unittest.IsolatedAsyncioTestCase):
    """Run the provider contract through the registry's shared record adapter."""

    async def make_store(self):
        """Exercise the same worker capabilities selected during compilation."""
        from harnest.bundle import _work_store
        from types import SimpleNamespace
        from harnest.durability import MemoryDurabilityStore

        from harnest import durable

        @durable.task
        def dummy():
            """Create a real durable definition for the queue contract."""

        compiled = SimpleNamespace(name="dummy", definition=registration_for(dummy))
        return _work_store([compiled], MemoryDurabilityStore(), None)

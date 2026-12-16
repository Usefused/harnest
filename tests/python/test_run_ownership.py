"""Run owner leases and recovery of runs whose server stopped."""

from __future__ import annotations

import asyncio
from dataclasses import dataclass, replace
from pathlib import Path
import tempfile
import time
from types import SimpleNamespace
import unittest
from typing import Any
from unittest.mock import patch

from starlette.exceptions import HTTPException

from _crash_recovery import write_nested
from harnest.bundle import compile_application
from harnest.runtime import _runtime_driver
from harnest.runtime_durable_actions import signal
from harnest.durability import MemoryDurabilityStore, SQLiteDurabilityStore
from harnest._durability_records import DurableRecords
from harnest._child_sessions import ChildSessions
from harnest.checkpoint import CheckpointConflictError, MemoryStore, PendingAction, RunScope
from harnest.runtime_contract import InvocationRequest
from harnest.agent_principal import AgentRuntimePrincipal
from harnest._run_recovery import recovery_id
from harnest.runtime_event_log import response_events_for
from harnest.checkpoint import CheckpointRecord, DurableRunResult, put_durable_run_result
from harnest.runtime_run_ownership import (
    RUN_KIND, RunOwnershipRuntimeDriver, RunRecovery, run_key, run_ownership_enabled,
)
from harnest.store import StorageRegistry


@dataclass
class _Application:
    name: str
    checkpointer: Any
    storage_registry: StorageRegistry
    framework: str = "langgraph"
    recovery_max_attempts: int = 3


class _Clock:
    def __init__(self) -> None:
        self.now = 1_000.0

    def __call__(self) -> float:
        return self.now


class _Inner:
    """A pipeline that records whether the run lease existed while it ran."""

    def __init__(self, store: MemoryStore, delay: float = 0.0) -> None:
        self.store = store
        self.delay = delay
        self.seen: list[Any] = []
        self.started = self.closed = False
        self.extra_capability = "kept"

    async def start(self) -> None:
        self.started = True

    async def close(self) -> None:
        self.closed = True

    async def invoke(self, request: InvocationRequest) -> str:
        await asyncio.sleep(self.delay)
        self.seen.append(await self.store.get_record(RUN_KIND, run_key("app", request)))
        return "done"

    async def stream(self, request: InvocationRequest) -> Any:
        self.seen.append(await self.store.get_record(RUN_KIND, run_key("app", request)))
        yield "event"


def _request(run: str = "run-1", session: str = "s-1") -> InvocationRequest:
    return InvocationRequest(
        input="hi",
        user_id="u-1",
        session_id=session,
        invocation_id=run,
        metadata={},
        state_delta={},
    )


class RunOwnershipTests(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self) -> None:
        self.store = MemoryStore()
        await self.store.start()
        self.addAsyncCleanup(self.store.close)
        self.clock = _Clock()
        self.application = _Application(
            "app",
            self.store,
            StorageRegistry(sessions=self.store, checkpoints=self.store, durability=self.store),
        )

    def driver(self, inner: Any, lease_seconds: float = 30.0) -> RunOwnershipRuntimeDriver:
        return RunOwnershipRuntimeDriver(
            inner, self.application, lease_seconds=lease_seconds, clock=self.clock
        )

    async def test_lease_exists_only_while_the_run_is_in_progress(self) -> None:
        inner = _Inner(self.store)
        driver = self.driver(inner)
        self.assertEqual(await driver.invoke(_request()), "done")
        self.assertEqual([event async for event in driver.stream(_request("run-2"))], ["event"])
        self.assertEqual([record.value["run_id"] for record in inner.seen], ["run-1", "run-2"])
        self.assertTrue(all(record.lease_token for record in inner.seen))
        page = await self.store.list_records(RUN_KIND, "", limit=10)
        self.assertEqual(page.records, ())

    async def test_delete_removes_an_abandoned_owner_before_checkpoint(self) -> None:
        """An owner may already hold private request data when the worker dies."""
        from harnest.runtime_run_ownership import _Lease, _run_value

        await self.store.create(user_id="u-1", session_id="s-1", state={})
        key = run_key("app", _request())
        lease = _Lease(DurableRecords(self.store), key, 30, self.clock)
        await lease.acquire(_run_value("app", _request()))
        await lease.stop()
        self.assertIsNotNone(await self.store.get_record(RUN_KIND, key))
        await self.store.delete(user_id="u-1", session_id="s-1")
        self.assertIsNone(await self.store.get_record(RUN_KIND, key))
        self.assertFalse((await self.store.list_records("session_lease", "", limit=1)).records)

    async def test_split_history_failure_preserves_session_for_retry(self) -> None:
        """Retry an interrupted purge without affecting another app sharing the same keys."""
        from harnest.checkpoint import RecordStore
        from harnest.runtime_run_ownership import _Lease, _run_value

        backend = MemoryDurabilityStore()
        await backend.start()
        self.addAsyncCleanup(backend.close)
        records = DurableRecords(backend)
        checkpoints = RecordStore(records)
        app = _Application(
            "app", checkpoints,
            StorageRegistry(sessions=self.store, checkpoints=checkpoints, durability=backend),
        )
        app.session_store = self.store
        RunOwnershipRuntimeDriver(_Inner(self.store), app)
        await self.store.create(user_id="u-1", session_id="s-1", state={})
        for name in ("app", "other"):
            await checkpoints.begin_run(
                application_id=name, user_id="u-1", session_id="s-1",
                run_id="run-1", framework="langgraph",
            )
            lease = _Lease(records, run_key(name, _request()), 30, self.clock, linked=True)
            await lease.acquire(_run_value(name, _request()))
            await lease.stop()
        with patch.object(backend, "delete_record", side_effect=ConnectionError):
            with self.assertRaises(ConnectionError):
                await self.store.delete(user_id="u-1", session_id="s-1")
        self.assertIsNotNone(await self.store.get(user_id="u-1", session_id="s-1"))
        self.assertTrue(await self.store.delete(user_id="u-1", session_id="s-1"))
        for name in ("app", "other"):
            scope = RunScope(name, "u-1", "s-1", "run-1")
            self.assertEqual(await checkpoints.get_run(scope=scope) is None, name == "app")
            owner = await records.get_record(RUN_KIND, run_key(name, _request()))
            self.assertEqual(owner is None, name == "app")

    async def test_crashed_run_is_failed_and_its_session_released(self) -> None:
        scope = RunScope("app", "u-1", "s-1", "run-1")
        await self.store.begin_run(
            application_id="app",
            user_id="u-1",
            session_id="s-1",
            run_id="run-1",
            framework="langgraph",
        )
        crashed = self.driver(_Inner(self.store))
        # Simulate a replica that wrote its lease and then died without releasing it.
        await crashed._records.put_record(  # type: ignore[union-attr]
            RUN_KIND,
            run_key("app", _request()),
            {"application_id": "app", "user_id": "u-1", "session_id": "s-1", "run_id": "run-1"},
            due_at=self.clock.now,
            lease_token="dead",
            lease_expires_at=self.clock.now + 30,
        )
        with self.assertRaises(CheckpointConflictError):
            await self.store.begin_run(
                application_id="app",
                user_id="u-1",
                session_id="s-1",
                run_id="run-2",
                framework="langgraph",
            )
        survivor = self.driver(_Inner(self.store))
        self.assertEqual(await survivor.recover_once(), 0)
        self.clock.now += 31
        self.assertEqual(await survivor.recover_once(), 1)
        self.assertEqual((await self.store.get_run(scope=scope)).status, "failed")
        await self.store.begin_run(
            application_id="app",
            user_id="u-1",
            session_id="s-1",
            run_id="run-2",
            framework="langgraph",
        )
        self.assertEqual((await self.store.list_records(RUN_KIND, "", limit=10)).records, ())

    async def test_waiting_runs_are_left_alone(self) -> None:
        scope = RunScope("app", "u-1", "s-1", "run-1")
        await self.store.begin_run(
            application_id="app",
            user_id="u-1",
            session_id="s-1",
            run_id="run-1",
            framework="langgraph",
        )
        await self.store.transition(
            scope=scope,
            expected_status="running",
            status="waiting",
            pending_action=PendingAction("human_approval", "approval-1", "refund"),
        )
        await self.store.put_record(
            RUN_KIND,
            run_key("app", _request()),
            {"application_id": "app", "user_id": "u-1", "session_id": "s-1", "run_id": "run-1"},
            due_at=self.clock.now,
        )
        self.assertEqual(await self.driver(_Inner(self.store)).recover_once(), 1)
        self.assertEqual((await self.store.get_run(scope=scope)).status, "waiting")

    async def test_claimed_continuation_replaces_original_fence(self) -> None:
        """The old saver must lose authority when the resumed invocation takes over."""

        from harnest.durable import FrameworkResumeInput, ResumeArtifact
        from harnest._record_checkpoints import OWNER

        request = _request()
        driver = self.driver(_Inner(self.store))
        async with driver._owned(request):
            original = OWNER.get()
            run = await self.store.begin_run(
                application_id="app",
                user_id=request.user_id,
                session_id=request.session_id,
                run_id=request.invocation_id,
                framework="langgraph",
            )
        resume = FrameworkResumeInput(ResumeArtifact("langgraph", "thread", "call", "tool"), "ok")
        async with driver._owned(replace(request, input=resume)):
            token = OWNER.set(original)
            try:
                with self.assertRaises(CheckpointConflictError):
                    await self.store.transition(
                        scope=run.scope, expected_status="running", status="failed"
                    )
            finally:
                OWNER.reset(token)
            await self.store.transition(
                scope=run.scope, expected_status="running", status="completed"
            )

    async def abandon(self, request: InvocationRequest) -> RunScope:
        """Leave the exact lease and checkpoint a failed process would leave."""

        from harnest.runtime_run_ownership import _run_value

        run = await self.store.begin_run(
            application_id="app",
            user_id=request.user_id,
            session_id=request.session_id,
            run_id=request.invocation_id,
            framework=self.application.framework,
        )
        native = self.application.framework == "adk"
        checkpoint = CheckpointRecord(
            request.invocation_id,
            "cp",
            "events" if native else "",
            self.application.framework,
            "json",
            b'{"invocationId":"native-id"}',
            "json",
            b"{}",
            "json",
            b"{}",
        )
        await self.store.put(checkpoint, scope=run.scope, expected_revision=None)
        await self.store.put_record(
            RUN_KIND, run_key("app", request), _run_value("app", request), due_at=self.clock.now
        )
        return run.scope

    async def test_recovery_restores_scoped_grants_and_finishes_interrupted_stream(self) -> None:
        """Reconstruct restricted authority without duplicating input or the final event."""

        principal = AgentRuntimePrincipal.create(permissions=("read",))
        request = replace(
            _request(),
            input={"prompt": "private"},
            agent_principal=principal,
            transport="http",
            state_delta={"count": 1},
            metadata={"source": "test"},
        )
        scope = await self.abandon(request)
        log = response_events_for(self.application)
        await log.recorder(request).record("response.created", {"sequence": 5})
        seen = []

        class Resuming(_Inner):
            async def invoke(inner, restored: InvocationRequest) -> None:
                """Model the storage wrapper publishing a completed result."""
                seen.append((recovery_id(restored), restored))
                result = DurableRunResult("done", None, restored.metadata)
                await put_durable_run_result(inner.store, scope=scope, result=result)
                await inner.store.transition(
                    scope=scope, expected_status="running", status="completed"
                )

        owner = self.driver(Resuming(self.store))
        self.assertEqual(await owner.recover_once(), 1)
        self.assertEqual(await owner.recover_once(), 0)
        ((native, restored),) = seen
        self.assertEqual(native, request.invocation_id)
        self.assertEqual(restored.agent_principal.permissions, principal.permissions)
        self.assertNotEqual(restored.agent_principal.id, principal.id)
        self.assertEqual(replace(restored, agent_principal=principal), request)
        frames = [
            frame
            async for frame in log.replay(
                user_id="u-1", session_id="s-1", response_id="run-1", after=5, timeout=1
            )
        ]
        self.assertEqual(len(frames), 1)
        self.assertEqual(
            (frames[0][0], frames[0][1]["sequence"], frames[0][1]["outputText"]),
            ("response.completed", 6, "done"),
        )

    async def test_recovery_attempts_survive_replica_changes(self) -> None:
        """Each native retry consumes one persisted attempt before execution."""

        self.application.framework = "adk"
        self.application.recovery_max_attempts = 2
        scope = await self.abandon(_request())
        attempts = []

        class Failing(_Inner):
            async def invoke(inner, request: InvocationRequest) -> None:
                """Simulate transient adapter failure after native ID selection."""
                attempts.append(recovery_id(request))
                raise RuntimeError("private error")

        for expected in ("running", "failed"):
            await self.driver(Failing(self.store)).recover_once()
            self.assertEqual((await self.store.get_run(scope=scope)).status, expected)
            self.clock.now += 31
        self.assertEqual(attempts, ["native-id", "native-id"])
        self.assertEqual(await self.driver(Failing(self.store)).recover_once(), 0)

    async def test_non_json_input_is_never_replayed(self) -> None:
        """Unrestorable input releases the session without a fresh model call."""

        scope = await self.abandon(replace(_request(), input=object()))
        inner = _Inner(self.store)
        await self.driver(inner).recover_once()
        self.assertEqual(inner.seen, [])
        self.assertEqual((await self.store.get_run(scope=scope)).status, "failed")

    async def test_reclaimed_run_fences_original_completion(self) -> None:
        """A late original worker must not commit after another replica takes over."""

        from harnest._record_checkpoints import OWNER

        scope = await self.abandon(_request())
        self.assertTrue(await self.store.take_over(scope, "new"))
        token = OWNER.set((scope.run_id, "stale"))
        try:
            with self.assertRaises(CheckpointConflictError):
                await self.store.transition(
                    scope=scope, expected_status="running", status="completed"
                )
        finally:
            OWNER.reset(token)

    async def test_renewal_keeps_a_slow_run_owned(self) -> None:
        self.clock = time_clock = _RealClock()
        inner = _Inner(self.store, delay=0.5)
        owner = RunOwnershipRuntimeDriver(
            inner, self.application, lease_seconds=0.3, clock=time_clock
        )
        other = RunOwnershipRuntimeDriver(
            _Inner(self.store), self.application, lease_seconds=0.3, clock=time_clock
        )
        run = asyncio.create_task(owner.invoke(_request()))
        await asyncio.sleep(0.4)
        self.assertEqual(await other.recover_once(), 0)
        self.assertEqual(await run, "done")

    async def test_children_share_claims_without_enabling_root_ownership(self) -> None:
        """Ten deployed children should take one lease scan and one timer scan."""
        self.assertFalse(run_ownership_enabled(replace(self.application, checkpointer=None)))
        owners = []
        for i in range(10):
            app = replace(self.application, name=f"child_{i}")
            owner = RunOwnershipRuntimeDriver(_Inner(self.store), app, run_kind="child.group")
            owners.append(owner)
            await owner.start()
            self.addAsyncCleanup(owner.close)
        claims = self.enterContext(
            patch.object(self.store, "claim_due_records", wraps=self.store.claim_due_records)
        )
        queue = RunRecovery(owners)
        queue.start()
        self.addAsyncCleanup(queue.close)
        async with asyncio.timeout(2):
            while claims.await_count < 2:
                await asyncio.sleep(0.01)
        self.assertCountEqual(
            [call.args[0] for call in claims.await_args_list], [queue.timer_kind, "child.group"]
        )

    async def test_child_signal_uses_private_identity_and_public_app(self) -> None:
        """Address a nested wait through the plain root's authenticated signal route."""
        for persistent in (False, True):
            with self.subTest(persistent=persistent), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                write_nested(root, "langgraph", "both", persistent=persistent)
                agent = root / "agent.py"
                agent.write_text(agent.read_text().replace(
                    '    record("done")',
                    '    assert await durable.wait_for_signal("ready", timeout=20) == 42',
                ))
                app = compile_application(root, entrypoint="agent:root_agent", framework="langgraph")
                driver = _runtime_driver(app)
                await driver.start()
                try:
                    await self._signal_child(driver, DurableRecords(app.durability_store))
                finally:
                    await driver.close()

    async def test_inline_agent_uses_application_memory_store(self) -> None:
        """A live factory shares the selected provider even when first called at runtime."""
        for configured in (False, True):
            with self.subTest(configured=configured), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                write_nested(root, "langgraph", "runtime", persistent=False)
                team = root / "lib/team.py"
                team.write_text(team.read_text().replace(
                    "child = durable.Agent", "def child(): return durable.Agent"
                ))
                (root / "agent.py").write_text("""from harnest.agent import SubAgent
from harnest.lib.team import child, Graph, Edge, Event, START

async def delegate(value):
    async with SubAgent(child()) as assistant:
        await assistant.run(value)
        return Event(message=(await assistant.run("follow up")).output_text)

root_agent = Graph("root", {"delegate": delegate}, [Edge(START, "delegate")])
""")
                if configured:
                    with (root / "lifecycle/storage.py").open("a") as storage:
                        storage.write("""
from harnest.durability import MemoryDurabilityStore
@lifecycle.storage.durability
def durable_storage():
    return MemoryDurabilityStore()
""")
                app = compile_application(root, entrypoint="agent:root_agent", framework="langgraph")
                self.assertFalse(app._child_definitions)
                driver = _runtime_driver(app)
                await driver.start()
                try:
                    await driver.create_session(user_id="u-1", session_id="s-1", state={})
                    await driver.invoke(_request())
                    records = app._marked_calls().records
                    if configured:
                        self.assertIs(records.store, app._configured_durability)
                    # The second child turn archives the first within the same private session.
                    for kind in ("run_state", "run_archive"):
                        page = await records.list_records(kind, "", limit=10)
                        self.assertEqual([r.value["run"]["status"] for r in page.records], ["completed"])
                finally:
                    await driver.close()

    async def _signal_child(self, driver: Any, records: DurableRecords) -> None:
        """Wait for the child to park, then supply exactly one authorized answer."""
        await driver.create_session(user_id="u-1", session_id="s-1", state={})
        coordinator = SimpleNamespace(driver=driver, external_continuations=None)
        async with asyncio.timeout(10), asyncio.TaskGroup() as group:
            turn = group.create_task(driver.invoke(_request()))
            while True:
                page = await records.list_records("run_state", "", limit=10)
                runs = [row.value["run"] for row in page.records]
                if waiting := [run for run in runs if run["status"] == "waiting"]:
                    break
                if turn.done():
                    self.fail("child returned before receiving its signal")
                await asyncio.sleep(0.01)
            session, run = waiting[0]["session_id"], waiting[0]["run_id"]
            for user, target in (("other", session), ("u-1", "s-1")):
                with self.assertRaises(HTTPException) as denied:
                    await signal(coordinator, user, target, run, "ready", 42)
                self.assertEqual(denied.exception.status_code, 404)
            accepted = await signal(coordinator, "u-1", session, run, "ready", 42)
            self.assertEqual(accepted["status"], "accepted")
            self.assertEqual((await turn).text, "reply good")

    async def test_child_transcript_operations_share_storage(self) -> None:
        """Update and delete the versioned transcript, respecting private tenant identity."""
        directory = self.enterContext(tempfile.TemporaryDirectory())
        for store in (MemoryDurabilityStore(), SQLiteDurabilityStore(f"{directory}/app.db")):
            with self.subTest(backend=type(store).__name__):
                await store.start()
                self.addAsyncCleanup(store.close)
                sessions = ChildSessions(DurableRecords(store), retention=60)
                args = {"session_id": "private", "user_id": "owner"}
                await sessions.create(**args, state={"a": 1})
                async with sessions.acquire(**args) as lease:
                    await lease.patch_state({"b": 2})
                restored = ChildSessions(DurableRecords(store), retention=60)
                updated = await restored.update(**args, state_delta={"c": 3})
                self.assertEqual(updated.state, {"a": 1, "b": 2, "c": 3})
                self.assertEqual(await sessions.get(**args), updated)
                self.assertEqual(await restored.list(user_id="owner"), ())
                self.assertFalse(await restored.delete(session_id="private", user_id="other"))
                self.assertTrue(await restored.delete(**args))
                self.assertIsNone(await sessions.get(**args))
                self.assertIsNone(await sessions.update(**args, state_delta={"a": 2}))

    async def test_idle_timer_checks_are_bounded_and_independent_of_recovery(self) -> None:
        """Run checks should follow their lease deadline even when no timer fires."""
        purges = self._watch_purges(self.store)
        driver = RunOwnershipRuntimeDriver(_Inner(self.store), self.application, lease_seconds=0.8)
        with patch.object(self.store, "claim_due_records", wraps=self.store.claim_due_records) as claims:
            await driver.start()
            try:
                await asyncio.sleep(0.3)
                self.assertEqual(claims.await_count, 2)
                await asyncio.sleep(0.23)
                kinds = [call.args[0] for call in claims.await_args_list]
                self.assertEqual(kinds.count(RUN_KIND), 2)
                self.assertTrue(purges.empty())
            finally:
                await driver.close()

    def _watch_purges(self, store: Any) -> asyncio.Queue[int]:
        """Observe physical removals since reads already hide expired records."""
        batches: asyncio.Queue[int] = asyncio.Queue()
        purge = store.purge_expired_records

        async def observe(*, now: float, limit: int) -> int:
            """Report the real provider result after each completed cleanup pass."""
            count = await purge(now=now, limit=limit)
            batches.put_nowait(count)
            return count

        self.enterContext(patch.object(store, "purge_expired_records", observe))
        return batches

    async def test_earlier_expiry_wakes_memory_cleanup_without_recovering_runs(self) -> None:
        """A committed deadline interrupts sleep even when the lease is long."""
        purges = self._watch_purges(self.store)
        await self.store.put_record("event", "later", 1, expires_at=time.time() + 600)
        driver = RunOwnershipRuntimeDriver(_Inner(self.store), self.application)
        claims = self.enterContext(
            patch.object(self.store, "claim_due_records", wraps=self.store.claim_due_records)
        )
        await driver.start()
        self.addAsyncCleanup(driver.close)
        await asyncio.sleep(0)
        records = DurableRecords(self.store)
        deadline = time.time() + 0.05
        for index in range(20):
            await records.put_record("event", str(index), index, expires_at=deadline + index * 0.002)
        self.assertEqual(await asyncio.wait_for(purges.get(), 2), 20)
        self.assertEqual(sum(call.args[0] == RUN_KIND for call in claims.await_args_list), 1)
        self.assertIsNotNone(await self.store.get_record("event", "later"))

    async def test_configured_memory_drains_preexisting_expirations_and_rearms(self) -> None:
        """A single deadline can cover more records than the cleanup batch limit."""
        store = MemoryDurabilityStore()
        await store.start()
        self.addAsyncCleanup(store.close)
        purges = self._watch_purges(store)
        self.enterContext(patch("harnest.runtime_run_ownership._PURGE_LIMIT", 2))
        for key in ("a", "b", "c"):
            await store.put_record("event", key, 1, expires_at=time.time() - 1)
        app = replace(self.application, storage_registry=StorageRegistry(durability=store))
        driver = RunOwnershipRuntimeDriver(_Inner(self.store), app)
        await driver.start()
        self.addAsyncCleanup(driver.close)
        self.assertEqual(await asyncio.wait_for(purges.get(), 2), 2)
        self.assertEqual(await asyncio.wait_for(purges.get(), 2), 1)
        await store.put_record("event", "d", 1, expires_at=time.time() - 1)
        self.assertEqual(await asyncio.wait_for(purges.get(), 2), 1)

    async def test_shared_expiry_follows_commits_and_recovers_unannounced_writes(self) -> None:
        """SQLite cleans local commits promptly and also finds writes without a notification."""
        directory = self.enterContext(tempfile.TemporaryDirectory())
        store = SQLiteDurabilityStore(f"{directory}/app.db")
        await store.start()
        self.addAsyncCleanup(store.close)
        purges = self._watch_purges(store)
        app = replace(self.application, storage_registry=StorageRegistry(durability=store))
        driver = RunOwnershipRuntimeDriver(_Inner(self.store), app)
        await driver.start()
        self.addAsyncCleanup(driver.close)
        self.assertEqual(await asyncio.wait_for(purges.get(), 2), 0)
        records = DurableRecords(store)
        await records.put_record("event", "key", 1, expires_at=time.time() + 600)
        rejected = await records.put_record("event", "key", 2, if_absent=True, expires_at=time.time() - 1)
        self.assertIsNone(rejected)
        # The next local expiry wakes the worker well before its normal reconciliation.
        self.enterContext(patch("harnest.runtime_run_ownership._SHARED_PURGE_RECHECK", 0.2))
        await records.put_record("event", "local", 3, expires_at=time.time() + 0.05)
        self.assertEqual(await asyncio.wait_for(purges.get(), 2), 1)
        await store.put_record("event", "external", 4, expires_at=time.time() - 1)
        self.assertEqual(await asyncio.wait_for(purges.get(), 2), 1)

    async def test_start_runs_recovery_and_close_stops_it(self) -> None:
        inner = _Inner(self.store)
        driver = self.driver(inner, lease_seconds=0.05)
        await driver.start()
        self.assertTrue(inner.started)
        self.assertIsNotNone(driver._recovery)
        await asyncio.sleep(0.06)
        await driver.close()
        self.assertTrue(inner.closed)
        self.assertIsNone(driver._recovery)
        self.assertEqual(driver.extra_capability, "kept")

    async def test_without_durability_storage_calls_pass_through(self) -> None:
        application = _Application("app", None, StorageRegistry())
        inner = _Inner(self.store)
        driver = RunOwnershipRuntimeDriver(inner, application)
        await driver.start()
        self.assertIsNone(driver._recovery)
        self.assertEqual(await driver.invoke(_request()), "done")
        self.assertEqual(inner.seen, [None])
        await driver.close()


class _RealClock:
    def __call__(self) -> float:
        import time

        return time.time()


if __name__ == "__main__":
    unittest.main()

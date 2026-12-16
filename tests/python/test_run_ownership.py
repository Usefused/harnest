"""Run owner leases and recovery of runs whose server stopped."""

from __future__ import annotations

import asyncio
from dataclasses import dataclass, replace
import unittest
from typing import Any

from harnest.checkpoint import CheckpointConflictError, MemoryStore, PendingAction, RunScope
from harnest.runtime_contract import InvocationRequest
from harnest.agent_principal import AgentRuntimePrincipal
from harnest._run_recovery import recovery_id
from harnest.runtime_event_log import response_events_for
from harnest.checkpoint import CheckpointRecord, DurableRunResult, put_durable_run_result
from harnest.runtime_run_ownership import RUN_KIND, RunOwnershipRuntimeDriver, run_key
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

    async def test_idle_timer_checks_are_bounded_and_independent_of_recovery(self) -> None:
        """Run checks should follow their lease deadline even when no timer fires."""
        from unittest.mock import patch

        driver = RunOwnershipRuntimeDriver(_Inner(self.store), self.application, lease_seconds=0.8)
        with patch.object(self.store, "claim_due_records", wraps=self.store.claim_due_records) as claims:
            await driver.start()
            try:
                await asyncio.sleep(0.3)
                self.assertEqual(claims.await_count, 2)
                await asyncio.sleep(0.23)
                kinds = [call.args[0] for call in claims.await_args_list]
                self.assertEqual(kinds.count(RUN_KIND), 2)
            finally:
                await driver.close()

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

"""Run owner leases and recovery of runs whose server stopped."""

from __future__ import annotations

import asyncio
from dataclasses import dataclass
import unittest
from typing import Any

from harnest.checkpoint import CheckpointConflictError, MemoryStore, PendingAction, RunScope
from harnest.runtime_contract import InvocationRequest
from harnest.runtime_run_ownership import RUN_KIND, RunOwnershipRuntimeDriver, run_key
from harnest.store import StorageRegistry


@dataclass
class _Application:
    name: str
    checkpointer: Any
    storage_registry: StorageRegistry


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
    return InvocationRequest(input="hi", user_id="u-1", session_id=session, invocation_id=run,
                             metadata={}, state_delta={})


class RunOwnershipTests(unittest.IsolatedAsyncioTestCase):

    async def asyncSetUp(self) -> None:
        self.store = MemoryStore()
        await self.store.start()
        self.addAsyncCleanup(self.store.close)
        self.clock = _Clock()
        self.application = _Application(
            "app", self.store, StorageRegistry(sessions=self.store, checkpoints=self.store)
        )

    def driver(self, inner: Any, lease_seconds: float = 30.0) -> RunOwnershipRuntimeDriver:
        return RunOwnershipRuntimeDriver(inner, self.application, lease_seconds=lease_seconds, clock=self.clock)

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
        await self.store.begin_run(application_id="app", user_id="u-1", session_id="s-1",
                                   run_id="run-1", framework="langgraph")
        crashed = self.driver(_Inner(self.store))
        # Simulate a replica that wrote its lease and then died without releasing it.
        await crashed._records.put_record(  # type: ignore[union-attr]
            RUN_KIND, run_key("app", _request()), {"application_id": "app", "user_id": "u-1",
            "session_id": "s-1", "run_id": "run-1"}, due_at=self.clock.now,
            lease_token="dead", lease_expires_at=self.clock.now + 30,
        )
        with self.assertRaises(CheckpointConflictError):
            await self.store.begin_run(application_id="app", user_id="u-1", session_id="s-1",
                                       run_id="run-2", framework="langgraph")
        survivor = self.driver(_Inner(self.store))
        self.assertEqual(await survivor.recover_once(), 0)
        self.clock.now += 31
        self.assertEqual(await survivor.recover_once(), 1)
        self.assertEqual((await self.store.get_run(scope=scope)).status, "failed")
        await self.store.begin_run(application_id="app", user_id="u-1", session_id="s-1",
                                   run_id="run-2", framework="langgraph")
        self.assertEqual((await self.store.list_records(RUN_KIND, "", limit=10)).records, ())

    async def test_waiting_runs_are_left_alone(self) -> None:
        scope = RunScope("app", "u-1", "s-1", "run-1")
        await self.store.begin_run(application_id="app", user_id="u-1", session_id="s-1",
                                   run_id="run-1", framework="langgraph")
        await self.store.transition(
            scope=scope, expected_status="running", status="waiting",
            pending_action=PendingAction("human_approval", "approval-1", "refund"),
        )
        await self.store.put_record(RUN_KIND, "v1/x", {"application_id": "app", "user_id": "u-1",
                                    "session_id": "s-1", "run_id": "run-1"}, due_at=self.clock.now)
        self.assertEqual(await self.driver(_Inner(self.store)).recover_once(), 1)
        self.assertEqual((await self.store.get_run(scope=scope)).status, "waiting")

    async def test_renewal_keeps_a_slow_run_owned(self) -> None:
        self.clock = time_clock = _RealClock()
        inner = _Inner(self.store, delay=0.5)
        owner = RunOwnershipRuntimeDriver(inner, self.application, lease_seconds=0.3, clock=time_clock)
        other = RunOwnershipRuntimeDriver(_Inner(self.store), self.application, lease_seconds=0.3,
                                          clock=time_clock)
        run = asyncio.create_task(owner.invoke(_request()))
        await asyncio.sleep(0.4)
        self.assertEqual(await other.recover_once(), 0)
        self.assertEqual(await run, "done")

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

"""Verify delivery isolation, retry identity, bounded shutdown and post-commit publishing."""

import asyncio
from threading import Event
from types import SimpleNamespace
import unittest
from unittest.mock import AsyncMock, Mock, patch

from harnest._eval_delivery import ExportDispatcher
from harnest._eval_online_runtime import OnlineRuntime
from harnest._eval_online_types import OnlineOptions
from harnest._eval_runner_config import ExporterSpec
from harnest.eval_online import EvaluationDecision
from harnest.evaluation import EvalMetricOutcome, EvalRunnerResult, ExportEvent, TransientExportError


def _spec(name):
    """Resolve a test destination through the same factory path as a package."""
    return ExporterSpec(name=name, entrypoint="test_exporters:" + name, sources=["online"])


def _event():
    """Produce one structure-only outcome."""
    return ExportEvent(event_id="v1", agent="support", completed_at=123, source="online",
                       kind="metric", metric="quality", status="scored", score=1.0)


class ExportTests(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        """Isolate each client and its lifecycle without contacting any service."""
        self.clients = {key: AsyncMock() for key in ("first", "second")}
        module = SimpleNamespace(**{key: Mock(return_value=value) for key, value in self.clients.items()})
        self.enterContext(patch("harnest._eval_delivery.import_module", return_value=module))
        self.specs = tuple(_spec(key) for key in self.clients)

    def test_private_fields_and_invalid_scores_rejected(self):
        """Forbid opaque metadata and keep offline native metric scales."""
        event = _event()
        for fields in ({"prompt": "private"}, {"score": float("nan")}, {"agent": "bad agent"}):
            with self.assertRaises(ValueError):
                ExportEvent.model_validate({**event.model_dump(), **fields})
        with self.assertRaises(ValueError):
            event.score = 0
        with self.assertRaises(TypeError):
            EvalRunnerResult("passed", outcomes=({"metadata": "private"},))
        self.assertEqual(EvalMetricOutcome(metric="exact", status="passed", score=100).score, 100)

    def test_fanout_retries_and_permanent_failure(self):
        """A retry keeps its frozen event and a failing destination never blocks its peer."""
        first, second = self.clients.values()
        first.export.side_effect = [TransientExportError("private"), None]
        second.export.side_effect = RuntimeError("private")
        dispatcher = ExportDispatcher(self.specs)
        value = _event()
        dispatcher.submit(value)
        dispatcher.close()
        dispatcher.close()
        self.assertEqual(first.export.await_count, 2)
        self.assertIs(first.export.await_args_list[1].args[0], value)
        second.export.assert_awaited_once_with(value)
        for client in self.clients.values():
            client.start.assert_awaited_once()
            client.close.assert_awaited_once()

    async def test_only_successful_new_inserts_publish(self):
        """A failed commit or idempotent save never triggers publication."""
        store = SimpleNamespace(save_evaluation=AsyncMock(side_effect=[RuntimeError("secret"), False, True]))
        options = OnlineOptions("v1", (), None, (), 0, 1, 8, 1)
        select = Mock(return_value=EvaluationDecision.evaluate(metrics=["completed"]))
        with patch("harnest._eval_exports.selected_exporters", return_value=self.specs):
            runtime = OnlineRuntime("agent", select, options, store)
        for name in ("failed", "duplicate", "saved"):
            runtime.begin(name, user_id="user", session_id="session", metadata={}, transport="response")
            runtime.finish(name, {"status": "completed", "outputText": "private"})
        await runtime.close()
        self.assertEqual(select.call_count, 3)
        for client in self.clients.values():
            client.export.assert_awaited_once()
            event = client.export.await_args.args[0]
            self.assertEqual((event.response_id, event.metric), ("saved", "completed"))
            self.assertNotIn("private", event.model_dump_json())

    async def test_stalled_destination_has_a_bounded_flush(self):
        """Time out stalled deliveries and keep the other destination responsive."""
        async def stall(event):
            await asyncio.sleep(5)

        first, second = self.clients.values()
        first.export.side_effect = stall
        with patch("harnest._eval_delivery._TIMEOUT", 0.05):
            dispatcher = ExportDispatcher(self.specs)
            dispatcher.submit(_event())
            await asyncio.wait_for(asyncio.to_thread(dispatcher.close), 2)
        self.assertEqual(first.export.await_count, 3)
        second.export.assert_awaited_once()

    async def test_full_queue_leaves_room_for_shutdown(self):
        """Hold startup while a full queue rejects excess events without blocking."""
        release = Event()

        async def delay():
            """Allow the producer to fill its sole slot before consuming anything."""
            await asyncio.to_thread(release.wait, 1)

        first = self.clients["first"]
        first.start.side_effect = delay
        with patch("harnest._eval_delivery._CAPACITY", 1):
            dispatcher = ExportDispatcher(self.specs[:1])
            dispatcher.submit(_event())
            dispatcher.submit(_event())
            release.set()
            await asyncio.to_thread(dispatcher.close)
            dispatcher.submit(_event())
        first.export.assert_awaited_once()
        first.close.assert_awaited_once()

"""Verify lifecycle, event handling and the released Threadify SDK contract."""

from __future__ import annotations

import asyncio
import importlib
import os
import shutil
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import AsyncMock, Mock, patch

from harnest.extensions import (
    ExtensionContext,
    ExtensionContextUnavailableError,
    extension_namespaces,
    release_extensions,
)
from harnest.extension_descriptors import discover_application_extensions

_ROOT = Path(__file__).resolve().parents[1]


class _Notification:
    def __init__(self, notification_id: str = "notification-1") -> None:
        self.notification_id = notification_id
        self.thread_id = "thread-1"
        self.acked = 0

    def ack(self) -> None:
        self.acked += 1


class _Step:
    def __init__(self) -> None:
        self.context = {}
        self.key = None
        self.calls = []

    def add_context(self, value):
        self.context = dict(value)
        return self

    def idempotency_key(self, value):
        self.key = value
        return self

    async def success(self, value):
        self.calls.append(("success", value))
        return {"status": "success"}

    async def failed(self, value):
        self.calls.append(("failed", value))
        return {"status": "failed"}

    async def error(self, value):
        self.calls.append(("error", value))
        return {"status": "error"}


class _Thread:
    def __init__(self) -> None:
        self.steps = []
        self.completed = []

    def step(self, name):
        step = _Step()
        self.steps.append((name, step))
        return step

    async def complete(self, reason):
        self.completed.append(reason)
        return {"status": "completed"}


class _Connection:
    def __init__(self) -> None:
        self.subscriptions = []
        self.resolved = []
        self.joined = []
        self.thread_handle = _Thread()
        self.closed = 0

    def subscribe(self, *args):
        self.subscriptions.append(args)
        return self

    async def thread(self, thread_key, options=None):
        self.resolved.append((thread_key, options))
        return self.thread_handle

    async def join(self, **kwargs):
        self.joined.append(kwargs)
        return self.thread_handle

    async def close(self):
        self.closed += 1


class ThreadifyExtensionTests(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self) -> None:
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        shutil.copytree(_ROOT, self.root / "extensions/threadify")
        self.enterContext(extension_namespaces(discover_application_extensions(self.root)))
        self.module = importlib.import_module("harnest.extensions.threadify")
        self.extension = self.module.threadify
        self.addAsyncCleanup(self.extension.stop)
        self.connection = _Connection()

    async def test_event_connection_failure_closes_action_client(self):
        """Partial startup must release the first connection before propagating."""
        env = {
            "THREADIFY_ENGINE_URL": "http://engine.test",
            "THREADIFY_API_KEY": "actions",
            "THREADIFY_SUBSCRIPTION_API_KEY": "events",
        }
        with patch.dict(os.environ, env), patch.object(
            self.module.Threadify, "connect", side_effect=[self.connection, OSError("offline")]
        ):
            with self.assertRaises(OSError):
                await self.extension.start(SimpleNamespace(root_agent_name="test"))
        self.assertEqual(self.connection.closed, 1)
        with self.assertRaises(RuntimeError):
            self.extension.create_context(ExtensionContext("threadify"))

    async def _start(self) -> None:
        env = {
            "THREADIFY_ENGINE_URL": "http://engine.test",
            "THREADIFY_API_KEY": "private-key",
            "THREADIFY_SUBSCRIPTION_API_KEY": "",
            "THREADIFY_SERVICE_NAME": "nanite",
        }
        with (
            patch.dict(os.environ, env, clear=False),
            patch.object(
                self.module.Threadify,
                "connect",
                AsyncMock(return_value=self.connection),
            ) as connect,
        ):
            await self.extension.start(SimpleNamespace(root_agent_name="root"))
        self.assertEqual(connect.await_args.args, ("http://engine.test", "private-key"))
        self.assertEqual(connect.await_args.kwargs["service_name"], "nanite")

    async def test_separates_owner_scoped_events_from_agent_actions(self):
        action_connection = _Connection()
        event_connection = _Connection()

        @self.extension.on("step.success", "work_requested")
        async def consume(_delivery):
            return None

        env = {
            "THREADIFY_ENGINE_URL": "http://engine.test",
            "THREADIFY_API_KEY": "analyst-key",
            "THREADIFY_SUBSCRIPTION_API_KEY": "dispatcher-event-key",
            "THREADIFY_SERVICE_NAME": "analyst",
        }
        with (
            patch.dict(os.environ, env, clear=False),
            patch.object(
                self.module.Threadify,
                "connect",
                AsyncMock(side_effect=[action_connection, event_connection]),
            ) as connect,
        ):
            await self.extension.start(SimpleNamespace(root_agent_name="root"))

        self.assertEqual(connect.await_count, 2)
        self.assertEqual(action_connection.subscriptions, [])
        self.assertEqual(len(event_connection.subscriptions), 1)

        context = self.extension.create_context(ExtensionContext(extension_name="threadify"))
        token = self.extension._bind_context(context)
        try:
            await self.extension.record_step("thread-1", "analysis_completed")
        finally:
            self.extension._reset_context(token)

        self.assertEqual(
            action_connection.joined,
            [{"thread_id": "thread-1", "role": ""}],
        )
        self.assertEqual(event_connection.joined, [])

        await self.extension.stop()
        self.assertEqual(action_connection.closed, 1)
        self.assertEqual(event_connection.closed, 1)

    async def test_exposes_sdk_and_acks_only_successful_async_deliveries(self):
        handled = []

        @self.extension.on("step.success", "work_requested")
        async def success(delivery):
            handled.append(delivery.notification.notification_id)

        @self.extension.on("step.success", "work_requested")
        async def failure(_delivery):
            raise RuntimeError("private work payload")

        await self._start()
        first = _Notification("ok")
        second = _Notification("failed")
        self.connection.subscriptions[0][-1](first)
        self.connection.subscriptions[1][-1](second)
        await asyncio.sleep(0)
        await asyncio.sleep(0)

        self.assertIs(self.module.Connection, importlib.import_module("threadify").Connection)
        self.assertEqual(handled, ["ok"])
        self.assertEqual(first.acked, 1)
        self.assertEqual(second.acked, 0)

    async def test_telemetry_flushes_before_closing_the_shared_connection(self):
        """Telemetry borrows the action client until the last batch is flushed."""
        telemetry = self.module.ThreadifyTelemetry(service_name="nanite")
        self.extension.telemetry = telemetry
        provider = Mock()
        provider.force_flush.side_effect = lambda timeout: self.assertEqual(self.connection.closed, 0)
        with patch("opentelemetry.trace.get_tracer_provider", return_value=provider):
            await self._start()
        self.assertIs(telemetry.native, self.connection)
        provider.add_span_processor.assert_called_once()
        await self.extension.stop()
        provider.force_flush.assert_called_once()
        self.assertEqual(self.connection.closed, 1)

    async def test_managed_context_resolves_joins_and_records_idempotently(self):
        """Keep thread resolution and retries scoped to the active invocation."""
        await self._start()
        context = self.extension.create_context(ExtensionContext(extension_name="threadify"))
        token = self.extension._bind_context(context)
        try:
            started = await self.extension.thread(
                "job-1", {"label": "Job 1", "refs": {"request": "redacted"}}
            )
            resumed = await self.extension.thread("job-1")
            joined = await self.extension.join_thread("thread-1", role="processor")
            result = await self.extension.record_step(
                "thread-1",
                "triaged",
                context={"priority": "high"},
                idempotency_key="delivery-1",
            )
        finally:
            self.extension._reset_context(token)

        with self.assertRaises(ExtensionContextUnavailableError):
            await self.extension.thread("job-1")
        self.assertIs(joined, self.connection.thread_handle)
        self.assertIs(started, self.connection.thread_handle)
        self.assertIs(resumed, started)
        self.assertEqual(self.connection.resolved, [("job-1", {"label": "Job 1", "refs": {"request": "redacted"}}), ("job-1", {})])
        self.assertEqual(result, {"status": "success"})
        self.assertEqual(self.connection.joined, [
            {"thread_id": "thread-1", "role": "processor"},
            {"thread_id": "thread-1", "role": ""},
        ])
        name, step = self.connection.thread_handle.steps[0]
        self.assertEqual(name, "triaged")
        self.assertEqual(step.context, {"priority": "high"})
        self.assertEqual(step.key, "delivery-1")

    async def test_stop_cancels_delivery_tasks_and_closes_once(self):
        release = asyncio.Event()

        @self.extension.on("step.success")
        async def blocked(_delivery):
            await release.wait()

        await self._start()
        notification = _Notification()
        self.connection.subscriptions[0][-1](notification)
        await asyncio.sleep(0)
        await self.extension.stop()

        self.assertEqual(notification.acked, 0)
        self.assertEqual(self.connection.closed, 1)


class ThreadifyCompilerTests(unittest.TestCase):
    def test_optional_config_compiles_for_adk_and_langgraph_without_credentials(self):
        """Exercise discovery of the real opt-in example without starting its SDK."""
        from harnest.bundle import compile_application
        source = _ROOT / "_examples/telemetry.py"
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            shutil.copytree(_ROOT, root / "extensions/threadify")
            (root / "lifecycle").mkdir()
            (root / "lifecycle/storage.py").write_text(
                "from harnest import lifecycle\nfrom harnest.store import MemoryStore\n"
                "@lifecycle.storage.sessions\ndef sessions(): return MemoryStore()\n"
            )
            (root / 'agent.py').write_text(
                "from harnest.agent import Agent\nfrom harnest.model import LiteLLMModel\n"
                "root_agent = Agent(name='support', model=LiteLLMModel('openai/test', api_key='unused'))\n"
            )
            (root / 'instructions.md').write_text('Help with support.')
            shutil.copyfile(source, root / 'lifecycle/telemetry.py')
            for framework in ('adk', 'langgraph'):
                with patch.dict(os.environ, {}, clear=True):
                    app = compile_application(root, entrypoint="agent:root_agent", framework=framework)
                # Direct compilation leaves namespace ownership with the caller.
                self.addCleanup(release_extensions, tuple(item.descriptor for item in app.extensions))
                phases = {item.phase for item in app.lifecycle_extensions}
                self.assertTrue({'session_created', 'before_invoke', 'http_scope'}.issubset(phases))
                self.assertEqual(len(app.telemetry_exporters), 1)

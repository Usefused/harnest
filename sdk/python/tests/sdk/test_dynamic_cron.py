"""Test Python dynamic target descriptors and invocation-scoped scheduling helpers."""

import json
import unittest
from unittest.mock import AsyncMock

from harnest.sdk import UnitContext, cron, task, tool
from harnest.sdk.protocol import Dispatcher, _unit_options


class CronTests(unittest.IsolatedAsyncioTestCase):
    """Cover both registration and scheduling without a wall clock."""

    async def test_task_and_inline_target(self):
        """Verify stable names and the lifetime of a per-session Python closure."""
        calls = []
        host = AsyncMock()
        host.invoke_host.return_value = {"id": "ok"}

        @task(name="digest")
        async def send(ctx, data):
            """A registered task."""
            return data

        @tool
        async def setup(ctx, data):
            """Create one durable reference and one worker-local callback."""
            await ctx.cron.create(name="first", target=send, schedule="0 9 * * *")
            prefix = data["label"]

            async def callback(tick, args: dict):
                """Observe the live capture and fresh invocation."""
                calls.append((prefix, tick.invocation_id, args["value"]))

            return await ctx.cron.create(name="second", target=callback, schedule="* * * * *")

        dispatcher = Dispatcher({"setup": setup, "digest": send})
        req = {"v": 1, "op": "invoke", "id": "a", "unit": "setup", "input": {"label": "local"},
               "ctx": {"session_id": "s", "principal": "alice", "invocation_id": "interactive"}}
        result = await dispatcher.handle_line(json.dumps(req), host)
        self.assertEqual(result.get("done"), {"id": "ok"}, result)
        first, second = host.invoke_host.await_args_list
        self.assertEqual(first.args[2]["target"], "digest")
        self.assertNotIn("target", second.args[2])
        key = second.args[2]["callback_id"]
        req.update(unit="__harnest_cron_callback__", input={"callback_id": key, "arguments": {"value": 5}})
        req["ctx"].update(invocation_id="cron_task_tick", session_id="other")
        self.assertFalse((await dispatcher.handle_line(json.dumps(req), host))["done"])
        req["ctx"]["session_id"] = "s"
        self.assertTrue((await dispatcher.handle_line(json.dumps(req), host))["done"])
        req["input"]["release"] = True
        await dispatcher.handle_line(json.dumps(req), host)
        self.assertFalse((await dispatcher.handle_line(json.dumps(req), host))["done"])
        self.assertEqual(calls, [("local", "cron_task_tick", 5)])

    async def test_manual_and_scheduled_handle(self):
        """A bound task can run explicitly and schedule by ID without resending arguments."""
        host = AsyncMock()
        host.invoke_host.side_effect = [
            {"task_id": "one", "name": "report", "durable": True},
            {"id": "job"},
            {"output": "result"},
        ]
        ctx = UnitContext(unit="setup", request_id="call", host=host)
        handle = await ctx.tasks.create(name="report", target="send", arguments={"subject": "private"},
                                        durable=True, max_retries=0, idempotency_key="a")
        self.assertEqual(host.invoke_host.await_count, 1)
        self.assertNotIn("private", repr(handle))
        await ctx.cron.create(name="daily", target=handle, schedule="0 9 * * *")
        self.assertEqual(await handle.run(), "result")
        bind, schedule, execute = host.invoke_host.await_args_list
        self.assertEqual(bind.args[1:], ("task.create", {"name": "report", "target": "send", "durable": True,
                         "arguments": {"subject": "private"}, "max_retries": 0, "idempotency_key": "a"}))
        self.assertEqual(schedule.args[2]["task_id"], "one")
        self.assertNotIn("arguments", schedule.args[2])
        self.assertEqual(execute.args[1:], ("task.run", {"task_id": "one"}))

    async def test_inline_callback_arity(self):
        """Accept closures without arguments or with just the tick and reject invalid arity."""
        from harnest.sdk import _adapt_cron_callback
        from harnest.sdk.protocol import _call_maybe_async

        tick = UnitContext(unit="test", request_id="tick")
        self.assertEqual(await _call_maybe_async(_adapt_cron_callback(lambda: 42), tick, {}), 42)
        self.assertIs(await _call_maybe_async(_adapt_cron_callback(lambda tick: tick), tick, {}), tick)
        with self.assertRaisesRegex(TypeError, "inline cron callback"):
            _adapt_cron_callback(lambda a, b, c: None)

    async def test_schedule_target(self):
        """Keep managed targets explicit and route creation through the active host."""

        @cron(dynamic=True, agent_managed=True)
        async def digest(ctx, data):
            """Handle an approved digest."""
            return data

        self.assertEqual(digest.problems, [])
        options = _unit_options(digest)
        self.assertTrue(options["dynamic"] and options["agent_managed"])
        self.assertNotIn("schedule", options)
        self.assertTrue(cron(run=digest.run).problems)
        self.assertTrue(cron(schedule="0 9 * * *", dynamic=True, run=digest.run).problems)
        self.assertTrue(cron(schedule="0 9 * * *", agent_managed=True, run=digest.run).problems)
        host = AsyncMock()
        host.invoke_host.return_value = {"id": "job"}
        ctx = UnitContext(unit="set_digest", request_id="call", host=host)
        result = await ctx.cron.create(name="morning", target="digest", schedule="0 9 * * *", max_runs=1)
        self.assertEqual(result["id"], "job")
        host.invoke_host.assert_awaited_once_with("call", "cron.create", {
            "name": "morning", "target": "digest", "schedule": "0 9 * * *",
            "max_runs": 1, "max_consecutive_failures": 0,
        })

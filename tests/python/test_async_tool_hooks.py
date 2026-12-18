"""Async tool hooks around synchronous tools in real ADK and LangGraph agents."""

from __future__ import annotations

import functools
import importlib.util
from pathlib import Path
import tempfile
import textwrap
import threading
import unittest
from unittest.mock import AsyncMock, patch

from fastapi.testclient import TestClient

from harnest.agent import tool
from harnest.agent.approval import require_human_approval
from harnest.bundle import compile_artifact
from harnest.compiled_units_host import HostServices
from harnest.context import activate_context, create_agent_context, revoke_context
from harnest.lifecycle import LifecycleListener
from harnest.runtime import create_fastapi_app
from harnest.tool_lifecycle import awaitable_tool, tool_lifecycle_scope

import _subagent_fixture as fixture
from _session_store_fixture import write_session_store


FRAMEWORKS = [
    name for name, module in (("adk", "google.adk"), ("langgraph", "langgraph"))
    if importlib.util.find_spec(module) is not None
]

_HOOKS = """
    import asyncio
    from dataclasses import replace

    from harnest import lifecycle
    from _subagent_fixture import record


    @lifecycle.tool.before
    {define} before(context, request):
        {wait}
        record("before", request.name)
        return context.next(replace(request, kwargs={{"topic": "bees"}}))


    @lifecycle.tool.after
    {define} after(context, result):
        {wait}
        record("after", str(result))
        return context.next(result)


    @lifecycle.tool.on_error
    {define} failed(context, error):
        {wait}
        record("error", str(error))
"""
_TOOL = """
    import threading

    from harnest import context
    from harnest.agent import tool
    from _subagent_fixture import record
    {imports}


    @tool
    def lookup(topic: str){returns}:
        '''Look up one topic.'''

        record("call", (topic, bool(context.tool_call_id), threading.current_thread().name))
        {body}
"""
_MODEL_RESULT = {
    "imports": "from pydantic import BaseModel\n\n\n    class Found(BaseModel):\n        topic: str",
    "returns": " -> Found",
    "body": "return Found(topic=topic)",
}
_TEXT_RESULT = {"imports": "", "returns": " -> str", "body": "return 'found ' + topic"}
_FAILURE = {"imports": "", "returns": " -> str", "body": "raise ValueError('closed')"}


def _write(path: Path, value: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(textwrap.dedent(value).lstrip(), encoding="utf-8")


@unittest.skipUnless(FRAMEWORKS, "ADK or LangGraph is required")
class AsyncToolHookAgentTests(unittest.TestCase):
    """A synchronous tool behaves the same with ``def`` and ``async def`` hooks."""

    def setUp(self) -> None:
        fixture.JOURNAL.clear()

    def respond(self, framework: str, *, durable: bool, hooks: str, body: dict[str, str]):
        """Compile one agent, ask it to call ``lookup``, and return the response."""

        fixture.JOURNAL.clear()
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "source"
            _write(root / "agent.py", f"""
                from harnest.agent import Agent
                from _subagent_fixture import model

                root_agent = Agent(name="lead", model=model({framework!r}, "lead"), instruction="Call tools.")
                """)
            _write(root / "tools" / "lookup.py", _TOOL.format(**body))
            _write(root / "lifecycle" / "audit.py", _HOOKS.format(
                define=hooks, wait="await asyncio.sleep(0)" if hooks == "async def" else "pass"
            ))
            _write(root / "instructions.md", "Call tools.\n")
            _write(root / "agent-card.yaml", "name: Finder\ndescription: Calls one tool.\nversion: 0.1.0\n")
            write_session_store(root)
            if not durable:
                (root / "lifecycle" / "checkpoints.py").unlink()
            artifact = Path(tmp) / "artifact"
            compile_artifact(root, artifact, framework=framework)
            with TestClient(create_fastapi_app(artifact), raise_server_exceptions=False) as client:
                return client.post("/responses", json={"input": "lookup"})

    def cases(self):
        """Cover each framework with and without durable recovery."""

        return [(framework, durable) for framework in FRAMEWORKS for durable in (False, True)]

    def test_async_hooks_change_arguments_and_see_results(self) -> None:
        for framework, durable in self.cases():
            for body in (_TEXT_RESULT, _MODEL_RESULT):
                with self.subTest(framework=framework, durable=durable, returns=body["returns"]):
                    response = self.respond(framework, durable=durable, hooks="async def", body=body)
                    self.assertEqual(response.status_code, 200, response.text)
                    self.assertIn("bees", response.text)
                    self.assertEqual(fixture.entries("before"), ["lookup"])
                    self.assertEqual(len(fixture.entries("after")), 1)
                    self.assertEqual([call[:2] for call in fixture.entries("call")], [("bees", True)])
                    self.assertEqual(fixture.entries("error"), [])

    def test_async_error_hooks_observe_synchronous_failures(self) -> None:
        for framework, durable in self.cases():
            with self.subTest(framework=framework, durable=durable):
                self.respond(framework, durable=durable, hooks="async def", body=_FAILURE)
                self.assertEqual(fixture.entries("error"), ["closed"])

    def test_async_hooks_do_not_move_the_tool_to_another_thread(self) -> None:
        for framework, durable in self.cases():
            with self.subTest(framework=framework, durable=durable):
                threads = []
                for hooks in ("def", "async def"):
                    response = self.respond(framework, durable=durable, hooks=hooks, body=_TEXT_RESULT)
                    self.assertEqual(response.status_code, 200, response.text)
                    # Pool threads are numbered, so compare only the pool's name.
                    threads.append(fixture.entries("call")[0][2].rsplit("_", 1)[0].rsplit("-", 1)[0])
                self.assertEqual(threads[0], threads[1])


@unittest.skipUnless(FRAMEWORKS, "ADK or LangGraph is required")
class AsyncToolHookGraphTests(unittest.TestCase):
    """A synchronous tool used as a graph node gets the same hooks."""

    def test_async_hooks_run_around_a_tool_node(self) -> None:
        for framework in FRAMEWORKS:
            fixture.JOURNAL.clear()
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp) / "source"
                _write(root / "agent.py", """
                    from harnest.agent import tool
                    from harnest.graph import START, Edge, Graph
                    from _subagent_fixture import record


                    @tool
                    def shout(text: str) -> str:
                        '''Repeat the text in capitals.'''

                        record("call", text)
                        return text.upper()


                    root_agent = Graph(name="flow", nodes={"shout": shout}, edges=[Edge(START, "shout")])
                    """)
                _write(root / "lifecycle" / "audit.py", """
                    import asyncio

                    from harnest import lifecycle
                    from _subagent_fixture import record


                    @lifecycle.tool.before
                    async def before(context, request):
                        await asyncio.sleep(0)
                        record("before", request.name)
                        return context.next()
                    """)
                _write(root / "instructions.md", "Repeat.\n")
                _write(root / "agent-card.yaml", "name: Flow\ndescription: Repeats.\nversion: 0.1.0\n")
                write_session_store(root)
                artifact = Path(tmp) / "artifact"
                compile_artifact(root, artifact, framework=framework)
                with TestClient(create_fastapi_app(artifact), raise_server_exceptions=True) as client:
                    response = client.post("/responses", json={"input": "hello"})
                self.assertEqual(response.status_code, 200, response.text)
                self.assertIn("HELLO", response.text)
                self.assertEqual(fixture.entries("before"), ["shout"])


class AwaitableToolTests(unittest.IsolatedAsyncioTestCase):
    """The shared boundary that lets framework callers await hooks."""

    def scope(self, callback, phase: str = "before_tool"):
        """Bind one tool hook to an active invocation."""

        active = create_agent_context(
            framework="langgraph", agent_name="support", invocation_id="i", user_id="u",
            session_id="s", metadata={}, resources={},
        )
        self.addCleanup(revoke_context, active)
        listener = LifecycleListener(phase, callback, 0, "hook.py", 1, "hook")
        return activate_context(active), tool_lifecycle_scope((listener,))

    async def test_values_without_a_synchronous_managed_body_are_unchanged(self) -> None:
        @tool
        async def ready() -> str:
            """Already async."""
            return "ok"

        @tool
        def plain() -> str:
            """Synchronous."""
            return "ok"

        @functools.wraps(plain)
        def traced() -> str:
            return "traced " + plain()

        self.assertIs(awaitable_tool(ready), ready)
        self.assertIs(awaitable_tool("native"), "native")
        # Replacing this one would skip the author's own decorator.
        self.assertIs(awaitable_tool(traced), traced)

    async def test_offloaded_bodies_run_outside_the_event_loop_thread(self) -> None:
        @tool
        def where() -> bool:
            """Report whether this is the event loop's thread."""
            return threading.current_thread() is threading.main_thread()

        async def allow(context, _request):
            return context.next()

        def allow_sync(context, _request):
            return context.next()

        for hook in (allow, allow_sync):
            active, hooks = self.scope(hook)
            with self.subTest(hook=hook.__name__), active, hooks:
                self.assertTrue(await awaitable_tool(where)())
                self.assertFalse(await awaitable_tool(where, offload=True)())

    async def test_offloaded_stop_iteration_is_reported_instead_of_hanging(self) -> None:
        @tool
        def exhausted() -> str:
            """Leak an exhausted iterator."""
            return next(iter(()))

        with self.assertRaisesRegex(RuntimeError, "StopIteration"):
            await awaitable_tool(exhausted, offload=True)()

    async def test_a_hook_can_finish_before_the_tool_runs(self) -> None:
        @tool
        def charge() -> str:
            """Must not run."""
            raise AssertionError("the tool ran")

        async def stop(context, _request):
            return context.finish("cached")

        active, hooks = self.scope(stop)
        with active, hooks:
            self.assertEqual(await awaitable_tool(charge)(), "cached")

    async def test_compiled_units_can_call_synchronous_tools(self) -> None:
        @tool
        def lookup(topic: str) -> str:
            """Look up one topic."""
            return "found " + topic

        async def allow(context, _request):
            return context.next()

        host = HostServices()
        host.bind_tools({"lookup": lookup})
        active, hooks = self.scope(allow)
        with active, hooks:
            result = await host.handle({"op": "tool.call", "args": {"name": "lookup", "input": {"topic": "ants"}}})
        self.assertEqual(result, "found ants")

    async def test_approval_above_tool_still_awaits_hooks(self) -> None:
        @require_human_approval(message="Refund?")
        @tool
        def refund() -> str:
            """Refund one order."""
            return "refunded"

        async def allow(context, _request):
            return context.next()

        active, hooks = self.scope(allow)
        with patch("harnest.agent.approval._authorize", AsyncMock(return_value=None)), active, hooks:
            self.assertEqual(await refund(), "refunded")

    async def test_direct_synchronous_calls_explain_what_to_change(self) -> None:
        @tool
        def lookup() -> str:
            """Look up."""
            return "found"

        async def allow(context, _request):
            return context.next()

        active, hooks = self.scope(allow)
        with active, hooks, self.assertRaisesRegex(RuntimeError, "called the tool directly"):
            lookup()


if __name__ == "__main__":
    unittest.main()

"""``context.tool_call_id`` and ``context.idempotency_key`` in real ADK and LangGraph agents."""

from __future__ import annotations

import importlib.util
from pathlib import Path
import tempfile
import textwrap
import unittest

from fastapi.testclient import TestClient

from harnest import context
from harnest._tool_call import idempotency_key, tool_call_scope
from harnest.bundle import compile_artifact
from harnest.runtime import create_fastapi_app

import _subagent_fixture as fixture
from _session_store_fixture import write_session_store


FRAMEWORKS = [
    name for name, module in (("adk", "google.adk"), ("langgraph", "langgraph"))
    if importlib.util.find_spec(module) is not None
]


def _write(path: Path, value: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(textwrap.dedent(value).lstrip(), encoding="utf-8")


@unittest.skipUnless(FRAMEWORKS, "ADK or LangGraph is required")
class ToolCallIdentityTests(unittest.TestCase):

    def setUp(self) -> None:
        fixture.JOURNAL.clear()

    def client(self, framework: str, tmp: str) -> TestClient:
        root = Path(tmp) / "source"
        _write(root / "agent.py", f"""
            from harnest.agent import Agent
            from _subagent_fixture import model

            root_agent = Agent(name="lead", model=model({framework!r}, "lead"), instruction="Call tools.")
            """)
        _write(root / "tools" / "charge.py", """
            from harnest import context
            from harnest.agent import tool
            from _subagent_fixture import record


            @tool
            async def charge(topic: str) -> str:
                '''Record the identity a side-effecting call would use.'''

                record("call", (context.invocation_id, context.tool_call_id, context.idempotency_key))
                return "charged"
            """)
        _write(root / "instructions.md", "Call tools.\n")
        _write(root / "agent-card.yaml", "name: Charger\ndescription: Calls one tool.\nversion: 0.1.0\n")
        write_session_store(root)
        artifact = Path(tmp) / "artifact"
        compile_artifact(root, artifact, framework=framework)
        return TestClient(create_fastapi_app(artifact), raise_server_exceptions=True)

    def test_tools_see_the_framework_call_id_and_a_derived_key(self) -> None:
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as tmp:
                fixture.JOURNAL.clear()
                with self.client(framework, tmp) as client:
                    response = client.post("/responses", json={"input": "charge"})
                    self.assertEqual(response.status_code, 200, response.text)
                (invocation_id, call_id, key) = fixture.entries("call")[0]
                self.assertTrue(call_id)
                self.assertEqual(key, idempotency_key(invocation_id, call_id))


class ToolCallScopeTests(unittest.TestCase):

    def test_ids_are_scoped_and_keys_are_stable(self) -> None:
        from harnest._tool_call import current_tool_call_id

        self.assertIsNone(current_tool_call_id())
        with tool_call_scope("call-1"):
            self.assertEqual(current_tool_call_id(), "call-1")
            with tool_call_scope("call-2"):
                self.assertEqual(current_tool_call_id(), "call-2")
            self.assertEqual(current_tool_call_id(), "call-1")
        self.assertIsNone(current_tool_call_id())
        self.assertEqual(idempotency_key("run", "call"), idempotency_key("run", "call"))
        self.assertNotEqual(idempotency_key("run", "call"), idempotency_key("run2", "call"))

    def test_reading_outside_an_invocation_fails_like_other_context_values(self) -> None:
        with self.assertRaises(context.ContextUnavailableError):
            context.tool_call_id
        with self.assertRaises(context.ContextUnavailableError):
            context.idempotency_key


if __name__ == "__main__":
    unittest.main()

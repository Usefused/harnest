"""Portable graphs give the same result on ADK and LangGraph."""

from __future__ import annotations

import importlib.util
from pathlib import Path
import tempfile
import textwrap
import unittest
from unittest.mock import AsyncMock, patch

from fastapi.testclient import TestClient

from harnest.a2a import A2AClient, A2AResult
from harnest.bundle import compile_artifact
from harnest.runtime import create_fastapi_app

import _subagent_fixture as fixture
from _session_store_fixture import write_session_store


FRAMEWORKS = [
    name for name, module in (("adk", "google.adk"), ("langgraph", "langgraph"))
    if importlib.util.find_spec(module) is not None
]
_IMPORTS = """
from harnest.a2a import RemoteAgent
from harnest.agent import Agent
from harnest.graph import START, Edge, Event, Graph, Join
from _subagent_fixture import model, record

def left(text): return "left " + text
async def right(text): return {"right": text}
def finish(value):
    record("finish", value)
    return Event(message="done")
def agent(name): return Agent(name=name, model=model(FRAMEWORK, "researcher"), instruction="Answer.")
"""


@unittest.skipUnless(FRAMEWORKS, "ADK or LangGraph is required")
class GraphParityTests(unittest.TestCase):
    """Run one authored graph on every installed framework."""

    def run_graph(self, framework: str, graph: str, turns: int = 1) -> list[dict]:
        """Compile ``graph`` and return the response of each turn in one session."""

        fixture.JOURNAL.clear()
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "source"
            root.mkdir()
            (root / "agent.py").write_text(
                f"FRAMEWORK = {framework!r}\n{_IMPORTS}\n{textwrap.dedent(graph)}", encoding="utf-8"
            )
            (root / "instructions.md").write_text("Run the graph.\n", encoding="utf-8")
            (root / "agent-card.yaml").write_text(
                "name: Flow\ndescription: Runs a graph.\nversion: 0.1.0\n", encoding="utf-8"
            )
            write_session_store(root)
            artifact = Path(tmp) / "artifact"
            compile_artifact(root, artifact, framework=framework)
            with TestClient(create_fastapi_app(artifact), raise_server_exceptions=True) as client:
                client.post("/sessions", json={"id": "one"})
                return [
                    client.post("/responses", json={"input": f"q{turn}", "sessionId": "one"}).json()
                    for turn in range(turns)
                ]

    def assert_finish(self, graph: str, expected: list, turns: int = 1) -> None:
        """Check the value that reached the last node on each framework."""

        for framework in FRAMEWORKS:
            with self.subTest(framework=framework):
                responses = self.run_graph(framework, graph, turns)
                self.assertEqual(fixture.entries("finish"), expected)
                self.assertEqual([item["outputText"] for item in responses], ["done"] * turns)
                self.assertNotIn("_harnest_branches", str(responses))

    def test_join_passes_every_branch_by_name(self) -> None:
        self.assert_finish(
            """
            root_agent = Graph(
                name="flow", nodes={"a": left, "b": right, "both": Join(), "finish": finish},
                edges=[Edge(START, "a"), Edge(START, "b"), Edge("a", "both"), Edge("b", "both"), Edge("both", "finish")],
            )
            """,
            [{"a": "left q0", "b": {"right": "q0"}}, {"a": "left q1", "b": {"right": "q1"}}],
            turns=2,
        )

    def test_join_accepts_agents_nested_graphs_and_empty_outputs(self) -> None:
        # The nested graph repeats the outer names, and both frameworks share its state.
        self.assert_finish(
            """
            def empty(text): return Event(state_delta={"seen": True})
            inner = Graph(
                name="flow", nodes={"a": right, "y": left, "both": Join()},
                edges=[Edge(START, "a"), Edge(START, "y"), Edge("a", "both"), Edge("y", "both")],
            )
            root_agent = Graph(
                name="flow",
                nodes={"a": left, "helper": agent("helper"), "inner": inner, "empty": empty, "both": Join(), "finish": finish},
                edges=[
                    *(Edge(START, name) for name in ("a", "helper", "inner", "empty")),
                    *(Edge(name, "both") for name in ("a", "helper", "inner", "empty")),
                    Edge("both", "finish"),
                ],
            )
            """,
            [{"a": "left q0", "helper": "sub turn 1: q0", "inner": {"a": {"right": "q0"}, "y": "left q0"}, "empty": None}],
        )

    def test_join_starts_empty_on_each_pass_of_a_loop(self) -> None:
        self.assert_finish(
            """
            passes = []
            def begin(value): return f"pass {len(passes)}"
            def check(value):
                passes.append(value)
                return Event(output=passes, route="again" if len(passes) < 2 else "stop")
            root_agent = Graph(
                name="flow",
                nodes={"begin": begin, "a": left, "b": right, "both": Join(), "check": check, "finish": finish},
                edges=[
                    Edge(START, "begin"), Edge("begin", "a"), Edge("begin", "b"),
                    Edge("a", "both"), Edge("b", "both"), Edge("both", "check"),
                    Edge("check", "begin", route="again"), Edge("check", "finish", route="stop"),
                ],
            )
            """,
            [[{"a": f"left pass {n}", "b": {"right": f"pass {n}"}} for n in (0, 1)]],
        )

    def test_nodes_after_a_first_agent_run_and_see_its_answer(self) -> None:
        # "sub turn 1" also shows that the agent saw the user's message once.
        self.assert_finish(
            """
            root_agent = Graph(
                name="flow", nodes={"helper": agent("helper"), "finish": finish},
                edges=[Edge(START, "helper"), Edge("helper", "finish")],
            )
            """,
            ["sub turn 1: q0"],
        )

    def test_a_later_message_replaces_a_remote_agents_answer(self) -> None:
        result = A2AResult(text="remote answer", data=None, context_id="c", task_id=None, state="completed")
        nodes = 'RemoteAgent(name="stock", card_url="https://stock.example.com/card.json")'
        with (
            patch.object(A2AClient, "__aenter__", lambda self: AsyncMock(return_value=self)()),
            patch.object(A2AClient, "__aexit__", AsyncMock(return_value=None)),
            patch.object(A2AClient, "send", AsyncMock(return_value=result)),
        ):
            self.assert_finish(
                f"""
                root_agent = Graph(
                    name="flow", nodes={{"stock": {nodes}, "finish": finish}},
                    edges=[Edge(START, "stock"), Edge("stock", "finish")],
                )
                """,
                ["remote answer"],
            )
            for framework in FRAMEWORKS:
                with self.subTest(framework=framework, last=True):
                    [response] = self.run_graph(framework, f"""
                        root_agent = Graph(name="flow", nodes={{"stock": {nodes}}}, edges=[Edge(START, "stock")])
                        """)
                    self.assertEqual(response["outputText"], "remote answer")


if __name__ == "__main__":
    unittest.main()

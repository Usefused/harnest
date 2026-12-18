"""What the model, authored code, and clients see after a person denies a call."""

from __future__ import annotations

import importlib.util
import json
from pathlib import Path
import tempfile
import textwrap
import time
import unittest

from fastapi.testclient import TestClient

from harnest.agent.approval import (
    ApprovalDenied,
    ApprovalEnforcementError,
    ApprovalExpired,
    denial_result,
    require_human_approval,
)
from harnest.bundle import compile_artifact
from harnest.runtime import create_fastapi_app

import _subagent_fixture as fixture
from _session_store_fixture import write_session_store


FRAMEWORKS = [
    name for name, module in (("adk", "google.adk"), ("langgraph", "langgraph"))
    if importlib.util.find_spec(module) is not None
]
_IMPORTS = """
from harnest.agent import tool
from harnest.agent.approval import ApprovalDenied, request_human_approval, require_human_approval
from _subagent_fixture import record

"""
_DECORATED = """
@require_human_approval(message="Refund {topic}?"%s)
@tool
def refund(topic: str) -> str:
    '''Refund one order.'''

    record("refunded", topic)
    return "refunded " + topic
"""
_DYNAMIC = """
@tool
async def refund(topic: str) -> str:
    '''Refund one order.'''

    async with request_human_approval(action="refund", message="Refund?", arguments={"topic": topic}%s):
        record("refunded", topic)
    return "refunded " + topic
"""
_CALLER = """
@tool
async def close(topic: str) -> str:
    '''Refund the order, then close it.'''

    %s
    record("closed", topic)
    return "closed " + topic
"""
_END = ', on_deny="end_run"'


def _write(path: Path, value: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(textwrap.dedent(value).lstrip(), encoding="utf-8")


@unittest.skipUnless(FRAMEWORKS, "ADK or LangGraph is required")
class ApprovalDenialTests(unittest.TestCase):
    """Deny real suspended runs on both frameworks, with and without recovery."""

    def client(self, framework: str, tools: str, *, recover: bool = False, graph: bool = False) -> TestClient:
        """Compile one agent, or a graph with one step, and serve it."""

        fixture.JOURNAL.clear()
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        root = Path(temporary.name) / "source"
        names = [name for name in ("refund", "close") if f"def {name}(" in tools]
        prefix = "durable." if recover else ""
        target = (
            f'{prefix}Graph(name="lead", nodes={{"refund": refund}}, edges=[Edge(START, "refund")])'
            if graph else
            f'{prefix}Agent(name="lead", model=model("{framework}", "lead"), '
            f'instruction="Call tools.", tools=[{", ".join(names)}])'
        )
        _write(root / "agent.py", "\n".join((
            "from harnest import durable",
            "from harnest.agent import Agent",
            "from harnest.graph import START, Edge, Graph",
            "from _subagent_fixture import model",
            _IMPORTS, tools, f"root_agent = {target}", "",
        )))
        _write(root / "instructions.md", "Call tools.\n")
        _write(root / "agent-card.yaml", "name: Lead\ndescription: Calls tools.\nversion: 0.1.0\n")
        write_session_store(root)
        if recover:
            _write(root / "lifecycle/checkpoints.py", f"""
                from harnest import lifecycle
                from harnest.durability import SQLiteDurabilityStore

                @lifecycle.storage.durability
                def records(): return SQLiteDurabilityStore({str(root / "runs.db")!r})
                """)
        artifact = Path(temporary.name) / "artifact"
        compile_artifact(root, artifact, framework=framework)
        client = TestClient(create_fastapi_app(artifact, live_enabled=True), raise_server_exceptions=False)
        self.addCleanup(client.__exit__, None, None, None)
        return client.__enter__()

    def deny(self, client: TestClient, call: str = "refund") -> tuple[dict, dict]:
        """Deny the first approval and return the reply and the final response."""

        pending = client.post("/responses", json={"input": call}).json()
        self.assertEqual(pending["status"], "requires_action", pending)
        reply = client.post(f"/approvals/{pending['requiredAction']['id']}", json={"decision": "deny"})
        self.assertEqual(reply.status_code, 200, reply.text)
        self.assertEqual(
            client.post(
                f"/approvals/{pending['requiredAction']['id']}", json={"decision": "approve"}
            ).status_code // 100,
            4,
        )
        for _ in range(100):
            final = client.get(f"/responses/{pending['id']}", params={"sessionId": pending["sessionId"]}).json()
            if final.get("status") != "in_progress":
                break
            time.sleep(0.05)
        return reply.json(), final

    def cases(self):
        """Cover each framework with in-memory and stored approvals."""

        return [(framework, recover) for framework in FRAMEWORKS for recover in (False, True)]

    def test_the_model_is_told_and_the_run_completes(self) -> None:
        for framework, recover in self.cases():
            for source in (_DECORATED, _DYNAMIC):
                with self.subTest(framework=framework, recover=recover, dynamic=source is _DYNAMIC):
                    client = self.client(framework, source % "", recover=recover)
                    _reply, final = self.deny(client)
                    self.assertEqual(final["status"], "completed", final)
                    self.assertIn("did not approve", final["outputText"])
                    self.assertEqual(fixture.entries("refunded"), [])

    def test_the_run_can_end_instead(self) -> None:
        for framework, recover in self.cases():
            for source in (_DECORATED, _DYNAMIC):
                with self.subTest(framework=framework, recover=recover, dynamic=source is _DYNAMIC):
                    client = self.client(framework, source % _END, recover=recover)
                    reply, final = self.deny(client)
                    self.assertEqual(set(reply), {"id", "status"})
                    self.assertEqual((reply["status"], final["status"]), ("denied", "denied"))
                    self.assertEqual(final["outputText"], "")
                    self.assertEqual(fixture.entries("refunded"), [])
                    # The conversation stays usable after the run has ended.
                    again = client.post(
                        "/responses", json={"input": "refund", "sessionId": final["sessionId"]}
                    )
                    self.assertEqual(again.json()["status"], "requires_action", again.text)

    def test_code_that_calls_a_denied_tool_cannot_continue_by_accident(self) -> None:
        for framework, recover in self.cases():
            with self.subTest(framework=framework, recover=recover):
                tools = _DECORATED % "" + _CALLER % "await refund(topic)"
                _reply, final = self.deny(self.client(framework, tools, recover=recover), "close")
                self.assertEqual(final["status"], "completed", final)
                self.assertIn("did not approve", final["outputText"])
                self.assertEqual(fixture.entries("closed"), [])
            with self.subTest(framework=framework, recover=recover, handled=True):
                handled = "try:\n        await refund(topic)\n    except ApprovalDenied:\n        return 'kept open'"
                tools = _DECORATED % "" + _CALLER % handled
                _reply, final = self.deny(self.client(framework, tools, recover=recover), "close")
                self.assertIn("kept open", final["outputText"])

    def test_a_denied_graph_step_ends_the_run(self) -> None:
        # No model asked for this step, so there is nobody to tell.
        for framework, recover in self.cases():
            with self.subTest(framework=framework, recover=recover):
                client = self.client(framework, _DECORATED % "", recover=recover, graph=True)
                _reply, final = self.deny(client, "A1")
                self.assertEqual(final["status"], "denied")
                self.assertEqual(fixture.entries("refunded"), [])

    def test_streamed_responses_and_live_sessions_continue(self) -> None:
        for framework in FRAMEWORKS:
            for ending, status in (("", "completed"), (_END, "denied")):
                with self.subTest(framework=framework, status=status):
                    client = self.client(framework, _DECORATED % ending)
                    body = client.post("/responses", json={"input": "refund", "stream": True}).text
                    requested = json.loads(body.split("event: approval.requested\ndata: ")[1].split("\n")[0])
                    reply = client.post(
                        f"/approvals/{requested['approval']['id']}", json={"decision": "deny"}
                    )
                    self.assertEqual(reply.json()["status"], status, reply.text)
                    self.assertEqual(self.deny_live(client)["status"], status)
                    self.assertEqual(fixture.entries("refunded"), [])

    def live_decision(
        self, client: TestClient, *, decision: str, expect_durable: bool = False
    ) -> tuple[dict, dict]:
        """Submit one approval decision over WebSocket and return the request and completion."""

        with client.websocket_connect("/live") as socket:
            socket.send_json({"type": "connect"})
            socket.receive_json()
            socket.send_json({"type": "response.create", "input": "refund"})
            while (asked := socket.receive_json())["type"] != "approval.requested":
                self.assertNotEqual(asked["type"], "error", asked)
            if expect_durable:
                self.assertTrue(asked["approval"]["id"].startswith("dur_"), asked)
            requires = socket.receive_json()
            self.assertEqual(requires["status"], "requires_action", requires)
            socket.send_json({
                "type": "approval.decision",
                "responseId": asked["responseId"],
                "approvalId": asked["approval"]["id"],
                "decision": decision,
            })
            resolved = socket.receive_json()
            self.assertEqual(resolved["type"], "approval.resolved", resolved)
            self.assertEqual(resolved["decision"], decision, resolved)
            while (event := socket.receive_json())["type"] != "response.completed":
                self.assertNotEqual(event["type"], "error", event)
            return asked, event

    def deny_live(self, client: TestClient) -> dict:
        """Deny one call over a WebSocket and return the event that ends the response."""

        _asked, event = self.live_decision(client, decision="deny")
        return event

    def test_durable_agent_live_websocket_approve_and_deny(self) -> None:
        """Durable agents resolve dur_ approvals over /live for approve, tell_model, and end_run."""

        for framework in FRAMEWORKS:
            with self.subTest(framework=framework, mode="approve_and_tell_model"):
                client = self.client(framework, _DECORATED % "", recover=True)
                _asked, approved = self.live_decision(
                    client, decision="approve", expect_durable=True
                )
                self.assertEqual(approved["status"], "completed", approved)
                self.assertIn("refunded", approved["outputText"])
                self.assertEqual(len(fixture.entries("refunded")), 1)
                _asked, denied = self.live_decision(
                    client, decision="deny", expect_durable=True
                )
                self.assertEqual(denied["status"], "completed", denied)
                self.assertIn("did not approve", denied["outputText"])
                self.assertEqual(len(fixture.entries("refunded")), 1)
            with self.subTest(framework=framework, mode="end_run"):
                client = self.client(framework, _DECORATED % _END, recover=True)
                asked, denied = self.live_decision(
                    client, decision="deny", expect_durable=True
                )
                self.assertEqual(denied["status"], "denied", denied)
                polled = client.get(
                    f"/responses/{asked['responseId']}",
                    params={"sessionId": asked["sessionId"]},
                ).json()
                self.assertEqual(polled["status"], "denied", polled)
                self.assertEqual(fixture.entries("refunded"), [])

    def test_expired_approval_closes_plain_agent_response(self) -> None:
        """Plain agent responses leave requires_action once their approval expires."""

        expiring = _DECORATED % ", timeout_seconds=1"
        for framework in FRAMEWORKS:
            for stream in (False, True):
                with self.subTest(framework=framework, stream=stream):
                    client = self.client(framework, expiring, recover=False)
                    if stream:
                        body = client.post(
                            "/responses", json={"input": "refund", "stream": True}
                        ).text
                        requested = json.loads(
                            body.split("event: approval.requested\ndata: ")[1].split("\n")[0]
                        )
                        response_id = requested["responseId"]
                        session_id = requested["sessionId"]
                        approval_id = requested["approval"]["id"]
                    else:
                        pending = client.post("/responses", json={"input": "refund"}).json()
                        self.assertEqual(pending["status"], "requires_action", pending)
                        response_id = pending["id"]
                        session_id = pending["sessionId"]
                        approval_id = pending["requiredAction"]["id"]
                    final: dict = {}
                    for _ in range(80):
                        final = client.get(
                            f"/responses/{response_id}",
                            params={"sessionId": session_id},
                        ).json()
                        if final.get("status") not in {"requires_action", "in_progress"}:
                            break
                        time.sleep(0.05)
                    self.assertEqual(final.get("status"), "denied", final)
                    late = client.post(
                        f"/approvals/{approval_id}", json={"decision": "approve"}
                    )
                    self.assertEqual(late.status_code, 409, late.text)
                    self.assertEqual(fixture.entries("refunded"), [])
                    again = client.post(
                        "/responses", json={"input": "hello", "sessionId": session_id}
                    )
                    self.assertEqual(again.json()["status"], "completed", again.text)

    def test_durable_child_in_plain_graph_asks_and_continues(self) -> None:
        """A durable.Agent inside a plain Graph surfaces approvals and resumes later nodes."""

        for framework in FRAMEWORKS:
            with self.subTest(framework=framework):
                fixture.JOURNAL.clear()
                temporary = tempfile.TemporaryDirectory()
                self.addCleanup(temporary.cleanup)
                root = Path(temporary.name) / "source"
                _write(root / "agent.py", "\n".join((
                    "from harnest import durable",
                    "from harnest.graph import START, Edge, Event, Graph",
                    "from _subagent_fixture import model",
                    _IMPORTS,
                    _DECORATED % "",
                    "def summary(answer: str) -> Event:",
                    "    '''Wrap the child answer so the test observes graph continuation.'''",
                    "    return Event(message=f'Summary: {answer}')",
                    f'worker = durable.Agent(name="worker", model=model("{framework}", "lead"), '
                    'instruction="Call tools.", tools=[refund])',
                    'root_agent = Graph(name="lead", nodes={"worker": worker, "summary": summary}, '
                    'edges=[Edge(START, "worker"), Edge("worker", "summary")])',
                    "",
                )))
                _write(root / "instructions.md", "Call tools.\n")
                _write(root / "agent-card.yaml", "name: Lead\ndescription: Plain graph.\nversion: 0.1.0\n")
                write_session_store(root)
                _write(root / "lifecycle/checkpoints.py", f"""
                    from harnest import lifecycle
                    from harnest.durability import SQLiteDurabilityStore

                    @lifecycle.storage.durability
                    def records(): return SQLiteDurabilityStore({str(root / "runs.db")!r})
                    """)
                artifact = Path(temporary.name) / "artifact"
                compile_artifact(root, artifact, framework=framework)
                with TestClient(
                    create_fastapi_app(artifact, live_enabled=True),
                    raise_server_exceptions=False,
                ) as client:
                    pending = client.post("/responses", json={"input": "refund"}).json()
                    self.assertEqual(pending["status"], "requires_action", pending)
                    self.assertEqual(fixture.entries("refunded"), [])
                    approved = client.post(
                        f"/approvals/{pending['requiredAction']['id']}",
                        json={"decision": "approve"},
                    ).json()
                    self.assertEqual(approved["status"], "completed", approved)
                    self.assertIn("Summary:", approved["outputText"])
                    self.assertIn("refunded", approved["outputText"])
                    self.assertEqual(len(fixture.entries("refunded")), 1)
                    pending_deny = client.post("/responses", json={"input": "refund"}).json()
                    self.assertEqual(pending_deny["status"], "requires_action", pending_deny)
                    denied = client.post(
                        f"/approvals/{pending_deny['requiredAction']['id']}",
                        json={"decision": "deny"},
                    ).json()
                    self.assertEqual(denied["status"], "completed", denied)
                    self.assertIn("Summary:", denied["outputText"])
                    self.assertIn("did not approve", denied["outputText"])
                    self.assertEqual(len(fixture.entries("refunded")), 1)


class ApprovalPolicyTests(unittest.TestCase):
    """Keep the setting narrow and the result free of request data."""

    def test_only_known_settings_are_accepted(self) -> None:
        with self.assertRaisesRegex(ValueError, "on_deny must be"):
            require_human_approval(message="Refund?", on_deny="ignore")  # type: ignore[arg-type]

    def test_only_a_denial_is_reported_to_the_model(self) -> None:
        denied = ApprovalDenied("approval was denied")
        self.assertEqual(denial_result(denied)["status"], "denied")
        denied.on_deny = "end_run"
        for error in (denied, ApprovalExpired("late"), ApprovalEnforcementError("no"), ValueError("no")):
            with self.subTest(error=type(error).__name__):
                self.assertIsNone(denial_result(error))


if __name__ == "__main__":
    unittest.main()

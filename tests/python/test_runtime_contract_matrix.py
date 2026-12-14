"""Verify transport, ownership and lifecycle contracts across compiled runtimes."""

import asyncio
from contextlib import contextmanager
import importlib.util
import tempfile
import textwrap
import unittest
from pathlib import Path
from unittest.mock import patch

from fastapi.testclient import TestClient

from _session_store_fixture import write_session_store
from harnest.application import CompiledApplication
from harnest.bundle import compile_artifact
from harnest import context
from harnest.eval_online import SQLiteEvalStore
from harnest.credentials import Credential, CredentialProvider
from harnest.lifecycle import LifecycleListener
from harnest.neutral_runtime import (
    AgentInfo,
    InvocationRequest,
    InvocationResult,
)
from harnest.runtime import _runtime_driver, create_fastapi_app
from harnest.session import InMemorySessionStore


ADK_AVAILABLE = importlib.util.find_spec("google.adk") is not None
LANGGRAPH_AVAILABLE = importlib.util.find_spec("langgraph") is not None


def _write(path: Path, value: str) -> None:
    """Write one dedented authored fixture and create required parent folders."""

    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(textwrap.dedent(value).lstrip(), encoding="utf-8")


def _write_contract_agent(root: Path) -> None:
    """Create one portable graph that exercises success, failure, and approval."""

    _write(
        root / "agent.py",
        """
        from harnest.agent.approval import request_human_approval
        from harnest.graph import START, Edge, Event, Graph


        async def protected_send(value: str) -> str:
            '''Protect one deterministic operation behind dynamic approval.'''

            async with request_human_approval(
                action="contract.send",
                message="Approve sending the record?",
                arguments={"value": value},
            ):
                return f"approved:{value}"


        async def execute(value):
            '''Produce success, failure, or suspension from the fixture input.'''

            if value == "explode":
                raise RuntimeError("private backend detail")
            if value.startswith("approve:"):
                value = await protected_send(value.removeprefix("approve:"))
            return Event(output=value, message=value)


        root_agent = Graph(
            name="contract_graph",
            nodes={"execute": execute},
            edges=(Edge(START, "execute"),),
        )
        """,
    )
    _write(
        root / "agent-card.yaml",
        """
        name: Contract graph
        description: Exercises the portable runtime contract.
        version: 0.1.0
        """,
    )
    write_session_store(root)


def _write_contract_extensions(root: Path) -> None:
    """Exercise authenticated routes, feedback and mixed evaluation from a bundle."""

    _write(
        root / "lifecycle" / "evals_improvement.py",
        f"""
        from harnest import lifecycle
        from harnest.eval_online import EvaluationDecision, SQLiteEvalStore

        @lifecycle.storage.custom("quality")
        def quality():
            return SQLiteEvalStore({str(root.parent / "quality.db")!r}, namespace="contract")

        @lifecycle.evals.online(store="quality", metadata_keys=("source",), conversation_secret=b"x" * 32)
        def select(event):
            if event.transport == "custom_http" and event.metadata.get("source") == "custom":
                return EvaluationDecision.defer(metrics={{"external": "2"}})
            return EvaluationDecision.evaluate(metrics=["completed"])
        """,
    )
    _write(
        root / "lifecycle" / "feedback.py",
        f"""
        from harnest import lifecycle
        from harnest.feedback import Feedback, SQLiteFeedbackStore

        @lifecycle.storage.custom("votes")
        def votes():
            return SQLiteFeedbackStore({str(root.parent / "votes.sqlite3")!r})

        @lifecycle.feedback.configure
        def feedback():
            return Feedback(store="votes", prompt="Solved?")
        """,
    )

    _write(
        root / "lifecycle" / "gateway.py",
        """
        from fastapi import APIRouter, Request
        from harnest import lifecycle
        from harnest.runtime_auth import AuthPrincipal, AuthenticationError


        @lifecycle.authenticate
        def authenticate(connection, principal):
            '''Resolve fixture identity from one explicit request header.'''

            del principal
            user_id = connection.headers.get("x-user")
            if not user_id:
                raise AuthenticationError()
            return AuthPrincipal(user_id, {"harnest:feedback:review": user_id == "bob"})


        @lifecycle.http_routes
        def http_routes(agent):
            '''Expose a business endpoint through the shared root invoker.'''

            router = APIRouter(prefix="/business")

            @router.post("/invoke")
            async def invoke(request: Request):
                '''Map one business request onto the compiled root agent.'''

                payload = await request.json()
                response = await agent.invoke(
                    connection=request,
                    input=payload["input"],
                    session_id=payload.get("sessionId"),
                    metadata={"source": "custom"},
                )
                return response.as_dict()

            return router
        """,
    )


def _common_response(value: dict) -> dict:
    """Select transport guarantees without comparing native graph result shapes."""

    # ADK emits the portable Graph's scalar result, while LangGraph retains its
    # native state mapping. That established result detail is not a wire drift.
    return {
        "status": value["status"],
        "outputText": value["outputText"],
        "hasOutput": bool(value["output"]),
        "metadata": value["metadata"],
    }


def _exercise_http_contract(client: TestClient, framework: str) -> dict:
    """Exercise public routes, discovery and ownership against one compiled backend."""

    alice = {"x-user": "alice"}
    bob = {"x-user": "bob"}
    session_id = f"owned-{framework}"
    unauthorized_response = client.post("/responses", json={"input": "hello"})
    unauthorized_custom = client.post(
        "/business/invoke", json={"input": "hello"}
    )
    created = client.post(
        "/sessions", headers=alice, json={"id": session_id, "state": {"count": 1}}
    )
    hidden_session = client.get(f"/sessions/{session_id}", headers=bob)
    hidden_response = client.post(
        "/responses",
        headers=bob,
        json={"input": "hello", "sessionId": session_id},
    )
    hidden_custom = client.post(
        "/business/invoke",
        headers=bob,
        json={"input": "hello", "sessionId": session_id},
    )
    invalid_response = client.post("/responses", headers=alice, json={})
    standard = client.post(
        "/responses",
        headers=alice,
        json={
            "input": "hello",
            "sessionId": session_id,
            "metadata": {"source": "responses"},
        },
    )
    custom = client.post(
        "/business/invoke",
        headers=alice,
        json={"input": "custom", "sessionId": session_id},
    )
    feedback_path = f"/responses/{standard.json()['id']}/feedback?sessionId={session_id}"
    saved = client.put(feedback_path, headers=alice, json={"rating": "positive"})
    foreign = client.get(feedback_path, headers=bob)
    denied = client.get("/feedback/inbox", headers=alice)
    inbox = client.get("/feedback/inbox", headers=bob)
    documented_routes = client.get("/openapi.json", headers=alice).json()["paths"]
    failed = client.post(
        "/responses",
        headers=alice,
        json={"input": "explode", "sessionId": session_id},
    )
    failed_custom = client.post(
        "/business/invoke",
        headers=alice,
        json={"input": "explode", "sessionId": session_id},
    )
    approval_session = f"approval-{framework}"
    client.post("/sessions", headers=alice, json={"id": approval_session})
    required = client.post(
        "/business/invoke",
        headers=alice,
        json={"input": "approve:record", "sessionId": approval_session},
    )
    required_value = required.json()
    resumed = client.post(
        f"/approvals/{required_value['requiredAction']['id']}",
        headers=alice,
        json={"decision": "approve"},
    )

    # Compare only stable public fields; response and approval identifiers are
    # deliberately generated independently by each runtime instance.
    return {
        "unauthorized": (
            unauthorized_response.status_code,
            unauthorized_custom.status_code,
        ),
        "session": {
            "create": created.status_code,
            "owner": created.json()["userId"],
            "state": created.json()["state"],
            "hidden": (
                hidden_session.status_code,
                hidden_response.status_code,
                hidden_custom.status_code,
            ),
        },
        "invalid": (
            invalid_response.status_code,
            invalid_response.json()["detail"],
        ),
        "standard": _common_response(standard.json()),
        "feedback": (saved.status_code, saved.json()["form"]["prompt"], foreign.status_code, denied.status_code, inbox.json()["positive"]),
        "custom": _common_response(custom.json()),
        "customRoute": (custom.status_code, "/business/invoke" in documented_routes),
        "failure": (
            failed.status_code,
            "private backend detail" in failed.text,
            failed_custom.status_code,
            "private backend detail" in failed_custom.text,
        ),
        "approval": {
            "requested": required.status_code,
            "status": required_value["status"],
            "action": required_value["requiredAction"]["action"],
            "completed": resumed.status_code,
            "result": _common_response(resumed.json()),
        },
    }


class ManagedRuntimeContractTests(unittest.TestCase):
    def test_adk_and_langgraph_share_the_non_streaming_http_contract(self):
        """Assert each backend's contract, then compare when both are installed."""

        available = [
            framework
            for framework, installed in (
                ("adk", ADK_AVAILABLE),
                ("langgraph", LANGGRAPH_AVAILABLE),
            )
            if installed
        ]
        # Consolidated route coverage must still run with only one optional backend.
        if not available:
            self.skipTest("ADK or LangGraph is required for the runtime matrix")

        outcomes = {}
        for framework in available:
            with (
                self.subTest(framework=framework),
                tempfile.TemporaryDirectory() as tmp,
            ):
                root = Path(tmp) / "source"
                artifact = Path(tmp) / "artifact"
                _write_contract_agent(root)
                _write_contract_extensions(root)
                compile_artifact(root, artifact, framework=framework)
                with TestClient(
                    create_fastapi_app(artifact), raise_server_exceptions=False
                ) as client:
                    outcomes[framework] = _exercise_http_contract(client, framework)
                    agent_id = client.get("/agent", headers={"x-user":"alice"}).json()["id"]
                store = SQLiteEvalStore(Path(tmp) / "quality.db", namespace="contract")
                page = asyncio.run(store.evaluations(agent_id))
                self.assertGreater(page.scored, 0)
                self.assertTrue(any(row.outcome == "completed" for row in page.items))
                # The custom route runs twice in one chat and resumes an approval in another.
                pending = asyncio.run(store.evaluations(agent_id, mode="defer"))
                self.assertEqual((pending.pending, pending.scored), (3, 0))
                groups = {row.assignment.conversation_id for row in pending.items}
                self.assertNotIn(None, groups)
                self.assertEqual(len(groups), 2)
                self.assertCountEqual([row.outcome for row in pending.items], ["completed", "failed", "completed"])
                self._assert_http_contract(outcomes[framework])

        # Per-backend assertions remain useful when parity cannot be evaluated.
        if len(outcomes) == 2:
            self.assertEqual(outcomes["adk"], outcomes["langgraph"])

    def _assert_http_contract(self, outcome: dict) -> None:
        """Keep concrete route guarantees so identical regressions cannot pass parity."""

        self.assertEqual(outcome["unauthorized"], (401, 401))
        self.assertEqual(outcome["feedback"], (200, "Solved?", 404, 403, 1))
        self.assertEqual(outcome["session"]["hidden"], (404, 404, 404))
        self.assertEqual(outcome["failure"], (500, False, 500, False))
        self.assertEqual(outcome["approval"]["status"], "requires_action")
        self.assertEqual(
            outcome["approval"]["result"]["outputText"],
            "approved:record",
        )
        # These replace the separate compiled custom-route test in test_frameworks.
        self.assertEqual(outcome["customRoute"], (200, True))
        self.assertEqual(outcome["custom"], {
            "status": "completed", "outputText": "custom", "hasOutput": True,
            "metadata": {"source": "custom"},
        })


class RecordingStore(InMemorySessionStore):
    """Record storage ownership without changing the in-memory contract."""

    def __init__(self, events: list[str]) -> None:
        """Retain the shared journal used to assert lifecycle ordering."""

        super().__init__()
        self._events = events

    async def start(self) -> None:
        """Record when the runtime accepts ownership of storage."""

        self._events.append("storage:start")

    async def close(self) -> None:
        """Record storage cleanup after the wrapped backend has closed."""

        self._events.append("storage:close")
        await super().close()


class RecordingCredentialProvider(CredentialProvider):
    """Record private provider lifetime around the composed runtime."""

    def __init__(self, events: list[str]) -> None:
        """Retain the shared journal used to assert lifecycle ordering."""

        self._events = events

    async def start(self) -> None:
        """Record provider startup before lifecycle resources are entered."""

        self._events.append("credentials:start")

    async def resolve(self, _request) -> Credential | None:
        """Return a harmless value when a fixture resolves credentials."""

        return Credential("fixture")

    async def close(self) -> None:
        """Record provider cleanup after all other owned resources."""

        self._events.append("credentials:close")


class RecordingDriver:
    """Minimal backend that exposes ordering through invocation and close."""

    def __init__(self, events: list[str]) -> None:
        """Retain the shared journal and describe a LangGraph backend."""

        self._events = events
        self.info = AgentInfo(
            id="root",
            name="root",
            description="fixture",
            card={},
            framework="langgraph",
            mode="managed",
        )

    async def invoke(self, request: InvocationRequest) -> InvocationResult:
        """Record the innermost execution after outer resources have started."""

        self._events.append("backend:invoke")
        return InvocationResult(
            text="ok",
            events=({"type": "message", "text": "ok"},),
            result="ok",
            session_id=request.session_id,
            metadata=request.metadata,
        )

    async def get_session(self, *, session_id: str, user_id: str) -> None:
        """Model an externally established session without a plugin snapshot."""

        return None

    async def close(self) -> None:
        """Record framework shutdown before outer resource cleanup."""

        self._events.append("backend:close")


class RuntimeCompositionContractTests(unittest.TestCase):
    def test_extensions_own_storage_and_backend_in_documented_order(self):
        """Verify storage ownership and lifecycle order through an invocation."""

        events: list[str] = []
        backend = RecordingDriver(events)
        store = RecordingStore(events)
        provider = RecordingCredentialProvider(events)

        @contextmanager
        def application_resource():
            """Record an application resource lifetime around invocation work."""

            events.append("resource:start")
            try:
                yield object()
            finally:
                events.append("resource:close")

        listener = LifecycleListener(
            "resource", application_resource, 0, "resources.py", 1, "resource"
        )

        def before(_lifecycle, value):
            """Prove custom storage is started before lifecycle access begins."""

            events.append(f"before:{context.storage('users') is store}")
            return value

        before_listener = LifecycleListener(
            "before_invoke", before, 0, "before.py", 1, "before"
        )
        application = CompiledApplication(
            name="root",
            framework="langgraph",
            mode="managed",
            target=object(),
            lifecycle_extensions=(listener, before_listener),
            session_store=store,
            custom_stores={"users": store},
            credential_provider=provider,
        )
        with patch(
            "harnest.frameworks.langgraph.runtime.LangGraphRuntimeDriver", return_value=backend
        ):
            runtime = _runtime_driver(application)

        request = InvocationRequest(
            input="hello",
            user_id="alice",
            session_id="session",
            invocation_id="invocation",
            metadata={},
            state_delta={},
        )
        async def exercise_runtime():
            """Create the session that real transports establish before invocation."""

            await store.create(
                session_id=request.session_id,
                user_id=request.user_id,
                state={},
            )
            result = await runtime.invoke(request)
            await runtime.close()
            return result

        result = asyncio.run(exercise_runtime())

        self.assertEqual(result.text, "ok")
        self.assertEqual(
            events,
            [
                "storage:start",
                "credentials:start",
                "resource:start",
                "before:True",
                "backend:invoke",
                "backend:close",
                "resource:close",
                "credentials:close",
                "storage:close",
            ],
        )


if __name__ == "__main__":
    unittest.main()

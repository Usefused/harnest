"""Verify modular HTTP route mounting, lazy imports, and opt-in transport defaults."""

from __future__ import annotations

import importlib.util
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
from typing import Any, AsyncIterator
import unittest

from fastapi.testclient import TestClient
from starlette.websockets import WebSocketDisconnect

from harnest.neutral_runtime import (
    AgentInfo,
    InvocationRequest,
    InvocationResult,
    RuntimeEvent,
    SessionMessage,
    SessionRecord,
    create_neutral_app,
)
from harnest.server_config import (
    DEFAULT_SERVER_CONFIG,
    DEFAULT_SERVER_YAML,
    load_server_config,
    project_server_config_yaml,
)


class _MinimalDriver:
    """Minimal in-memory RuntimeDriver used to verify HTTP kernel modularity."""

    def __init__(self, *, a2a_card: bool = False) -> None:
        """Initialize an optional A2A REST card for transport enablement tests."""

        card: dict[str, Any] = {
            "name": "Minimal Agent",
            "description": "Modular HTTP test fixture",
            "version": "1.0.0",
        }
        if a2a_card:
            card["supportedInterfaces"] = [
                {
                    "url": "http://testserver/a2a",
                    "protocolBinding": "HTTP+JSON",
                    "protocolVersion": "1.0",
                }
            ]
            card["capabilities"] = {"streaming": True}
            card["defaultInputModes"] = ["text/plain"]
            card["defaultOutputModes"] = ["text/plain"]
            card["skills"] = [
                {
                    "id": "echo",
                    "name": "Echo",
                    "description": "Echo text",
                    "tags": ["test"],
                }
            ]
        self.info = AgentInfo(
            id="minimal-agent",
            name="Minimal Agent",
            description="Modular HTTP test fixture",
            card=card,
        )
        self.sessions: dict[tuple[str, str], SessionRecord] = {}
        self.closed = False

    async def create_session(
        self,
        *,
        session_id: str,
        user_id: str,
        state: dict[str, Any],
    ) -> SessionRecord:
        """Create one caller-scoped session record in memory."""

        record = SessionRecord(id=session_id, user_id=user_id, state=dict(state))
        self.sessions[(user_id, session_id)] = record
        return record

    async def list_sessions(
        self,
        *,
        user_id: str,
        after: str | None = None,
        limit: int = 100,
    ) -> tuple[SessionRecord, ...]:
        """List stored sessions owned by ``user_id``."""

        items = [
            rec
            for (owner, _sid), rec in sorted(self.sessions.items())
            if owner == user_id and (after is None or rec.id > after)
        ]
        return tuple(items[:limit])

    async def get_session(
        self, *, session_id: str, user_id: str
    ) -> SessionRecord | None:
        """Return one owned session or None when absent."""

        return self.sessions.get((user_id, session_id))

    async def get_session_messages(
        self, *, session_id: str, user_id: str
    ) -> tuple[SessionMessage, ...] | None:
        """Return an empty transcript for owned sessions."""

        if (user_id, session_id) not in self.sessions:
            return None
        return ()

    async def update_session(
        self, *, session_id: str, user_id: str, state_delta: dict[str, Any]
    ) -> SessionRecord | None:
        """Merge a state delta into one existing session."""

        existing = self.sessions.get((user_id, session_id))
        if existing is None:
            return None
        updated = SessionRecord(
            id=existing.id,
            user_id=existing.user_id,
            state={**existing.state, **state_delta},
        )
        self.sessions[(user_id, session_id)] = updated
        return updated

    async def delete_session(self, *, session_id: str, user_id: str) -> bool:
        """Delete one owned session from memory."""

        return self.sessions.pop((user_id, session_id), None) is not None

    async def invoke(self, request: InvocationRequest) -> InvocationResult:
        """Return a deterministic echo response for HTTP transport tests."""

        text = str(request.input)
        return InvocationResult(
            text=text,
            session_id=request.session_id,
            events=({"type": "message", "text": text},),
            result=None,
            metadata={},
        )

    async def stream(
        self, request: InvocationRequest
    ) -> AsyncIterator[RuntimeEvent]:
        """Emit one text event matching ``invoke``."""

        yield {"type": "message", "text": str(request.input)}

    async def close(self) -> None:
        """Record shutdown completion."""

        self.closed = True


class ModularHTTPKernelTests(unittest.TestCase):
    """Verify core-only defaults, lazy optional imports, and dynamic opt-in mounting."""

    def test_minimal_app_mounts_only_core_and_configured_routes(self) -> None:
        """Default minimal app omits live, A2A, AG-UI, Playground, durability, feedback, and online evals."""

        driver = _MinimalDriver(a2a_card=True)
        with TestClient(create_neutral_app(driver)) as client:
            self.assertEqual(client.get("/healthz").json(), {"status": "ok"})
            agent = client.get("/agent").json()
            endpoints = agent["endpoints"]
            for required in ("responses", "responseStatus", "sessions", "sessionMessages"):
                self.assertIn(required, endpoints)
            for optional in (
                "live",
                "agui",
                "agentCard",
                "playground",
                "feedback",
                "feedbackInbox",
                "onlineEvaluations",
            ):
                self.assertNotIn(optional, endpoints)

            # Core session and response endpoints work out of the box.
            created = client.post("/sessions", json={"id": "s1"})
            self.assertEqual(created.status_code, 201)
            reply = client.post("/responses", json={"sessionId": "s1", "input": "ping"})
            self.assertEqual(reply.status_code, 200)
            self.assertEqual(reply.json()["outputText"], "ping")

            # Disabled optional transports and surfaces are absent.
            self.assertEqual(client.get("/").status_code, 404)
            self.assertEqual(client.get("/_harnest/playground.js").status_code, 404)
            self.assertEqual(client.get("/.well-known/agent-card.json").status_code, 404)
            self.assertEqual(client.post("/a2a/message:send", json={}).status_code, 404)
            self.assertEqual(client.post("/agui", json={"messages": []}).status_code, 404)
            self.assertEqual(
                client.post("/responses/r1/signals/ready", json={}).status_code, 404
            )
            self.assertEqual(
                client.get("/responses/r1/steps", params={"sessionId": "s1"}).status_code,
                404,
            )
            self.assertEqual(
                client.get(
                    "/responses/r1/feedback", params={"sessionId": "s1"}
                ).status_code,
                404,
            )
            self.assertEqual(client.get("/evaluations/online").status_code, 404)
            with self.assertRaises(WebSocketDisconnect) as closed:
                with client.websocket_connect("/live"):
                    self.fail("disabled /live websocket must close")
            self.assertEqual(closed.exception.code, 1008)

    def test_optional_asset_and_continuation_modules_can_be_disabled(self) -> None:
        """Turning off assets and continuations unmounts their routes and hides discovery keys."""

        app = create_neutral_app(
            _MinimalDriver(),
            assets_enabled=False,
            continuations_enabled=False,
        )
        with TestClient(app) as client:
            endpoints = client.get("/agent").json()["endpoints"]
            for key in ("assets", "asset", "approvals", "clientTools"):
                self.assertNotIn(key, endpoints)
            self.assertEqual(client.post("/sessions/s1/assets", content=b"x").status_code, 404)
            self.assertEqual(client.post("/approvals/a1", json={"decision": "approve"}).status_code, 404)
            self.assertEqual(client.post("/client-tools/t1", json={"output": "x"}).status_code, 404)

    def test_disabled_optional_modules_are_not_imported_in_fresh_subprocess(self) -> None:
        """Constructing a minimal neutral app never imports disabled transport or review modules."""

        src_dir = str(Path(__file__).resolve().parents[2] / "src")
        probe = (
            "import json, sys\n"
            "from harnest.neutral_runtime import AgentInfo, create_neutral_app\n"
            "class D:\n"
            "    info = AgentInfo(id='a', name='A', description='d', card={'name': 'A', 'description': 'd'})\n"
            "create_neutral_app(D())\n"
            "forbidden = [\n"
            "    'harnest.runtime_a2a',\n"
            "    'harnest.runtime_agui',\n"
            "    'harnest.runtime_live',\n"
            "    'harnest.feedback_http',\n"
            "    'harnest.feedback_runtime',\n"
            "    'harnest._eval_online_http',\n"
            "    'harnest._eval_components',\n"
            "    'harnest.playground',\n"
            "    'harnest.http_routes',\n"
            "    'harnest.runtime_durable_actions',\n"
            "]\n"
            "loaded = [name for name in forbidden if name in sys.modules]\n"
            "print(json.dumps({'loaded': loaded}))\n"
        )
        env = {**os.environ, "PYTHONPATH": src_dir}
        result = subprocess.run(
            [sys.executable, "-c", probe],
            capture_output=True,
            text=True,
            check=True,
            env=env,
        )
        payload = json.loads(result.stdout)
        self.assertEqual(payload["loaded"], [])

    def test_enabling_optional_transports_mounts_routes_and_advertises_on_agent(self) -> None:
        """Opting into A2A, AG-UI, live, and Playground mounts each surface and updates /agent."""

        app = create_neutral_app(
            _MinimalDriver(a2a_card=True),
            a2a_enabled=True,
            agui_enabled=True,
            live_enabled=True,
            playground_enabled=True,
        )
        with TestClient(app) as client:
            endpoints = client.get("/agent").json()["endpoints"]
            self.assertEqual(endpoints["agentCard"], "/.well-known/agent-card.json")
            self.assertEqual(endpoints["agui"], "/agui")
            self.assertEqual(endpoints["live"], "/live")
            self.assertEqual(endpoints["playground"], "/")

            # Each opted-in surface responds live.
            self.assertEqual(client.get("/.well-known/agent-card.json").status_code, 200)
            self.assertEqual(client.get("/a2a/tasks", headers={"A2A-Version": "1.0"}).status_code, 200)
            agui = client.post("/agui", json={"messages": [], "state": {}})
            self.assertEqual(agui.status_code, 200)
            self.assertIn("RUN_FINISHED", agui.text)
            self.assertEqual(client.get("/").status_code, 200)
            with client.websocket_connect("/live") as socket:
                socket.send_json({"type": "connect"})
                self.assertEqual(socket.receive_json()["type"], "session.connected")
                socket.send_json({"type": "session.close"})

    def test_server_config_defaults_opt_in_optional_transports_and_production_playground(self) -> None:
        """ServerConfig and DEFAULT_SERVER_YAML disable a2a, agui, live, framework_server, and playground by default."""

        self.assertFalse(DEFAULT_SERVER_CONFIG.a2a)
        self.assertFalse(DEFAULT_SERVER_CONFIG.agui)
        self.assertFalse(DEFAULT_SERVER_CONFIG.live)
        self.assertFalse(DEFAULT_SERVER_CONFIG.framework_server)
        self.assertFalse(DEFAULT_SERVER_CONFIG.playground.enabled)

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            default_path = root / "server.yaml"
            default_path.write_text(DEFAULT_SERVER_YAML, encoding="utf-8")
            loaded = load_server_config(default_path)
            self.assertFalse(loaded.a2a)
            self.assertFalse(loaded.agui)
            self.assertFalse(loaded.live)
            self.assertFalse(loaded.framework_server)
            self.assertFalse(loaded.playground.enabled)

            (root / "config.yaml").write_text(
                "server:\n  a2a: ${A2A}\n  agui: true\n  frameworkServer: ${FRAMEWORK_SERVER}\n",
                encoding="utf-8",
            )
            default_path.unlink()
            projected = project_server_config_yaml(root)
            compiled = root / "compiled-server.yaml"
            compiled.write_text(projected, encoding="utf-8")
            enabled = load_server_config(
                compiled, environment={"A2A": "true", "FRAMEWORK_SERVER": "true"}
            )
            self.assertTrue(enabled.a2a)
            self.assertTrue(enabled.agui)
            self.assertTrue(enabled.framework_server)

    @unittest.skipUnless(
        importlib.util.find_spec("google.adk") is not None,
        "google-adk is not installed",
    )
    def test_advanced_adk_defaults_to_neutral_server_and_opts_into_framework_server(
        self,
    ) -> None:
        """Advanced ADK uses Harnest's neutral server by default and errors when unsupported modes opt in."""

        from _session_store_fixture import write_session_store
        from harnest.bundle import compile_artifact
        from harnest.runtime import AgentRuntimeError, create_fastapi_app

        advanced_source = (
            "from google.adk.agents import BaseAgent\n"
            "from google.adk.events import Event\n"
            "from google.genai import types\n"
            "from harnest.agent import Agent\n\n"
            "class EchoRoot(BaseAgent):\n"
            "    async def _run_async_impl(self, _context):\n"
            "        yield Event(author=self.name, content=types.Content(role='model', parts=[types.Part(text='neutral ok')]))\n\n"
            "root_agent = Agent.advanced(EchoRoot(name='echo_root'))\n"
        )
        managed_source = (
            "from harnest.agent import Agent\n"
            "root_agent = Agent(name='managed_root', model='gemini-test')\n"
        )
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            adv_src = root / "adv-src"
            adv_out = root / "adv-out"
            adv_src.mkdir()
            (adv_src / "agent.py").write_text(advanced_source, encoding="utf-8")
            (adv_src / "instructions.md").write_text("Answer clearly.\n", encoding="utf-8")
            (adv_src / "agent-card.yaml").write_text(
                "name: Echo\ndescription: Fixture\nversion: 1.0.0\n",
                encoding="utf-8",
            )
            write_session_store(adv_src)
            compile_artifact(adv_src, adv_out, framework="adk", mode="advanced")

            # Default framework_server=False serves advanced ADK on Harnest's neutral server.
            with TestClient(
                create_fastapi_app(adv_out, bind_host="testserver")
            ) as client:
                self.assertEqual(client.post("/run", json={}).status_code, 404)
                self.assertEqual(client.get("/list-apps").status_code, 404)
                self.assertNotIn("adkRun", client.get("/agent").json()["endpoints"])
                reply = client.post("/responses", json={"input": "hello"})
                self.assertEqual(reply.status_code, 200, reply.text)
                self.assertEqual(reply.json()["outputText"], "neutral ok")

            # Explicit framework_server=True serves ONLY ADK's native server (no neutral routes).
            with TestClient(
                create_fastapi_app(
                    adv_out,
                    bind_host="testserver",
                    framework_server=True,
                    playground_enabled=True,
                )
            ) as client:
                self.assertEqual(client.get("/healthz").status_code, 200)
                self.assertEqual(client.get("/list-apps").status_code, 200)
                for neutral_path in (
                    "/agent",
                    "/sessions",
                    "/responses",
                    "/",
                    "/_harnest/playground.js",
                ):
                    self.assertEqual(client.get(neutral_path).status_code, 404, neutral_path)

            # Building the native ADK server directly never imports harnest._http or playground.
            src_dir = str(Path(__file__).resolve().parents[2] / "src")
            probe = (
                "import json, sys\n"
                "from harnest.frameworks.adk.server import _build_native_adk_app\n"
                "from harnest.frameworks.base import RuntimeSessions\n"
                "from harnest.runtime import load_agent_card, load_compiled_application\n"
                f"artifact = {str(adv_out)!r}\n"
                "app_def = load_compiled_application(artifact)\n"
                "card = load_agent_card(artifact)\n"
                "_build_native_adk_app(\n"
                "    artifact, application=app_def, bind_host='testserver',\n"
                "    card=card, sessions=RuntimeSessions(),\n"
                ")\n"
                "forbidden = [m for m in sys.modules if m == 'harnest._http' or m.startswith('harnest._http.')\n"
                "    or m in {'harnest.neutral_runtime', 'harnest.playground', 'harnest.feedback_runtime', 'harnest.feedback_hooks'}]\n"
                "print(json.dumps({'forbidden': sorted(forbidden)}))\n"
            )
            env = {**os.environ, "PYTHONPATH": src_dir}
            probe_result = subprocess.run(
                [sys.executable, "-c", probe],
                capture_output=True,
                text=True,
                check=True,
                env=env,
            )
            self.assertEqual(json.loads(probe_result.stdout)["forbidden"], [])

            # Managed ADK does not expose a native framework server, so opt-in fails closed.
            mgd_src = root / "mgd-src"
            mgd_out = root / "mgd-out"
            mgd_src.mkdir()
            (mgd_src / "agent.py").write_text(managed_source, encoding="utf-8")
            (mgd_src / "instructions.md").write_text("Answer clearly.\n", encoding="utf-8")
            (mgd_src / "agent-card.yaml").write_text(
                "name: Managed\ndescription: Fixture\nversion: 1.0.0\n",
                encoding="utf-8",
            )
            write_session_store(mgd_src)
            compile_artifact(mgd_src, mgd_out, framework="adk", mode="managed")
            with self.assertRaisesRegex(
                AgentRuntimeError, "does not expose a native framework server"
            ):
                create_fastapi_app(
                    mgd_out, bind_host="testserver", framework_server=True
                )


if __name__ == "__main__":
    unittest.main()

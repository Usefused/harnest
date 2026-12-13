"""Compiled Studio agent grounding, private HTTP transport, and lifecycle integration."""

import asyncio
from contextlib import suppress
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import sys
import tempfile
import threading
import unittest
from unittest.mock import patch, AsyncMock

import httpx
from _test_context import enter_context

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "studio" / "src"))
from harnest_builder.app import create_app
from harnest_builder.assistant_build import SKILL_NAMES, compile_assistant, skill_sources
from harnest_builder.assistant_server import AssistantServer, final_reply, traceback_summary
from harnest_builder.prompting import _payload
from harnest_builder.assistant_errors import failure_category
from harnest_builder.assistant_settings import AssistantLimits


def stream_events(text):
    """Decode the Studio SSE wire format for transport-level assertions."""
    return [json.loads(line[6:]) for line in text.splitlines() if line.startswith("data: ")]


class Provider(BaseHTTPRequestHandler):
    """Implement a deterministic OpenAI-compatible transport behind the actual agent runtime."""

    requests = []
    failure_status = None
    unknown_tool = False
    requested_tools = []

    def do_POST(self):
        """Return an inert source proposal and retain the model request for grounding assertions."""
        payload = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        self.requests.append(payload)
        if self.failure_status:
            self.send_response(self.failure_status)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(b'{"error":{"message":"private-provider-message-and-key","type":"authentication_error"}}')
            return
        content = json.dumps({"summary": "Clearer instructions", "files": [{"path": "instructions.md", "text": "Answer clearly.\n"}]})
        result = {"id": "chatcmpl-test", "object": "chat.completion", "created": 1,
                  "model": "test", "choices": [{"index": 0, "finish_reason": "stop", "message": {"role": "assistant", "content": content}}],
                  "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}}
        if self.unknown_tool and (len(self.requests) == 1 or self.unknown_tool == "always"):
            result["choices"] = [{"index": 0, "finish_reason": "tool_calls", "message": {"role": "assistant", "content": None,
                "tool_calls": [{"id": "missing-tool", "type": "function", "function": {"name": "invented_tool", "arguments": '{"paths":["lifecycle/storage.py"]}'}}]}}]
        if len(self.requests) <= len(self.requested_tools):
            result["choices"] = [{"index": 0, "finish_reason": "tool_calls", "message": {"role": "assistant", "content": None,
                "tool_calls": [{"id": f"skill-{len(self.requests)}", "type": "function", "function": self.requested_tools[len(self.requests) - 1]}]}}]
        if payload.get("stream"):
            self.stream_result(result)
            return
        body = json.dumps(result).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def stream_result(self, result):
        """Serve OpenAI streaming deltas so native AG-UI exercises its real stream path."""
        choice = result["choices"][0]
        delta = dict(choice["message"])
        if "tool_calls" in delta:
            delta["tool_calls"] = [{"index": index, **tool} for index, tool in enumerate(delta["tool_calls"])]
        chunk = {**result, "object": "chat.completion.chunk", "choices": [{"index": 0, "delta": delta, "finish_reason": None}]}
        finish = {**chunk, "choices": [{"index": 0, "delta": {}, "finish_reason": choice["finish_reason"]}]}
        body = ("data: " + json.dumps(chunk) + "\n\ndata: " + json.dumps(finish) + "\n\ndata: [DONE]\n\n").encode()
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        """Keep test prompts and authorization headers out of test logs."""



def make_provider_certificate(directory):
    """Issue a short-lived loopback certificate for a real local TLS handshake."""
    from datetime import datetime, timedelta, timezone
    from ipaddress import ip_address
    from cryptography import x509
    from cryptography.hazmat.primitives import hashes, serialization
    from cryptography.hazmat.primitives.asymmetric import rsa
    from cryptography.x509.oid import NameOID
    key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    name = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, "Studio test CA")])
    now = datetime.now(timezone.utc)
    certificate = (x509.CertificateBuilder().subject_name(name).issuer_name(name).public_key(key.public_key())
                   .serial_number(x509.random_serial_number()).not_valid_before(now - timedelta(minutes=1))
                   .not_valid_after(now + timedelta(days=1))
                   .add_extension(x509.BasicConstraints(ca=True, path_length=None), critical=True)
                   .add_extension(x509.SubjectAlternativeName([x509.IPAddress(ip_address("127.0.0.1"))]), critical=False)
                   .sign(key, hashes.SHA256()))
    cert_path, key_path = directory / "ca.pem", directory / "server.key"
    cert_path.write_bytes(certificate.public_bytes(serialization.Encoding.PEM))
    key_path.write_bytes(key.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8, serialization.NoEncryption()))
    return cert_path, key_path

class AgentBuilderAssistantTests(unittest.IsolatedAsyncioTestCase):
    """Use real compiled artifacts and native HTTP, without requiring external model access."""

    @classmethod
    def setUpClass(cls):
        """Compile the same authored service and skills that the production wheel carries."""
        cls.temp = tempfile.TemporaryDirectory()
        cls.addClassCleanup(cls.temp.cleanup)
        cls.artifact = compile_assistant(Path(cls.temp.name) / "compiled")

    async def asyncSetUp(self):
        """Provide a private deterministic provider and fresh supervising server for every test."""
        Provider.requests = []
        Provider.failure_status = None
        Provider.unknown_tool = False
        Provider.requested_tools = []
        self.provider = ThreadingHTTPServer(("127.0.0.1", 0), Provider)
        self.thread = threading.Thread(target=self.provider.serve_forever, daemon=True)
        self.thread.start()
        self.addCleanup(self.provider.server_close)
        self.addCleanup(self.provider.shutdown)
        enter_context(self, patch.dict(os.environ, {
            "HARNEST_BUILDER_API_BASE": f"http://127.0.0.1:{self.provider.server_port}/v1",
            "HARNEST_BUILDER_API_KEY": "test-only-key",
            "HARNEST_BUILDER_ARTIFACT": str(self.artifact),
        }))
        self.server = AssistantServer(self.artifact)
        self.addAsyncCleanup(self.server.close)

    def test_compiled_guidance_matches_canonical_release_skills(self):
        """Verify selected authoring guidance; Studio configuration skills belong to coding agents."""
        installed = self.artifact / "source" / "skills"
        self.assertEqual({path.name for path in installed.iterdir() if path.is_dir()}, set(SKILL_NAMES))
        for name in SKILL_NAMES:
            for source in (skill_sources() / name).rglob("*.md"):
                target = installed / source.relative_to(skill_sources())
                self.assertEqual(target.read_bytes(), source.read_bytes())
        manifest = json.loads((self.artifact / "harnest-manifest.json").read_text())
        self.assertEqual(manifest["framework"]["name"], "adk")

    async def test_private_server_and_proposal_route_preserve_review_boundary(self):
        """Exercise Studio -> native Harnest -> model -> validated proposal without source writes."""
        root = Path(self.temp.name) / "workspace"
        project = root / "sample"
        project.mkdir(parents=True, exist_ok=True)
        (project / "config.yaml").write_text("metadata:\n  name: sample\n")
        (project / "instructions.md").write_text("Be useful.\n")
        app = create_app(root, "/missing/harnest", token="test-studio")
        async with app.router.lifespan_context(app):
            async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app, client=("127.0.0.1", 1234)), base_url="http://127.0.0.1", headers={"Authorization": "Bearer test-studio"}) as client:
                response = await client.post("/api/propose", json={"project": "sample", "prompt": "Improve instructions", "model": "openai/test", "paths": ["instructions.md"], "timeout": 240, "max_tokens": 3456})
                invalid = await client.post("/api/propose", json={"project":"sample", "prompt":"test", "timeout":0})
                self.assertEqual(invalid.status_code, 422)
            self.assertEqual(response.status_code, 200, response.text)
            self.assertEqual(response.json()["files"][0]["before"], "Be useful.\n")
            self.assertEqual((project / "instructions.md").read_text(), "Be useful.\n")
            runtime = app.state.assistant
            self.assertEqual(runtime.limits, AssistantLimits(timeout=240, max_tokens=3456))
            self.assertEqual(Provider.requests[-1]["max_tokens"], 3456)
            self.assertEqual(runtime.client.timeout.read, 305)
            rejected = await runtime.client.post("/sessions", json={}, headers={"Authorization": ""})
            self.assertEqual(rejected.status_code, 401)
            self.assertEqual((await runtime.client.get("/sessions")).json()["sessions"], [])
            process = runtime.process
            request = json.dumps(Provider.requests)
            self.assertIn("harnest-authoring", request)
            self.assertIn("Improve instructions", request)
            self.assertNotIn("test-only-key", request)
        self.assertIsNotNone(process.returncode)


    async def test_company_pack_ca_reaches_compiled_builder_transport(self):
        """A packaged CA must enable a verified TLS request through the actual compiled agent."""
        import ssl
        import yaml
        from harnest_builder.packs import Packs
        root = Path(self.temp.name) / "tls-workspace"
        root.mkdir(exist_ok=True)
        (root / "config.yaml").write_text("metadata:\n  name: tls\n")
        (root / "instructions.md").write_text("Be useful.\n")
        pack = Path(self.temp.name) / "tls-pack"
        pack.mkdir(exist_ok=True)
        cert, key = make_provider_certificate(pack)
        self.provider.shutdown()
        self.thread.join()
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.load_cert_chain(cert, key)
        self.provider.socket = context.wrap_socket(self.provider.socket, server_side=True)
        self.thread = threading.Thread(target=self.provider.serve_forever, daemon=True)
        self.thread.start()
        endpoint = f"https://127.0.0.1:{self.provider.server_port}/v1"
        (pack / "pack.yaml").write_text(yaml.safe_dump({
            "apiVersion": "harnest.dev/pack/v1", "name": "company", "title": "Company", "version": "1.0.0",
            "studio": {"builder": {"model": "openai/company", "api_base": endpoint, "ca_bundle": "ca.pem", "max_tokens": 2048}}}))
        # Prove this server cannot be reached with ordinary public trust roots.
        async with httpx.AsyncClient(trust_env=False) as client:
            with self.assertRaises(httpx.ConnectError):
                await client.post(endpoint + "/chat/completions", json={})
        environment = {key: value for key, value in os.environ.items()
                       if not key.startswith("HARNEST_BUILDER_")}
        environment.update(HARNEST_BUILDER_API_KEY="test-only", HARNEST_BUILDER_ARTIFACT=str(self.artifact))
        with patch.dict(os.environ, environment, clear=True):
            app = create_app(root, "/missing/harnest", token="test", packs=Packs([pack]))
            async with app.router.lifespan_context(app):
                async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app, client=("127.0.0.1", 1234)),
                                            base_url="http://127.0.0.1", headers={"Authorization": "Bearer test"}) as client:
                    metadata = (await client.get("/api/workspace")).json()["llm"]
                    self.assertEqual(metadata["model"], "openai/company")
                    self.assertTrue(metadata["custom_ca"])
                    response = await client.post("/api/propose", json={"project": ".", "prompt": "Improve instructions", "paths": ["instructions.md"]})
                    self.assertEqual(response.status_code, 200, response.text)
                    self.assertEqual(Provider.requests[-1]["model"], "company")
                    self.assertEqual(Provider.requests[-1]["max_tokens"], 2048)
                    self.assertNotIn("ssl_verify", Provider.requests[-1])
                    self.assertNotIn("test-only", response.text)

    async def test_agui_streams_native_tool_activity_and_validated_proposal(self):
        """Exercise both AG-UI boundaries against a real native runtime and local provider."""
        Provider.requested_tools = [{"name": "report_progress", "arguments": json.dumps({"message": "I am checking the existing instructions."})}]
        root = Path(self.temp.name) / "agui-workspace"
        project = root / "sample"
        project.mkdir(parents=True, exist_ok=True)
        (project / "config.yaml").write_text("metadata:\n  name: sample\n")
        (project / "instructions.md").write_text("Be useful.\n")
        app = create_app(root, "/missing/harnest", token="test-studio")
        body = {"threadId": "builder-thread", "runId": "builder-run", "messages": [{"id": "request", "role": "user", "content": "Improve instructions"}],
                "forwardedProps": {"project": "sample", "model": "openai/test", "paths": ["instructions.md"]}}
        async with app.router.lifespan_context(app):
            async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app, client=("127.0.0.1", 1234)), base_url="http://127.0.0.1", headers={"Authorization": "Bearer test-studio"}) as client:
                response = await client.post("/api/agui", json=body)
                self.assertEqual(response.status_code, 200, response.text)
                events = stream_events(response.text)
                self.assertEqual(events[0], {"type": "RUN_STARTED", "threadId": "builder-thread", "runId": "builder-run"})
                self.assertEqual(events[-1]["type"], "RUN_FINISHED", response.text)
                activity = [e["value"]["message"] for e in events if e.get("name") == "studio.activity"]
                self.assertIn("I am checking the existing instructions.", activity)
                proposal = next(e["value"] for e in events if e.get("name") == "studio.proposal")
                self.assertEqual(proposal["files"][0]["before"], "Be useful.\n")
                text = next(e["delta"] for e in events if e["type"] == "TEXT_MESSAGE_CONTENT")
                self.assertEqual(text, proposal["summary"])
                self.assertNotIn("test-only-key", response.text)
                self.assertEqual((project / "instructions.md").read_text(), "Be useful.\n")
                self.assertEqual((await app.state.assistant.client.get("/sessions")).json()["sessions"], [])
                invalid = await client.post("/api/agui", json={**body, "forwardedProps": {"project": "sample", "timeout": 0}})
                self.assertEqual(invalid.status_code, 422)
                Provider.failure_status = 401
                failed = await client.post("/api/agui", json=body)
                failure = stream_events(failed.text)
                self.assertEqual(failure[-1]["type"], "RUN_ERROR")
                self.assertNotIn("studio.proposal", failed.text)
                self.assertNotIn("private-provider-message", failed.text)
                self.assertIsNone(app.state.assistant.process)

    async def test_closing_agui_stream_cancels_pending_authoring(self):
        """Browser disconnection must cancel work rather than leave an orphaned model call."""
        from harnest_builder.agui import events
        from harnest_builder.files import Workspace
        from harnest_builder.prompting import Prompt
        from harnest.runtime_agui_input import AGUIInput
        root = Path(self.temp.name) / "cancel-workspace"
        root.mkdir(exist_ok=True)
        (root / "config.yaml").write_text("metadata:\n  name: cancel\n")
        started, cancelled = asyncio.Event(), asyncio.Event()
        async def completion(**options):
            """Stand in for a provider call that is still processing."""
            started.set()
            try:
                await asyncio.Event().wait()
            finally:
                cancelled.set()
        stream = events(Workspace(root), Prompt(project=".", prompt="Build", model="test"), completion, None, "browser", AGUIInput.parse({}))
        first = await anext(stream)
        self.assertIn("RUN_STARTED", first)
        await asyncio.wait_for(started.wait(), 2)
        await stream.aclose()
        self.assertTrue(cancelled.is_set())

    async def test_model_change_restarts_only_the_owned_runtime(self):
        """A model selection cannot race with a running request or reuse the prior model."""
        await self.server.ensure_running("openai/first")
        first = self.server.process
        await self.server.ensure_running("openai/first")
        self.assertIs(self.server.process, first)
        await self.server.ensure_running("openai/second")
        self.assertIsNot(self.server.process, first)
        self.assertIsNotNone(first.returncode)
        self.assertEqual(self.server.model, "openai/second")
        second = self.server.process
        limits = AssistantLimits(timeout=240, max_tokens=2048)
        await self.server.ensure_running("openai/second", limits)
        self.assertIsNot(self.server.process, second)
        self.assertIsNotNone(second.returncode)
        third = self.server.process
        await self.server.ensure_running("openai/second", limits)
        self.assertIs(self.server.process, third)

    async def test_packaged_artifact_never_compiles_at_runtime(self):
        """Production requires its precompiled artifact and does not silently fall back to sources."""
        with patch("harnest_builder.assistant_server.compile_assistant", side_effect=AssertionError("unexpected compile")):
            await self.server.prepare()
            missing = AssistantServer(Path(self.temp.name) / "missing-artifact")
            with self.assertRaisesRegex(Exception, "compiled Studio agent is missing"):
                await missing.prepare()

    async def test_failed_native_response_deletes_the_session(self):
        """Do not retain source in session history after model or transport failures."""
        calls = []

        def transport(request):
            """Simulate a failed invocation after successful native session creation."""
            calls.append((request.method, request.url.path))
            code = 502 if request.url.path == "/responses" else 200
            return httpx.Response(code, json={})

        self.server.client = httpx.AsyncClient(base_url="http://127.0.0.1", transport=httpx.MockTransport(transport))
        with self.assertRaises(httpx.HTTPStatusError):
            await self.server.invoke("private source")
        self.assertEqual(calls[-1][0], "DELETE")
        self.assertTrue(calls[-1][1].startswith("/sessions/"))

    async def test_cancelled_compilation_finishes_before_cleanup(self):
        """Cancellation must not delete a directory while its compiler thread is still writing."""
        started, finish = threading.Event(), threading.Event()

        def compile_wait(_path):
            """Hold a deterministic compiler thread until the cancellation assertion completes."""
            started.set()
            finish.wait(5)

        with patch("harnest_builder.assistant_server.compile_assistant", compile_wait):
            task = asyncio.create_task(self.server.compile_development())
            await asyncio.to_thread(started.wait, 5)
            task.cancel()
            await asyncio.sleep(0)
            self.assertFalse(task.done())
            finish.set()
            with suppress(asyncio.CancelledError):
                await task

    async def test_native_provider_auth_failure_is_specific_without_leaking_details(self):
        """Exercise the compiled model hook through real HTTP and suppress raw provider errors."""
        Provider.failure_status = 401
        messages = [{"role": "user", "content": "{}"}, {"role": "user", "content": "private-source-prompt"}]
        with self.assertLogs("harnest_builder.assistant_server", level="WARNING") as captured:
            with self.assertRaises(Exception) as caught:
                await self.server.completion(model="openai/test", messages=messages)
        detail = getattr(caught.exception, "detail", "")
        self.assertIn("provider rejected its credentials", detail)
        self.assertIn("Reference:", detail)
        self.assertIn("category=authentication", " ".join(captured.output))
        for private in ("private-provider-message-and-key", "private-source-prompt", "test-only-key"):
            self.assertNotIn(private, detail + " ".join(captured.output))
        self.assertTrue(all("retry=False" in line for line in captured.output))
        self.assertIsNone(self.server.client)
        self.assertIsNone(self.server.process)

    async def test_unknown_source_tool_is_corrected_inside_the_native_agent(self):
        """The exact live missing-tool failure becomes feedback and a completed proposal."""
        Provider.unknown_tool = True
        response = await self.server.completion(model="openai/test", messages=[
            {"role": "user", "content": "{}"}, {"role": "user", "content": "Switch back to inmemory"}])
        self.assertIn("instructions.md", response.choices[0].message.content)
        self.assertEqual(len(Provider.requests), 2)
        feedback = [message for message in Provider.requests[-1]["messages"] if message.get("role") == "tool"]
        self.assertIn("Call read_files", json.dumps(feedback))
        self.assertEqual((await self.server.client.get("/sessions")).json()["sessions"], [])

    async def test_source_tool_request_takes_precedence_over_guessed_model_edits(self):
        """Native read requests reach authorization even if the final model text guesses edits."""
        Provider.requested_tools = [{"name": "read_files", "arguments": json.dumps({"paths": ["mcp/fused.py"]})}]
        response = await self.server.completion(model="openai/test", messages=[
            {"role": "user", "content": "{}"}, {"role": "user", "content": "Diagnose MCP"}])
        self.assertEqual(json.loads(response.choices[0].message.content), {"read_files": ["mcp/fused.py"]})
        self.assertEqual(len(Provider.requests), 2)
        self.assertEqual((await self.server.client.get("/sessions")).json()["sessions"], [])

    async def test_native_fused_tools_return_host_requests_without_remote_mutations(self):
        """The compiled tools route discovery and review envelopes back to the trusted host."""
        operations = [
            ("fused_discover", {"action": "services"}, "fused_discover"),
            ("plan_fused_mcp", {"plan_json": json.dumps({"kind": "existing", "resource": "fused", "name": "chosen", "version": "1.0.0"})}, "mcp_plan"),
        ]
        for name, arguments, expected in operations:
            Provider.requests = []
            Provider.requested_tools = [{"name": name, "arguments": json.dumps(arguments)}]
            response = await self.server.completion(model="openai/test", messages=[
                {"role": "user", "content": "{}"}, {"role": "user", "content": "Prepare an MCP review"}])
            self.assertIn(expected, json.loads(response.choices[0].message.content))
            self.assertEqual(len(Provider.requests), 2)
        self.assertEqual((await self.server.client.get("/sessions")).json()["sessions"], [])

    async def test_native_source_tool_cannot_bypass_studio_read_permissions(self):
        """A real tool call still cannot read unselected source or paths outside inventory."""
        root = Path(self.temp.name) / "source-permissions"
        project = root / "sample"
        project.mkdir(parents=True, exist_ok=True)
        (project / "config.yaml").write_text("metadata:\n  name: sample\n")
        (project / "instructions.md").write_text("private-unselected-content")
        app = create_app(root, "/missing/harnest", token="test-studio")
        async with app.router.lifespan_context(app):
            async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app, client=("127.0.0.1", 1234)), base_url="http://127.0.0.1", headers={"Authorization": "Bearer test-studio"}) as client:
                for path, allowed in (("instructions.md", False), ("../outside.md", True)):
                    Provider.requests = []
                    Provider.requested_tools = [{"name": "read_files", "arguments": json.dumps({"paths": [path]})}]
                    response = await client.post("/api/propose", json={"project": "sample", "prompt": "Inspect source", "model": "openai/test", "paths": [], "allow_related_source": allowed})
                    self.assertEqual(response.status_code, 422, response.text)
                    self.assertEqual(len(Provider.requests), 2)
                    self.assertNotIn("private-unselected-content", json.dumps(Provider.requests))

    async def test_repeated_unknown_tools_stop_after_two_corrections(self):
        """A provider that ignores corrective feedback cannot create an unbounded tool loop."""
        Provider.unknown_tool = "always"
        with self.assertRaises(Exception) as caught:
            await self.server.completion(model="openai/test", messages=[
                {"role": "user", "content": "{}"}, {"role": "user", "content": "Switch storage"}])
        self.assertIn("Reference:", caught.exception.detail)
        self.assertEqual(len(Provider.requests), 3)
        self.assertIsNone(self.server.process)

    async def test_missing_skill_reference_recovers_and_loads_real_guidance(self):
        """A missing reference must return feedback before the model loads a real bundled API."""
        Provider.requested_tools = [
            {"name": "load_skill_resource", "arguments": json.dumps({"name": "harnest-authoring", "path": "references/nonexistent-tasks.md"})},
            {"name": "load_skill", "arguments": json.dumps({"name": "harnest-authoring"})},
            {"name": "load_skill_resource", "arguments": json.dumps({"name": "harnest-authoring", "path": "references/python-api.md"})},
        ]
        response = await self.server.completion(model="openai/test", messages=[
            {"role": "user", "content": "{}"}, {"role": "user", "content": "Repair task storage"}])
        self.assertIn("instructions.md", response.choices[0].message.content)
        self.assertEqual(len(Provider.requests), 4)
        feedback = [item for item in Provider.requests[-1]["messages"] if item.get("role") == "tool"]
        self.assertIn("does not exist", json.dumps(feedback))
        self.assertIn("@lifecycle.storage.durability", json.dumps(feedback))
        self.assertEqual((await self.server.client.get("/sessions")).json()["sessions"], [])

    async def test_fused_management_skills_are_discoverable_and_loadable(self):
        """Exercise bundled Admin/Auth guidance through the compiled agent's native skill tools."""
        Provider.requested_tools = [{"name": "list_skills", "arguments": "{}"}]
        for name in ("fused-admin", "fused-auth"):
            Provider.requested_tools.extend([
                {"name": "load_skill", "arguments": json.dumps({"name": name})},
                {"name": "load_skill_resource", "arguments": json.dumps({"name": name, "path": "references/client.md"})},
            ])
        response = await self.server.completion(model="openai/test", messages=[
            {"role": "user", "content": "{}"},
            {"role": "user", "content": "Describe a Fused MCP creation integration with developer login"},
        ])
        self.assertIn("instructions.md", response.choices[0].message.content)
        self.assertEqual(len(Provider.requests), 6)
        feedback = json.dumps([item for item in Provider.requests[-1]["messages"] if item.get("role") == "tool"])
        for contract in ("fused-admin", "fused-auth", "deploy_server", "fused.fused_admin", "fused.fused_auth", "code_verifier", "execution token"):
            self.assertIn(contract, feedback)
        self.assertNotIn("does not exist", feedback)
        self.assertEqual((await self.server.client.get("/sessions")).json()["sessions"], [])

    async def test_repeated_missing_references_are_bounded(self):
        """Repeated skill hallucinations share the same two-correction budget as missing tools."""
        Provider.requested_tools = [{"name": "load_skill_resource", "arguments": json.dumps({
            "name": "harnest-authoring", "path": "references/nonexistent-tasks.md"})}] * 4
        with self.assertRaises(Exception):
            await self.server.completion(model="openai/test", messages=[
                {"role": "user", "content": "{}"}, {"role": "user", "content": "Repair task storage"}])
        self.assertEqual(len(Provider.requests), 3)
        self.assertIsNone(self.server.process)

    async def test_skill_path_validation_is_not_converted_to_lookup_feedback(self):
        """Resource traversal remains a hard failure rather than a recoverable missing file."""
        Provider.requested_tools = [{"name": "load_skill_resource", "arguments": json.dumps({
            "name": "harnest-authoring", "path": "../../outside.md"})}]
        with self.assertRaises(Exception):
            await self.server.completion(model="openai/test", messages=[
                {"role": "user", "content": "{}"}, {"role": "user", "content": "Repair task storage"}])
        self.assertEqual(len(Provider.requests), 1)
        self.assertIsNone(self.server.process)

    async def test_transient_transport_retry_uses_fresh_server_and_is_bounded(self):
        """A read-only proposal retries once, while a second failure remains visible."""
        with patch.object(self.server, "ensure_running", new_callable=AsyncMock), patch.object(self.server, "stop", new_callable=AsyncMock) as stop:
            with patch.object(self.server, "invoke", new_callable=AsyncMock) as invoke:
                invoke.side_effect = [httpx.ReadTimeout("private details"), "proposal"]
                self.assertEqual(await self.server.request("model", "private source"), "proposal")
                self.assertEqual(invoke.await_count, 2)
                stop.assert_awaited_once()
                invoke.reset_mock()
                invoke.side_effect = httpx.ReadTimeout("private details")
                with self.assertRaises(Exception) as caught:
                    await self.server.request("model", "private source")
                self.assertIn("timed out", caught.exception.detail)
                self.assertNotIn("private", caught.exception.detail)
                self.assertEqual(invoke.await_count, 2)


class AssistantResponseTests(unittest.TestCase):
    """Structured native response extraction must not treat tool narration as a proposal."""

    def test_trace_metadata_excludes_source_and_exception_messages(self):
        """Debug references must never retain exception payloads or full local file paths."""
        text = '  File "/private/path/functions.py", line 1329, in _get_tool\n    secret = "private-code"\nValueError: private-provider-message\n'
        self.assertEqual(traceback_summary(text), {"exceptions": ["ValueError"], "frames": ["functions.py:1329:_get_tool"]})

    def test_failure_categories_ignore_stale_or_untrusted_error_text(self):
        """Session identity and fixed categories prevent stale failures or messages from leaking."""
        response = httpx.Response(500, request=httpx.Request("POST", "http://localhost/responses"), text="private details")
        error = httpx.HTTPStatusError("private details", request=response.request, response=response)
        self.assertEqual(failure_category(error, {"session": "old", "category": "timeout"}, "current"), "runtime_error")
        self.assertEqual(failure_category(error, {"session": "current", "category": "authentication"}, "current"), "authentication")
        self.assertEqual(failure_category(error, {"session": "current", "category": ["private details"]}, "current"), "runtime_error")

    def test_final_message_excludes_intermediate_skill_text(self):
        """The concatenated outputText is unsuitable when skill loading emits narration."""
        reply = '{"summary":"Ready","files":[]}'
        result = {"outputText": "Loading a skill." + reply, "output": [
            {"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "Loading a skill."}]},
            {"type": "tool_result", "output": {"text": "Untrusted source"}},
            {"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": reply}]},
        ]}
        self.assertEqual(final_reply(result), reply)


    def test_final_model_turn_keeps_chunks_separated_by_metadata(self):
        """Metadata between text events must not truncate a JSON object."""
        result = {"outputText": "ignored", "output": [
            {"type": "tool_result", "output": {}},
            {"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": '{"files":'}]},
            {"type": "agent_metadata"},
            {"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": '[]}' }]},
        ]}
        self.assertEqual(final_reply(result), '{"files":[]}')

    def test_one_fenced_proposal_after_skill_narration_is_accepted(self):
        """Accept the live provider's final envelope without parsing prose as source instructions."""
        self.assertEqual(_payload('Loaded guidance.\n\n```json\n{"files": []}\n```'), {"files": []})
        self.assertEqual(_payload('{"read_files": ["agent.py"]}'), {"read_files": ["agent.py"]})

    def test_ambiguous_or_malformed_proposals_remain_rejected(self):
        """Never choose silently between multiple code blocks or reinterpret non-JSON text."""
        for reply in ('```json\n{"files": []}\n```\n```json\n{"files": []}\n```',
                      '```python\nprint("hello")\n```', 'Narration {"files": []}',
                      '```json\nnot JSON\n```'):
            with self.subTest(reply=reply), self.assertRaises(Exception):
                _payload(reply)

"""Real framework adapters against an intercepted OpenAI-compatible HTTP API."""

from _framework_testing import build_for_framework

import asyncio
import json
import os
import tempfile
from typing import Any
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

import httpx

from harnest.bundle import (
    EvalSuite,
    _EXTENSION_PHASE_CAPABILITIES,
    _compile_scope,
    compile_artifact,
    is_compiling,
)
from harnest.evals import eval_config
from harnest.evaluators.adk.model_transport import eval_model_transports
from harnest.model import (
    DeferredModel,
    LiteLLMModel,
    _override_model_scope,
    resolve_model,
)
from harnest.judges import Judge
from harnest.runtime import AgentRuntimeError, create_fastapi_app, load_compiled_application
from test_eval_transport_http import _exercise_models


class _CompletionRecorder:
    """Return OpenAI-compatible completions and retain sanitized wire metadata only."""

    def __init__(self):
        """Prepare one response for each model lane without real credentials."""

        self.requests = []
        self._replies = iter(("Paris.", '{"is_the_agent_response_valid": "valid"}', "Confirm Paris."))

    def respond(self, request):
        """Observe endpoint selection at the final OpenAI-compatible HTTP boundary."""

        payload = json.loads(request.content)
        self.requests.append({
            "host": request.url.host, "path": request.url.path,
            "model": payload["model"], "bearer_auth": "authorization" in request.headers,
        })
        return httpx.Response(200, request=request, json={
            "id": "test-completion", "object": "chat.completion", "created": 1,
            "model": payload["model"],
            "choices": [{"index": 0, "finish_reason": "stop", "message": {
                "role": "assistant", "content": next(self._replies),
                "reasoning_content": ('{"is_the_agent_response_valid": "invalid"}'
                                      if len(self.requests) == 2 else ""),
            }}],
            "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
        })


def _authored_eval_config(path):
    """Omit judge and simulator models so the shared environment supplies both."""

    path.write_text(json.dumps({
        "criteria": {"final_response_match_v2": {
            "threshold": 1.0, "judgeModelOptions": {"numSamples": 1},
        }},
        "userSimulatorConfig": {},
    }), encoding="utf-8")
    return eval_config(EvalSuite((), path), "business")


class ModelEnvironmentAdapterTests(unittest.IsolatedAsyncioTestCase):
    async def test_reusable_judges_keep_captured_gateway_auth_and_namespaced_ids(self):
        """Verify standalone and overridden judge IDs at the final HTTP boundary."""
        calls = []

        async def send(_client, request, **_kwargs):
            """Respond locally without forwarding anything to a provider."""
            payload = json.loads(request.content)
            calls.append((str(request.url), payload["model"], request.headers["authorization"]))
            self.assertNotIn("tools", payload)
            self.assertEqual(payload["max_tokens"], 32)
            return httpx.Response(200, request=request, json={
                "id": "judge", "object": "chat.completion", "created": 1,
                "model": payload["model"],
                "choices": [{"index": 0, "finish_reason": "stop", "message": {
                    "role": "assistant", "content": "0.75", "reasoning_content": "0.12",
                }}],
                "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
            })

        with patch.dict(os.environ, {
            "OPENAI_MODEL": "team/primary", "OPENAI_BASE_URL": "https://gateway.invalid/v1",
            "OPENAI_API_KEY": "test-token", "LITELLM_LOCAL_MODEL_COST_MAP": "True",
        }, clear=True), patch("httpx.AsyncClient.send", new=send), patch(
            "httpx.Client.send", side_effect=AssertionError("synchronous HTTP is forbidden")
        ):
            default = Judge(rubric="Rate quality", max_tokens=32)
            alternate = Judge("team/fast", "Rate quality", max_tokens=32)
            os.environ.update(OPENAI_BASE_URL="https://other.invalid", OPENAI_API_KEY="changed")
            for judge in (default, alternate):
                self.assertNotIn("test-token", repr(judge))
                self.assertEqual(await judge.score({"answer": "Example"}), 0.75)
        self.assertEqual(calls, [
            ("https://gateway.invalid/v1/chat/completions", name, "Bearer test-token")
            for name in ("team/primary", "team/fast")
        ])

    async def test_agent_judge_and_simulator_share_compatible_http_contract(self):
        """Exercise real ADK and LangGraph callers without OpenAI credential fallback."""

        for framework in ("adk", "langgraph"):
            with self.subTest(framework=framework):
                await self._assert_compatible_routing(framework)

    async def _assert_compatible_routing(self, framework):
        """Keep each framework's native HTTP requests isolated from process settings."""

        recorder = _CompletionRecorder()

        async def send(_client, request, **_kwargs):
            """Intercept final HTTP after LiteLLM has selected the provider."""

            self.assertEqual(request.headers["authorization"], "Bearer synthetic-compatible-key")
            return recorder.respond(request)

        environment = {
            "OPENAI_MODEL": "team/chosen", "OPENAI_BASE_URL": "http://models-contract.invalid/v1",
            "OPENAI_API_KEY": "synthetic-compatible-key",
            "LITELLM_LOCAL_MODEL_COST_MAP": "True",
        }
        with tempfile.TemporaryDirectory() as directory, patch.dict(
            os.environ, environment, clear=True
        ), patch("httpx.AsyncClient.send", new=send), patch(
            "httpx.Client.send", side_effect=AssertionError("synchronous HTTP is forbidden")
        ):
            owner = build_for_framework(LiteLLMModel.from_openai_environment(), framework)
            config = _authored_eval_config(Path(directory) / "test_config.json")
            # Runtime transport must retain the captured authority, not read
            # a later command's process-wide provider settings.
            os.environ.update(OPENAI_BASE_URL="https://unrelated.invalid/v1", OPENAI_API_KEY="unrelated-key")
            score, follow_up, models = await _exercise_models(owner, framework, config)

        self.assertEqual(score, 1.0)
        self.assertEqual(follow_up, "Confirm Paris.")
        self.assertEqual(models, ("openai/team/chosen",) * 2)
        self.assertEqual(recorder.requests, [{
            "host": "models-contract.invalid", "path": "/v1/chat/completions",
            "model": "team/chosen", "bearer_auth": True,
        }] * 3)

    async def test_implicit_evaluator_endpoint_does_not_require_an_agent_binding(self):
        """Carry the configured endpoint even for agents with unrelated providers."""

        from google.adk.models.registry import LLMRegistry
        from google.adk.models.llm_request import LlmRequest
        from google.genai import types

        recorder = _CompletionRecorder()

        async def send(_client, request, **_kwargs):
            """Verify default transport configuration reaches native HTTP."""

            self.assertEqual(request.headers["authorization"], "Bearer not-required")
            return recorder.respond(request)

        with tempfile.TemporaryDirectory() as directory, patch.dict(os.environ, {
            "OPENAI_MODEL": "team/chosen", "OPENAI_BASE_URL": "http://custom-models.invalid/v1",
            "LITELLM_LOCAL_MODEL_COST_MAP": "True",
        }, clear=True), patch("httpx.AsyncClient.send", new=send), patch(
            "httpx.Client.send", side_effect=AssertionError("synchronous HTTP is forbidden")
        ):
            config = _authored_eval_config(Path(directory) / "test_config.json")
            with eval_model_transports(SimpleNamespace(), config) as prepared:
                adapter = LLMRegistry.new_llm(prepared.user_simulator_config.model)
                request = LlmRequest(model=adapter.model, contents=[
                    types.Content(role="user", parts=[types.Part(text="Which city?")]),
                ])
                responses = [response async for response in adapter.generate_content_async(request)]

        self.assertEqual(responses[0].content.parts[0].text, "Paris.")
        self.assertEqual(recorder.requests, [{
            "host": "custom-models.invalid", "path": "/v1/chat/completions",
            "model": "team/chosen", "bearer_auth": True,
        }])


class ModelDefaultsTests(unittest.TestCase):
    """Require explicit, vendor-neutral OpenAI-compatible configuration."""

    def test_missing_configuration_never_selects_a_provider(self):
        for environment, missing in (
            ({}, "OPENAI_MODEL"),
            ({"OPENAI_MODEL": "chosen"}, "OPENAI_BASE_URL"),
            ({"OLLAMA_MODEL": "legacy", "OLLAMA_BASE_URL": "http://legacy"}, "OPENAI_MODEL"),
        ):
            with self.subTest(environment=environment), patch.dict(os.environ, environment, clear=True):
                with self.assertRaisesRegex(ValueError, missing):
                    LiteLLMModel.from_openai_environment()

    def test_environment_is_captured_and_explicit_options_win(self):
        environment = {"OPENAI_MODEL": " team/chosen ", "OPENAI_BASE_URL": " https://models.test/v1 ", "OPENAI_API_KEY": "synthetic-key"}
        with patch.dict(os.environ, environment, clear=True):
            connector = LiteLLMModel.from_openai_environment(temperature=0)
            override = LiteLLMModel.from_openai_environment(api_base="http://override.test/v1", api_key="explicit-key")
        self.assertEqual(connector.model, "openai/team/chosen")
        self.assertEqual(connector.completion_args, {"api_base": "https://models.test/v1", "api_key": "synthetic-key", "temperature": 0})
        self.assertNotIn("synthetic-key", repr(connector))
        self.assertEqual(override.completion_args["api_base"], "http://override.test/v1")
        self.assertEqual(override.completion_args["api_key"], "explicit-key")

    def test_invalid_settings_fail_before_build(self):
        for model, endpoint in ((" ", "http://models.test/v1"), ("chosen", " "), ("chosen", "/v1"), ("chosen", "ftp://models.test")):
            with self.subTest(model=model, endpoint=endpoint), patch.dict(os.environ, {"OPENAI_MODEL": model, "OPENAI_BASE_URL": endpoint}, clear=True):
                with self.assertRaises(ValueError):
                    LiteLLMModel.from_openai_environment()

    def test_native_connector_is_removed(self):
        import harnest.model

        self.assertFalse(hasattr(harnest.model, "OllamaModel"))


def _write_offline_agent(root: Path, agent_source: str) -> Path:
    """Create a minimal authored agent folder suitable for offline compile tests."""

    root.mkdir(parents=True, exist_ok=True)
    (root / "agent.py").write_text(agent_source, encoding="utf-8")
    (root / "instructions.md").write_text("Answer briefly.\n", encoding="utf-8")
    (root / "agent-card.yaml").write_text(
        "name: offline_demo\ndescription: Offline compile test agent.\n",
        encoding="utf-8",
    )
    lifecycle_dir = root / "lifecycle"
    lifecycle_dir.mkdir(exist_ok=True)
    (lifecycle_dir / "storage.py").write_text(
        "from harnest import lifecycle\n"
        "from harnest.store import MemoryStore\n\n"
        "@lifecycle.storage.sessions\n"
        "def sessions() -> MemoryStore:\n"
        '    """Use an in-memory store for offline compile tests."""\n'
        "    return MemoryStore()\n",
        encoding="utf-8",
    )
    return root


def _fake_adk_model(reply: str) -> Any:
    """Create a minimal deterministic ADK BaseLlm for model override tests."""

    from google.adk.models import BaseLlm, LlmResponse
    from google.genai import types

    class _OverrideADKModel(BaseLlm):
        """Return one fixed text reply without contacting any external provider."""

        async def generate_content_async(
            self, llm_request: Any, stream: bool = False
        ) -> Any:
            """Yield a single synthetic assistant reply."""

            yield LlmResponse(
                content=types.Content(role="model", parts=[types.Part(text=reply)])
            )

    return _OverrideADKModel(model="fake-adk")


def _fake_langgraph_model(reply: str) -> Any:
    """Create a minimal deterministic LangChain BaseChatModel for model override tests."""

    from langchain_core.language_models.chat_models import BaseChatModel
    from langchain_core.messages import AIMessage
    from langchain_core.outputs import ChatGeneration, ChatResult

    class _OverrideLangGraphModel(BaseChatModel):
        """Return one fixed AI message without contacting any external provider."""

        @property
        def _llm_type(self) -> str:
            """Identify the synthetic test chat model."""

            return "fake-override"

        def bind_tools(self, tools: Any, **kwargs: Any) -> Any:
            """Accept tool bindings as a no-op during agent lowering."""

            return self

        def _generate(
            self,
            messages: Any,
            stop: Any = None,
            run_manager: Any = None,
            **kwargs: Any,
        ) -> ChatResult:
            """Return a single synthetic generation."""

            return ChatResult(
                generations=[ChatGeneration(message=AIMessage(content=reply))]
            )

    return _OverrideLangGraphModel()


class OfflineCompileAndDeferredModelTests(unittest.TestCase):
    """Verify offline compilation, DeferredModel (eager & lazy), defer_on_compile, and overrides."""

    def test_is_compiling_scope_tracks_compile_artifact_and_restores_env(self) -> None:
        """is_compiling() is True during compile_artifact() and False during runtime load."""

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            log_file = root / "compile_states.log"
            agent_dir = _write_offline_agent(
                root / "agent",
                f"""from pathlib import Path
from harnest.agent import Agent
from harnest.bundle import is_compiling
from harnest.model import DeferredModel, LiteLLMModel

LOG = Path({str(log_file)!r})

def _record(label: str) -> None:
    with LOG.open("a", encoding="utf-8") as handle:
        handle.write(f"{{label}}:{{is_compiling()}}\\n")

_record("import")

def _make_model() -> LiteLLMModel:
    _record("factory")
    return LiteLLMModel("openai/runtime", api_base="https://gw.invalid/v1", api_key="k")

root_agent = Agent(name="offline_demo", model=DeferredModel(_make_model))
""",
            )
            artifact = root / "compiled"
            with patch.dict(os.environ, {}, clear=True):
                self.assertFalse(is_compiling())
                compile_artifact(agent_dir, artifact, framework="adk")
                # Compile scope must clear HARNEST_COMPILING immediately after compile_artifact.
                self.assertFalse(is_compiling())
                self.assertNotIn("HARNEST_COMPILING", os.environ)

                loaded = load_compiled_application(artifact)
                self.assertEqual(loaded.name, "offline_demo")
                self.assertFalse(is_compiling())

            lines = log_file.read_text(encoding="utf-8").splitlines()
            self.assertEqual(lines, ["import:True", "import:False", "factory:False"])

        # Verify _compile_scope restores a pre-existing env value even when an exception escapes.
        with patch.dict(os.environ, {"HARNEST_COMPILING": "0"}, clear=True):
            self.assertFalse(is_compiling())
            with self.assertRaisesRegex(RuntimeError, "boom"):
                with _compile_scope():
                    self.assertTrue(is_compiling())
                    self.assertEqual(os.environ.get("HARNEST_COMPILING"), "1")
                    raise RuntimeError("boom")
            self.assertFalse(is_compiling())
            self.assertEqual(os.environ.get("HARNEST_COMPILING"), "0")

    def test_deferred_model_argument_validation(self) -> None:
        """DeferredModel validates factory, placeholder, and lazy eagerly at construction."""

        with self.assertRaises(TypeError):
            DeferredModel("not-callable")  # type: ignore[arg-type]
        for bad_placeholder in ("", "   ", "no-slash", 123):
            with self.subTest(placeholder=bad_placeholder), self.assertRaises(ValueError):
                DeferredModel(lambda: "openai/x", placeholder=bad_placeholder)  # type: ignore[arg-type]
        for bad_lazy in ("true", 1, None):
            with self.subTest(lazy=bad_lazy), self.assertRaises(TypeError):
                DeferredModel(lambda: "openai/x", lazy=bad_lazy)  # type: ignore[arg-type]

    def test_deferred_model_eager_skips_compile_and_calls_runtime_across_frameworks(self) -> None:
        """DeferredModel(factory) skips factory() during compile_artifact and calls it at runtime."""

        for framework in ("adk", "langgraph"):
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                marker = root / "factory_calls.txt"
                agent_dir = _write_offline_agent(
                    root / "agent",
                    f"""import os
from pathlib import Path
from harnest.agent import Agent
from harnest.model import DeferredModel, LiteLLMModel

MARKER = Path({str(marker)!r})

def make_model() -> LiteLLMModel:
    with MARKER.open("a", encoding="utf-8") as handle:
        handle.write("called\\n")
    return LiteLLMModel(
        "openai/team/runtime",
        api_base=os.environ["GATEWAY_URL"],
        api_key=os.environ["GATEWAY_KEY"],
    )

root_agent = Agent(name="offline_demo", model=DeferredModel(make_model))
""",
                )
                artifact = root / "compiled"
                with patch.dict(os.environ, {}, clear=True):
                    compile_artifact(agent_dir, artifact, framework=framework)
                    # Factory must never execute during offline artifact compilation.
                    self.assertFalse(marker.exists())
                    # Runtime load without required env must fail via the deferred factory.
                    with self.assertRaisesRegex(AgentRuntimeError, "GATEWAY_URL"):
                        load_compiled_application(artifact)

                with patch.dict(
                    os.environ,
                    {"GATEWAY_URL": "https://gw.invalid/v1", "GATEWAY_KEY": "secret"},
                    clear=True,
                ):
                    app = load_compiled_application(artifact)
                    self.assertEqual(app.framework, framework)
                self.assertEqual(marker.read_text(encoding="utf-8").splitlines(), ["called", "called"])

    def test_deferred_model_lazy_starts_server_without_config_and_resolves_on_inference(self) -> None:
        """Lazy DeferredModel serves /healthz without config, fails closed, and runs full lifecycle."""

        from fastapi.testclient import TestClient

        for framework in ("adk", "langgraph"):
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                events_file = root / "lifecycle_events.log"
                agent_dir = _write_offline_agent(
                    root / "agent",
                    f"""import os
from pathlib import Path
from typing import Any
from harnest.agent import Agent
from harnest.model import DeferredModel, LiteLLMContext, LiteLLMLifecycle, LiteLLMModel

EVENTS = Path({str(events_file)!r})

def _log(entry: str) -> None:
    with EVENTS.open("a", encoding="utf-8") as handle:
        handle.write(entry + "\\n")

class GatewayLifecycle(LiteLLMLifecycle):
    async def create_transport(self, context: LiteLLMContext) -> Any:
        _log(f"create:{{context.model}}:{{context.framework}}")
        return None

    async def before_request(self, request: dict[str, Any], context: LiteLLMContext) -> dict[str, Any]:
        _log(f"before:{{context.model}}")
        headers = dict(request.get("extra_headers") or {{}})
        headers["X-Gateway-Hook"] = "active"
        request["extra_headers"] = headers
        return request

    async def after_response(self, response: Any, context: LiteLLMContext) -> Any:
        _log(f"after:{{context.model}}")
        return response

    async def close(self, context: LiteLLMContext) -> None:
        _log(f"close:{{context.model}}")

def make_model() -> LiteLLMModel:
    _log("factory")
    return LiteLLMModel(
        "openai/team/lazy-real",
        api_base=os.environ["GATEWAY_URL"],
        api_key=os.environ["GATEWAY_KEY"],
        temperature=0.25,
        extra_headers={{"X-App": "lazy-demo"}},
        lifecycle=GatewayLifecycle(),
    )

root_agent = Agent(name="offline_demo", model=DeferredModel(make_model, lazy=True))
""",
                )
                artifact = root / "compiled"
                with patch.dict(os.environ, {}, clear=True):
                    compile_artifact(agent_dir, artifact, framework=framework)
                    self.assertFalse(events_file.exists())

                    # App startup, /healthz, /sessions, and shutdown succeed with no gateway env.
                    app = create_fastapi_app(artifact, bind_host="testserver")
                    with TestClient(app) as client:
                        health = client.get("/healthz")
                        self.assertEqual(health.status_code, 200)
                        session = client.post("/sessions", json={})
                        self.assertEqual(session.status_code, 201)
                    # Factory and lifecycle close must never have run without inference.
                    self.assertFalse(events_file.exists())

                    # First inference without gateway config must fail closed without touching HTTP.
                    with patch(
                        "httpx.AsyncClient.send",
                        side_effect=AssertionError("provider HTTP must not run when factory fails"),
                    ), patch(
                        "httpx.Client.send",
                        side_effect=AssertionError("sync HTTP is forbidden"),
                    ):
                        fail_app = create_fastapi_app(artifact, bind_host="testserver")
                        with TestClient(fail_app, raise_server_exceptions=False) as client:
                            response = client.post("/responses", json={"input": "Hello"})
                            self.assertGreaterEqual(response.status_code, 500)
                    self.assertEqual(events_file.read_text(encoding="utf-8").splitlines(), ["factory"])

                events_file.unlink()
                seen_requests: list[dict[str, Any]] = []

                async def send(_client: Any, request: httpx.Request, **_kwargs: Any) -> httpx.Response:
                    """Verify real model, endpoint, auth, headers, and kwargs hit HTTP."""

                    payload = json.loads(request.content)
                    seen_requests.append(
                        {
                            "url": str(request.url),
                            "model": payload["model"],
                            "temperature": payload.get("temperature"),
                            "auth": request.headers.get("authorization"),
                            "app_header": request.headers.get("x-app"),
                            "hook_header": request.headers.get("x-gateway-hook"),
                        }
                    )
                    return httpx.Response(
                        200,
                        request=request,
                        json={
                            "id": "lazy-completion",
                            "object": "chat.completion",
                            "created": 1,
                            "model": payload["model"],
                            "choices": [
                                {
                                    "index": 0,
                                    "finish_reason": "stop",
                                    "message": {"role": "assistant", "content": "Lazy OK."},
                                }
                            ],
                            "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
                        },
                    )

                with patch.dict(
                    os.environ,
                    {
                        "GATEWAY_URL": "https://lazy-gw.invalid/v1",
                        "GATEWAY_KEY": "lazy-secret-token",
                        "LITELLM_LOCAL_MODEL_COST_MAP": "True",
                    },
                    clear=True,
                ), patch("httpx.AsyncClient.send", new=send), patch(
                    "httpx.Client.send",
                    side_effect=AssertionError("sync HTTP is forbidden"),
                ):
                    live_app = create_fastapi_app(artifact, bind_host="testserver")
                    with TestClient(live_app) as client:
                        reply = client.post("/responses", json={"input": "Hello"})
                        self.assertEqual(reply.status_code, 200, reply.text)
                        self.assertIn("Lazy OK.", reply.text)

                self.assertEqual(
                    seen_requests,
                    [
                        {
                            "url": "https://lazy-gw.invalid/v1/chat/completions",
                            "model": "team/lazy-real",
                            "temperature": 0.25,
                            "auth": "Bearer lazy-secret-token",
                            "app_header": "lazy-demo",
                            "hook_header": "active",
                        }
                    ],
                )
                self.assertEqual(
                    events_file.read_text(encoding="utf-8").splitlines(),
                    [
                        "factory",
                        f"create:openai/team/lazy-real:{framework}",
                        "before:openai/team/lazy-real",
                        "after:openai/team/lazy-real",
                        "close:openai/team/lazy-real",
                    ],
                )

    def test_from_openai_environment_defer_on_compile(self) -> None:
        """defer_on_compile=True compiles offline without env vars and fails closed on inference."""

        with self.assertRaises(TypeError):
            LiteLLMModel.from_openai_environment(defer_on_compile="yes")  # type: ignore[arg-type]

        # Malformed URLs must still fail fast even when defer_on_compile=True during compile.
        with patch.dict(
            os.environ,
            {"OPENAI_MODEL": "chosen", "OPENAI_BASE_URL": "ftp://invalid.test"},
            clear=True,
        ), _compile_scope():
            with self.assertRaisesRegex(ValueError, "HTTP\\(S\\)"):
                LiteLLMModel.from_openai_environment(defer_on_compile=True)

        # Compile placeholder itself must reject inference without touching HTTP or env.
        with patch.dict(os.environ, {}, clear=True), _compile_scope():
            placeholder = LiteLLMModel.from_openai_environment(defer_on_compile=True)
            adk_model = build_for_framework(placeholder, "adk")
            langgraph_model = build_for_framework(placeholder, "langgraph")
        with patch.dict(os.environ, {}, clear=True), patch(
            "httpx.AsyncClient.send",
            side_effect=AssertionError("placeholder must not contact network"),
        ):
            with self.assertRaisesRegex(RuntimeError, "compile-time placeholder"):
                asyncio.run(adk_model.llm_client.acompletion(model="openai/deferred", messages=[], tools=[]))
            with self.assertRaisesRegex(RuntimeError, "compile-time placeholder"):
                langgraph_model.client.completion(model="openai/deferred", messages=[])

        # End-to-end offline compile and runtime loading across both frameworks.
        for framework in ("adk", "langgraph"):
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                agent_dir = _write_offline_agent(
                    root / "agent",
                    """from harnest.agent import Agent
from harnest.model import LiteLLMModel

root_agent = Agent(
    name="offline_demo",
    model=LiteLLMModel.from_openai_environment(defer_on_compile=True),
)
""",
                )
                artifact = root / "compiled"
                with patch.dict(os.environ, {}, clear=True):
                    compile_artifact(agent_dir, artifact, framework=framework)
                    with self.assertRaisesRegex(AgentRuntimeError, "OPENAI_MODEL"):
                        load_compiled_application(artifact)

                with patch.dict(
                    os.environ,
                    {
                        "OPENAI_MODEL": "team/prod",
                        "OPENAI_BASE_URL": "https://prod.invalid/v1",
                    },
                    clear=True,
                ):
                    app = load_compiled_application(artifact)
                    self.assertEqual(app.framework, framework)

    def test_override_model_scope_replaces_deferred_models_across_frameworks(self) -> None:
        """_override_model_scope bypasses failing DeferredModel factories in ADK and LangGraph."""

        from fastapi.testclient import TestClient

        fake_models = {
            "adk": _fake_adk_model("Overridden ADK reply."),
            "langgraph": _fake_langgraph_model("Overridden LangGraph reply."),
        }
        for framework, fake_model in fake_models.items():
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                agent_dir = _write_offline_agent(
                    root / "agent",
                    """from harnest.agent import Agent
from harnest.model import DeferredModel

def failing_factory() -> object:
    raise RuntimeError("runtime model credentials unavailable")

root_agent = Agent(name="offline_demo", model=DeferredModel(failing_factory))
""",
                )
                artifact = root / "compiled"
                with patch.dict(os.environ, {}, clear=True):
                    compile_artifact(agent_dir, artifact, framework=framework)
                    with _override_model_scope(fake_model):
                        app = create_fastapi_app(artifact, bind_host="testserver")
                        with TestClient(app) as client:
                            response = client.post("/responses", json={"input": "Ping"})
                            self.assertEqual(response.status_code, 200, response.text)
                            self.assertIn(f"Overridden {'ADK' if framework == 'adk' else 'LangGraph'} reply.", response.text)

        # Verify connector overrides (including DeferredModel) do not recurse infinitely.
        sentinel = object()
        with _override_model_scope(DeferredModel(lambda: sentinel)):
            self.assertIs(resolve_model(DeferredModel(lambda: (_ for _ in ()).throw(AssertionError("skipped")))), sentinel)

    def test_extension_session_policy_phase_capabilities_are_registered(self) -> None:
        """Session creation and listing policy phases map to lifecycle.session capability."""

        self.assertEqual(_EXTENSION_PHASE_CAPABILITIES["before_create_session"], "lifecycle.session")
        self.assertEqual(_EXTENSION_PHASE_CAPABILITIES["before_list_sessions"], "lifecycle.session")
        self.assertEqual(_EXTENSION_PHASE_CAPABILITIES["session_created"], "lifecycle.session")


import asyncio
from contextlib import asynccontextmanager
import importlib.util
from pathlib import Path
from types import SimpleNamespace
import tempfile
from typing import Any
import unittest
from unittest.mock import patch

from fastapi import FastAPI
from fastapi.testclient import TestClient

from harnest._library import (
    LibraryConventionError,
    activate_authored_library,
    release_authored_library,
)
from harnest.bundle import (
    BundleConventionError,
    compile_application,
    compile_artifact,
    is_compiling as bundle_is_compiling,
)
from harnest.runtime import (
    AgentRuntimeError,
    AppRuntime,
    create_fastapi_app,
    is_compiling as runtime_is_compiling,
    load_compiled_application,
    run_agent_message,
)
from harnest.testing import (
    AgentTestError,
    AppRuntime as RuntimeFromTesting,
    SmokeClient,
    inspect_app,
    override_model,
    replace_model,
    run_agent_tests,
)
from _session_store_fixture import write_session_store


class AuthoredLibraryTests(unittest.TestCase):
    def _write(self, path: Path, contents: str) -> None:
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(contents, encoding="utf-8")

    @staticmethod
    def _backend() -> SimpleNamespace:
        return SimpleNamespace(
            lower_managed=lambda value, **_kwargs: value,
            wrap_managed=lambda target, framework_extensions=(): None,
            validate_advanced=lambda value, fallback_name: SimpleNamespace(
                name=fallback_name,
                target=value.target,
                framework_app=None,
            ),
        )

    def _write_agent(self, root: Path, *, lazy_import: bool = False) -> None:
        write_session_store(root)
        self._write(
            root / "agent.py",
            "from harnest.agent import Agent\n"
            "root_agent = Agent(name='root', model='test/model')\n",
        )
        self._write(root / "instructions.md", "Answer clearly.\n")
        eager_import = (
            "" if lazy_import else "from harnest.lib.storage.queries import normalize\n"
        )
        lazy_import_line = (
            "    from harnest.lib.storage.queries import normalize\n"
            if lazy_import
            else ""
        )
        body = (
            "from harnest.agent import tool\n"
            f"{eager_import}"
            "@tool\n"
            "def lookup(value):\n"
            "    \"\"\"Normalize a lookup value.\"\"\"\n"
            f"{lazy_import_line}"
            "    return normalize(value)\n"
        )
        self._write(root / "tools" / "lookup.py", body)
        self._write(
            root / "lib" / "storage" / "queries.py",
            "def normalize(value):\n"
            "    return str(value).strip().lower()\n",
        )

    def test_nested_namespace_modules_are_available_without_init_files(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "agent"
            self._write_agent(root)
            self._write(
                root / "lib" / "not_a_resource.py",
                "from harnest.agent import tool\n"
                "@tool\n"
                "def hidden(value):\n"
                "    return value\n",
            )
            with patch("harnest.bundle._lowering_adapter", return_value=self._backend()):
                application = compile_application(
                    root, entrypoint="agent:root_agent"
                )

        self.assertEqual([tool.__name__ for tool in application.target.tools], ["lookup"])
        self.assertEqual(application.target.tools[0]("  VALUE "), "value")

    def test_root_initializer_can_export_shared_helpers(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "agent"
            self._write(
                root / "agent.py",
                "from harnest.agent import Agent\n"
                "from harnest.lib import normalize\n"
                "root_agent = Agent(\n"
                "    name=normalize(' ROOT '), model='test/model', instruction='Help.'\n"
                ")\n",
            )
            self._write(
                root / "lib" / "__init__.py",
                "from .formatting import normalize\n",
            )
            self._write(
                root / "lib" / "formatting.py",
                "def normalize(value):\n"
                "    return value.strip().lower()\n",
            )
            self._write(root / "instructions.md", "Help.\n")
            write_session_store(root)
            with patch("harnest.bundle._lowering_adapter", return_value=self._backend()):
                application = compile_application(
                    root, entrypoint="agent:root_agent"
                )

        self.assertEqual(application.target.name, "root")

    def test_advanced_mode_can_import_root_library(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "agent"
            self._write(
                root / "agent.py",
                "from harnest.agent import Agent\n"
                "from harnest.lib.values import APP\n"
                "root_agent = Agent.advanced(APP)\n",
            )
            self._write(root / "lib" / "values.py", "APP = object()\n")
            write_session_store(root)
            with patch("harnest.bundle._lowering_adapter", return_value=self._backend()):
                application = compile_application(
                    root,
                    entrypoint="agent:root_agent",
                    mode="advanced",
                )

        self.assertIsNotNone(application.target)

    def test_compiled_artifact_keeps_lazy_library_imports_available(self):
        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory)
            root = workspace / "agent"
            artifact = workspace / "artifact"
            self._write_agent(root, lazy_import=True)
            with patch("harnest.bundle._lowering_adapter", return_value=self._backend()):
                compile_artifact(root, artifact)
                application = load_compiled_application(artifact)
            try:
                self.assertEqual(application.target.tools[0](" LATE "), "late")
            finally:
                release_authored_library(artifact / "source")

    def test_compilation_retains_telemetry_factory_without_calling_it(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "agent"
            self._write_agent(root)
            self._write(
                root / "lifecycle" / "telemetry.py",
                "from harnest import lifecycle\n"
                "@lifecycle.telemetry_exporter\n"
                "def destination():\n"
                "    raise RuntimeError('must run only at runtime')\n",
            )
            with patch("harnest.bundle._lowering_adapter", return_value=self._backend()):
                application = compile_application(
                    root, entrypoint="agent:root_agent", framework="langgraph"
                )

        self.assertEqual(len(application.telemetry_exporters), 1)
        self.assertEqual(
            application.telemetry_exporters[0].function_name, "destination"
        )

    def test_models_namespace_supplies_agent_contracts_in_compiled_artifact(self):
        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory)
            root = workspace / "agent"
            artifact = workspace / "artifact"
            write_session_store(root)
            self._write(root / "instructions.md", "Answer clearly.\n")
            self._write(
                root / "models" / "support.py",
                "from pydantic import BaseModel\n"
                "class SupportRequest(BaseModel):\n"
                "    question: str\n"
                "class SupportResponse(BaseModel):\n"
                "    answer: str\n",
            )
            self._write(
                root / "agent.py",
                "from harnest.agent import Agent\n"
                "from harnest.models.support import SupportRequest, SupportResponse\n"
                "root_agent = Agent(\n"
                "    name='root', model='test/model',\n"
                "    input_schema=SupportRequest, output_schema=SupportResponse,\n"
                ")\n",
            )
            with patch("harnest.bundle._lowering_adapter", return_value=self._backend()):
                compile_artifact(root, artifact)
                application = load_compiled_application(artifact)
            try:
                self.assertEqual(application.input_schema.__name__, "SupportRequest")
                self.assertEqual(application.output_schema.__name__, "SupportResponse")
                self.assertEqual(
                    application.input_schema.model_validate(
                        {"question": "Status?"}
                    ).question,
                    "Status?",
                )
            finally:
                release_authored_library(artifact / "source")

    def test_models_namespace_supplies_graph_output_contract(self):
        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory)
            root = workspace / "agent"
            artifact = workspace / "artifact"
            write_session_store(root)
            self._write(
                root / "models" / "support.py",
                "from typing import Any\n"
                "from harnest.structured import FrameworkMetadata\n"
                "from pydantic import BaseModel\n"
                "class TurnMetadata(BaseModel):\n"
                "    adk: dict[str, Any] | None = None\n"
                "    langgraph: dict[str, Any] | None = None\n"
                "class SupportResponse(BaseModel):\n"
                "    answer: str\n"
                "    metadata: FrameworkMetadata[TurnMetadata]\n",
            )
            self._write(
                root / "agent.py",
                "from harnest.graph import START, Edge, Event, Graph\n"
                "from harnest.models.support import SupportResponse\n"
                "def answer(value):\n"
                "    return Event(output={'answer': value})\n"
                "root_agent = Graph(\n"
                "    name='root', nodes={'answer': answer},\n"
                "    edges=(Edge(START, 'answer'),),\n"
                "    output_schema=SupportResponse,\n"
                ")\n",
            )
            with patch("harnest.bundle._lowering_adapter", return_value=self._backend()):
                compile_artifact(root, artifact)
                application = load_compiled_application(artifact)
            try:
                from harnest.structured import framework_metadata_field

                self.assertEqual(application.output_schema.__name__, "SupportResponse")
                self.assertEqual(
                    framework_metadata_field(application.output_schema), "metadata"
                )
            finally:
                release_authored_library(artifact / "source")

    def test_authored_unit_and_smoke_tests_can_import_library(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "agent"
            self._write_agent(root)
            test_source = (
                "from harnest.lib.storage.queries import normalize\n"
                "def test_library_is_importable(agent):\n"
                "    assert agent.name == 'root'\n"
                "    assert normalize(' TEST ') == 'test'\n"
            )
            self._write(root / "tests" / "unit" / "test_lib.py", test_source)
            self._write(root / "tests" / "smoke" / "test_smoke_lib.py", test_source)
            with patch("harnest.bundle._lowering_adapter", return_value=self._backend()):
                exit_code = run_agent_tests(root, include_smoke=True)

        self.assertEqual(exit_code, 0)

    def test_authored_unit_lane_does_not_start_mcp_client_lifecycle(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "agent"
            self._write_agent(root)
            self._write(
                root / "lib" / "mcp_gateway.py",
                "from harnest.mcp import MCPClientLifecycle\n"
                "starts = 0\n"
                "class GatewayLifecycle(MCPClientLifecycle):\n"
                "    def start(self, context):\n"
                "        global starts\n"
                "        starts += 1\n"
                "        raise AssertionError('unit tests started MCP lifecycle')\n",
            )
            self._write(
                root / "mcp" / "catalog.py",
                "from harnest.lib.mcp_gateway import GatewayLifecycle\n"
                "from harnest.mcp import MCPClient\n"
                "def client():\n"
                "    return MCPClient.streamable_http(\n"
                "        'https://offline.invalid/mcp',\n"
                "        lifecycle=GatewayLifecycle(),\n"
                "    )\n",
            )
            self._write(
                root / "tests" / "unit" / "test_mcp_gateway.py",
                "from harnest.lib import mcp_gateway\n"
                "def test_lifecycle_remains_lazy(agent):\n"
                "    assert agent.name == 'root'\n"
                "    assert mcp_gateway.starts == 0\n",
            )
            with (
                patch("harnest.bundle._lowering_adapter", return_value=self._backend()),
                patch("harnest.testing.create_fastapi_app") as create_app,
            ):
                exit_code = run_agent_tests(root)

        self.assertEqual(exit_code, 0)
        create_app.assert_not_called()

    def test_smoke_tests_share_one_compiled_server_lifecycle(self):
        lifecycle = {"started": 0, "closed": 0}

        @asynccontextmanager
        async def lifespan(_app):
            lifecycle["started"] += 1
            yield
            lifecycle["closed"] += 1

        app = FastAPI(lifespan=lifespan)

        @app.get("/health")
        async def health():
            return {"status": "ok"}

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "agent"
            self._write_agent(root)
            self._write(
                root / "tests/unit/test_shared_smoke_lifecycle_unit.py",
                "def test_agent(agent):\n    assert agent.name == 'root'\n",
            )
            first_smoke_test = (
                "def test_server(client):\n"
                "    assert client.get('/health').json() == {'status': 'ok'}\n"
                "    client.headers['x-test-user'] = 'first'\n"
                "    client.cookies.set('test-session', 'first')\n"
            )
            second_smoke_test = (
                "def test_server(client):\n"
                "    assert client.get('/health').json() == {'status': 'ok'}\n"
                "    assert 'x-test-user' not in client.headers\n"
                "    assert client.cookies.get('test-session') is None\n"
            )
            self._write(
                root / "tests/smoke/test_shared_smoke_lifecycle_first.py",
                first_smoke_test,
            )
            self._write(
                root / "tests/smoke/test_shared_smoke_lifecycle_second.py",
                second_smoke_test,
            )
            with (
                patch("harnest.bundle._lowering_adapter", return_value=self._backend()),
                patch("harnest.testing.create_fastapi_app", return_value=app),
            ):
                exit_code = run_agent_tests(root, include_smoke=True)

        self.assertEqual(exit_code, 0)
        self.assertEqual(lifecycle, {"started": 1, "closed": 1})

    def test_unit_client_fixture_rejection_does_not_start_server(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "agent"
            self._write_agent(root)
            self._write(
                root / "tests/unit/test_invalid_client.py",
                "def test_client_is_smoke_only(client):\n"
                "    raise AssertionError('the fixture should reject first')\n"
                "def test_smoke_is_smoke_only(smoke):\n"
                "    raise AssertionError('the fixture should reject first')\n",
            )
            with (
                patch("harnest.bundle._lowering_adapter", return_value=self._backend()),
                patch("harnest.testing.create_fastapi_app") as create_app,
            ):
                exit_code = run_agent_tests(root)

        self.assertNotEqual(exit_code, 0)
        create_app.assert_not_called()

    def test_smoke_tests_keep_shared_memory_store_open(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "agent"
            self._write(
                root / "agent.py",
                "from harnest.graph import START, Edge, Event, Graph\n"
                "def answer(value):\n"
                "    return Event(output=f'{value}:ok', message=f'{value}:ok')\n"
                "root_agent = Graph(\n"
                "    name='shared_store', nodes={'answer': answer},\n"
                "    edges=(Edge(START, 'answer'),),\n"
                ")\n",
            )
            self._write(root / "instructions.md", "Respond deterministically.\n")
            self._write(
                root / "agent-card.yaml",
                "name: Shared store\n"
                "description: Verifies smoke-test storage ownership.\n"
                "version: 0.1.0\n",
            )
            self._write(
                root / "lib/storage.py",
                "from harnest.store import MemoryStore\n"
                "store = MemoryStore()\n",
            )
            self._write(
                root / "lifecycle/storage.py",
                "from harnest.lib.storage import store\n"
                "from harnest import lifecycle\n"
                "@lifecycle.storage.sessions\n"
                "def sessions(): return store\n"
                "@lifecycle.storage.durability\n"
                "def checkpoints(): return store\n",
            )
            self._write(
                root / "tests/unit/test_shared_memory_store_agent.py",
                "def test_agent(agent):\n"
                "    assert agent.name == 'shared_store'\n",
            )
            for name, value in (("first", "one"), ("second", "two")):
                self._write(
                    root / f"tests/smoke/test_{name}.py",
                    "def test_response(smoke):\n"
                    f"    result = smoke.respond({value!r})\n"
                    f"    assert result['outputText'] == {f'{value}:ok'!r}\n",
                )

            exit_code = run_agent_tests(root, include_smoke=True)

        self.assertEqual(exit_code, 0)

    def test_nested_subagents_cannot_define_root_owned_modules(self):
        for folder, message in (
            ("lib", "authored libraries are root-only"),
            ("models", "authored models are root-only"),
        ):
            with (
                self.subTest(folder=folder),
                tempfile.TemporaryDirectory() as directory,
            ):
                root = Path(directory) / "agent"
                self._write_agent(root)
                nested = root / "subagents" / "helper"
                self._write(
                    nested / "agent.py",
                    "from harnest.agent import Agent\n"
                    "helper = Agent(name='helper', model='test/model')\n",
                )
                self._write(nested / "instructions.md", "Help.\n")
                self._write(nested / folder / "private.py", "VALUE = 1\n")
                with patch("harnest.bundle._lowering_adapter", return_value=self._backend()):
                    with self.assertRaisesRegex(BundleConventionError, message):
                        compile_application(root, entrypoint="agent:root_agent")

    def test_models_namespace_rejects_invalid_module_names(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "agent"
            self._write_agent(root)
            self._write(root / "models" / "bad-name.py", "VALUE = 1\n")
            with patch("harnest.bundle._lowering_adapter", return_value=self._backend()):
                with self.assertRaisesRegex(
                    BundleConventionError,
                    "authored models module names must be valid Python identifiers",
                ):
                    compile_application(root, entrypoint="agent:root_agent")

    def test_models_namespace_cannot_mix_two_agent_roots(self):
        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory)
            first = workspace / "first"
            second = workspace / "second"
            self._write(first / "models" / "contract.py", "VALUE = 1\n")
            self._write(second / "models" / "contract.py", "VALUE = 2\n")
            self.assertTrue(activate_authored_library(first))
            try:
                with self.assertRaisesRegex(
                    LibraryConventionError, "harnest.models is already bound"
                ):
                    activate_authored_library(second)
            finally:
                release_authored_library(first)

    def test_library_rejects_symlinks_invalid_names_and_import_collisions(self):
        cases = {
            "symlink": "authored lib cannot contain symlinks",
            "invalid": "valid Python identifiers",
            "collision": "authored lib import collision",
        }
        for case, expected in cases.items():
            with self.subTest(case=case), tempfile.TemporaryDirectory() as directory:
                root = Path(directory) / "agent"
                self._write_agent(root)
                if case == "symlink":
                    (root / "lib" / "linked.py").symlink_to(
                        root / "lib" / "storage" / "queries.py"
                    )
                elif case == "invalid":
                    self._write(root / "lib" / "bad-name.py", "VALUE = 1\n")
                else:
                    self._write(root / "lib" / "storage.py", "VALUE = 1\n")
                with patch("harnest.bundle._lowering_adapter", return_value=self._backend()):
                    with self.assertRaisesRegex(BundleConventionError, expected):
                        compile_application(root, entrypoint="agent:root_agent")

    def test_runtime_rejects_binding_two_agent_libraries(self):
        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory)
            artifacts = []
            with patch("harnest.bundle._lowering_adapter", return_value=self._backend()):
                for name in ("first", "second"):
                    root = workspace / name
                    artifact = workspace / f"{name}-artifact"
                    self._write_agent(root)
                    compile_artifact(root, artifact)
                    artifacts.append(artifact)
                load_compiled_application(artifacts[0])
                try:
                    with self.assertRaisesRegex(
                        AgentRuntimeError, "harnest.lib is already bound"
                    ):
                        load_compiled_application(artifacts[1])
                finally:
                    release_authored_library(artifacts[0] / "source")

    def test_direct_execution_failure_releases_library_binding(self):
        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory)
            first = self._compile_named_artifact(workspace, "first")
            second = self._compile_named_artifact(workspace, "second")
            with patch(
                "harnest.runtime._apply_observability_defaults",
                side_effect=RuntimeError("observability failed"),
            ):
                with self.assertRaisesRegex(RuntimeError, "observability failed"):
                    asyncio.run(run_agent_message(first, "hello"))
            with patch("harnest.bundle._lowering_adapter", return_value=self._backend()):
                load_compiled_application(second)
            release_authored_library(second / "source")

    def test_server_construction_failure_releases_library_binding(self):
        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory)
            first = self._compile_named_artifact(workspace, "first")
            second = self._compile_named_artifact(workspace, "second")
            with self.assertRaisesRegex(AgentRuntimeError, "agent-card.yaml"):
                create_fastapi_app(first)
            with patch("harnest.bundle._lowering_adapter", return_value=self._backend()):
                load_compiled_application(second)
            release_authored_library(second / "source")

    def _compile_named_artifact(self, workspace: Path, name: str) -> Path:
        root = workspace / name
        artifact = workspace / f"{name}-artifact"
        self._write_agent(root)
        with patch("harnest.bundle._lowering_adapter", return_value=self._backend()):
            compile_artifact(root, artifact)
        return artifact


def _adk_scripted_llm(reply: str) -> Any:
    """Build a minimal deterministic ADK BaseLlm returning a fixed reply."""

    from google.adk.models.base_llm import BaseLlm
    from google.adk.models.llm_response import LlmResponse
    from google.genai import types

    class _ScriptedADKLlm(BaseLlm):
        """Return one deterministic text response for offline smoke tests."""

        model: str = "scripted-adk"

        async def generate_content_async(
            self, llm_request: Any, stream: bool = False
        ) -> Any:
            """Yield a single text LlmResponse ignoring provider network state."""

            del llm_request, stream
            yield LlmResponse(
                content=types.Content(role="model", parts=[types.Part(text=reply)])
            )

    return _ScriptedADKLlm()


def _langgraph_scripted_llm(*replies: str) -> Any:
    """Build a minimal deterministic LangChain fake chat model returning replies."""

    from langchain_core.language_models.fake_chat_models import GenericFakeChatModel
    from langchain_core.messages import AIMessage

    return GenericFakeChatModel(
        messages=iter([AIMessage(content=text) for text in replies])
    )


def _write_deferred_model_agent(
    root: Path, *, with_custom_store: bool = False
) -> None:
    """Author a portable agent whose DeferredModel fails if evaluated without override."""

    root.mkdir(parents=True, exist_ok=True)
    (root / "instructions.md").write_text("Answer briefly.\n", encoding="utf-8")
    (root / "agent-card.yaml").write_text(
        "name: Runtime handle test\ndescription: Offline testing fixture.\nversion: 1.0.0\n",
        encoding="utf-8",
    )
    (root / "agent.py").write_text(
        "from harnest.agent import Agent\n"
        "from harnest.model import DeferredModel\n"
        "def _boom():\n"
        "    raise RuntimeError('authored model factory must not run under override_model')\n"
        "root_agent = Agent(name='demo_agent', model=DeferredModel(_boom))\n",
        encoding="utf-8",
    )
    (root / "lifecycle").mkdir(parents=True, exist_ok=True)
    custom_block = ""
    # Attach a custom store when exercising AppRuntime.custom_stores projection.
    if with_custom_store:
        custom_block = (
            "class _KVStore:\n"
            "    def __init__(self):\n"
            "        self.data = {'ready': True}\n"
            "    async def start(self):\n"
            "        return None\n"
            "    async def close(self):\n"
            "        return None\n"
            "_kv = _KVStore()\n"
            "@lifecycle.storage.custom('kv')\n"
            "def kv():\n"
            "    return _kv\n"
        )
    (root / "lifecycle" / "storage.py").write_text(
        "from harnest import lifecycle\n"
        "from harnest.store import MemoryStore\n"
        "store = MemoryStore()\n"
        "@lifecycle.storage.sessions\n"
        "def sessions():\n"
        "    return store\n"
        "@lifecycle.storage.durability\n"
        "def checkpoints():\n"
        "    return store\n"
        f"{custom_block}",
        encoding="utf-8",
    )


@unittest.skipUnless(
    importlib.util.find_spec("google.adk") and importlib.util.find_spec("langgraph"),
    "both google-adk and langgraph dependencies are required",
)
class AppRuntimeAndModelTestingHelpersTests(unittest.TestCase):
    """Verify AppRuntime inspection, SmokeClient/runtime fixture, model overrides, and unit binding."""

    def test_public_reexports_and_inspect_app_validation(self) -> None:
        """Verify is_compiling and AppRuntime identity plus fail-closed inspect_app errors."""

        self.assertIs(runtime_is_compiling, bundle_is_compiling)
        self.assertIs(RuntimeFromTesting, AppRuntime)

        bare = FastAPI()
        with self.assertRaises(AgentTestError):
            inspect_app(bare)
        with self.assertRaises(AgentTestError):
            inspect_app(TestClient(bare))
        bare.state.harnest = "not-an-app-runtime"
        with self.assertRaises(AgentTestError):
            inspect_app(bare)
        with self.assertRaises(AgentTestError):
            inspect_app(object())

    def test_inspect_app_override_model_and_replace_model_across_adk_and_langgraph(
        self,
    ) -> None:
        """Exercise inspect_app, override_model, and replace_model end-to-end on ADK and LangGraph."""

        for framework in ("adk", "langgraph"):
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as directory:
                workspace = Path(directory)
                source = workspace / "agent"
                artifact = workspace / "artifact"
                _write_deferred_model_agent(source, with_custom_store=True)
                compile_artifact(source, artifact, framework=framework)

                initial_model = (
                    _adk_scripted_llm("initial-adk")
                    if framework == "adk"
                    else _langgraph_scripted_llm("initial-lg-1", "initial-lg-2")
                )
                swapped_model = (
                    _adk_scripted_llm("replaced-adk")
                    if framework == "adk"
                    else _langgraph_scripted_llm("replaced-lg")
                )

                with override_model(initial_model):
                    app = create_fastapi_app(artifact)

                with TestClient(app) as client:
                    smoke = SmokeClient(client)
                    handle = inspect_app(app)
                    self.assertIsInstance(handle, AppRuntime)
                    self.assertIs(inspect_app(client), handle)
                    self.assertIs(inspect_app(smoke), handle)
                    self.assertIs(smoke.client, client)
                    self.assertIs(smoke.app, app)
                    self.assertIs(smoke.runtime, handle)
                    self.assertEqual(handle.application.framework, framework)
                    self.assertIsNotNone(handle.driver)
                    self.assertIsNotNone(handle.base_driver)
                    self.assertIsNot(handle.driver, handle.base_driver)
                    self.assertIsNotNone(handle.root_agent)
                    self.assertIs(handle.session_store, handle.application.session_store)
                    self.assertIs(handle.durability_store, handle.application.durability_store)
                    self.assertIs(handle.checkpointer, handle.application.checkpointer)
                    self.assertIs(handle.storage_registry, handle.application.storage_registry)
                    self.assertIn("kv", handle.custom_stores)
                    with self.assertRaises(TypeError):
                        handle.custom_stores["other"] = object()  # type: ignore[index]

                    # Live /responses executes the model injected by override_model.
                    first = smoke.respond("hello")
                    expected_first = "initial-adk" if framework == "adk" else "initial-lg-1"
                    self.assertEqual(first["outputText"], expected_first)

                    # replace_model swaps the live model and restores it on context exit.
                    with replace_model(client, swapped_model) as yielded:
                        self.assertIs(yielded, handle)
                        swapped = smoke.respond("second")
                        expected_swapped = (
                            "replaced-adk" if framework == "adk" else "replaced-lg"
                        )
                        self.assertEqual(swapped["outputText"], expected_swapped)

                    restored = smoke.respond("third")
                    expected_restored = (
                        "initial-adk" if framework == "adk" else "initial-lg-2"
                    )
                    self.assertEqual(restored["outputText"], expected_restored)

    def test_advanced_adk_app_exposes_app_runtime_and_supports_replace_model(
        self,
    ) -> None:
        """Native ADK framework servers populate app.state.harnest and support live replace_model."""

        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory)
            source = workspace / "agent"
            artifact = workspace / "artifact"
            source.mkdir()
            (source / "instructions.md").write_text("Answer.\n", encoding="utf-8")
            (source / "agent-card.yaml").write_text(
                "name: Advanced ADK\ndescription: Native server test.\nversion: 1.0.0\n",
                encoding="utf-8",
            )
            (source / "agent.py").write_text(
                "from google.adk.agents import LlmAgent\n"
                "from google.adk.models.base_llm import BaseLlm\n"
                "from google.adk.models.llm_response import LlmResponse\n"
                "from google.genai import types\n"
                "from harnest.agent import Agent\n"
                "class _OriginalLlm(BaseLlm):\n"
                "    model: str = 'orig'\n"
                "    async def generate_content_async(self, llm_request, stream=False):\n"
                "        yield LlmResponse(content=types.Content(role='model', parts=[types.Part(text='adv-orig')]))\n"
                "root_agent = Agent.advanced(LlmAgent(name='adv_adk', model=_OriginalLlm()))\n",
                encoding="utf-8",
            )
            write_session_store(source)
            compile_artifact(source, artifact, framework="adk", mode="advanced")
            app = create_fastapi_app(artifact, bind_host="127.0.0.1")
            with TestClient(app, base_url="http://127.0.0.1") as client:
                handle = inspect_app(client)
                self.assertEqual(handle.application.mode, "advanced")
                self.assertIsNotNone(handle.driver)
                self.assertIsNotNone(handle.base_driver)
                self.assertIs(handle.root_agent, handle.application.framework_app.root_agent)
                self.assertIs(handle.session_store, handle.application.session_store)
                smoke = SmokeClient(client)
                self.assertEqual(smoke.respond("hi")["outputText"], "adv-orig")
                with replace_model(smoke, _adk_scripted_llm("adv-swapped")):
                    self.assertEqual(smoke.respond("hi")["outputText"], "adv-swapped")
                self.assertEqual(smoke.respond("hi")["outputText"], "adv-orig")

    def test_runtime_pytest_fixture_works_in_smoke_and_fails_in_unit_lane(self) -> None:
        """Inject typed runtime fixture in smoke tests and reject it in unit tests without server start."""

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "agent"
            root.mkdir()
            (root / "instructions.md").write_text("Respond.\n", encoding="utf-8")
            (root / "agent-card.yaml").write_text(
                "name: Fixture test\ndescription: Smoke fixture test.\nversion: 1.0.0\n",
                encoding="utf-8",
            )
            (root / "agent.py").write_text(
                "from harnest.graph import START, Edge, Event, Graph\n"
                "def answer(value):\n"
                "    return Event(output=f'echo:{value}', message=f'echo:{value}')\n"
                "root_agent = Graph(name='fx_agent', nodes={'answer': answer}, edges=(Edge(START, 'answer'),))\n",
                encoding="utf-8",
            )
            write_session_store(root)
            smoke_test = root / "tests" / "smoke" / "test_runtime_fixture.py"
            smoke_test.parent.mkdir(parents=True)
            smoke_test.write_text(
                "from harnest.testing import AppRuntime, inspect_app\n"
                "def test_runtime_and_smoke_properties(client, smoke, runtime):\n"
                "    assert isinstance(runtime, AppRuntime)\n"
                "    assert smoke.client is client\n"
                "    assert smoke.app is client.app\n"
                "    assert smoke.runtime is runtime\n"
                "    assert inspect_app(client) is runtime\n"
                "    assert runtime.session_store is not None\n"
                "    assert smoke.respond('ping')['outputText'] == 'echo:ping'\n",
                encoding="utf-8",
            )
            self.assertEqual(run_agent_tests(root, include_smoke=True), 0)

            # Unit tests requesting runtime must fail cleanly before constructing the app.
            unit_test = root / "tests" / "unit" / "test_bad_runtime_fixture.py"
            unit_test.parent.mkdir(parents=True)
            unit_test.write_text(
                "def test_unit_cannot_use_runtime(runtime):\n"
                "    raise AssertionError('runtime fixture must be rejected in unit tests')\n",
                encoding="utf-8",
            )
            with patch("harnest.testing.create_fastapi_app") as create_app:
                self.assertNotEqual(run_agent_tests(root, include_smoke=False), 0)
            create_app.assert_not_called()

    def test_compiled_units_middleware_binds_active_units_for_http_hook_dispatch(
        self,
    ) -> None:
        """HTTP routes calling harnest.units.ainvoke_hook reuse application.compiled_units automatically."""

        from dataclasses import replace as dc_replace
        from harnest.compiled_units_bindings import UnitDescriptor
        from harnest.units import _active_units

        calls: list[tuple[str, dict[str, Any]]] = []

        class _FakeInvoker:
            """Record hook calls dispatched through the active CompiledUnits middleware."""

            async def invoke(
                self,
                descriptor: UnitDescriptor,
                payload: dict[str, Any],
                *,
                approvals: bool = False,
                timeout: float | None = None,
            ) -> dict[str, Any]:
                """Return a deterministic payload proving compiled units were bound."""

                del approvals, timeout
                calls.append((descriptor.name, dict(payload)))
                return {"hook": descriptor.name, "seen": payload}

        descriptor = UnitDescriptor(
            name="audit_request",
            kind="hook",
            description="Test hook",
            input_schema={"type": "object"},
            resumable=False,
            options={},
            source="hooks/audit_request.unit",
            language="sidecar",
        )

        class _FakeCompiledUnits:
            """Minimal CompiledUnits stand-in exposing one private hook."""

            def __init__(self, root: Path) -> None:
                """Register the fake hook descriptor and invoker for one root."""

                self.root = root
                self.hooks = {"audit_request": _FakeInvoker()}
                self.binaries: dict[str, Path] = {}

            def hook_descriptor(self, name: str) -> UnitDescriptor | None:
                """Return the registered descriptor for audit_request."""

                return descriptor if name == "audit_request" else None

        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory)
            source = workspace / "agent"
            artifact = workspace / "artifact"
            source.mkdir()
            (source / "instructions.md").write_text("Answer.\n", encoding="utf-8")
            (source / "agent-card.yaml").write_text(
                "name: Units HTTP test\ndescription: Active units middleware test.\nversion: 1.0.0\n",
                encoding="utf-8",
            )
            (source / "agent.py").write_text(
                "from harnest.graph import START, Edge, Event, Graph\n"
                "def answer(value):\n"
                "    return Event(output='ok', message='ok')\n"
                "root_agent = Graph(name='units_http', nodes={'answer': answer}, edges=(Edge(START, 'answer'),))\n",
                encoding="utf-8",
            )
            (source / "lifecycle").mkdir()
            (source / "lifecycle" / "routes.py").write_text(
                "from fastapi import APIRouter, Request\n"
                "from harnest import lifecycle\n"
                "from harnest.units import ainvoke_hook\n"
                "@lifecycle.http.before\n"
                "async def before_http(context, request):\n"
                "    await ainvoke_hook('audit_request', {'stage': 'before', 'path': request.path})\n"
                "    return context.next()\n"
                "@lifecycle.http_routes\n"
                "def routes(_agent):\n"
                "    router = APIRouter()\n"
                "    @router.post('/hook-check')\n"
                "    async def hook_check(request: Request):\n"
                "        return await ainvoke_hook('audit_request', {'stage': 'route', 'path': request.url.path})\n"
                "    return router\n",
                encoding="utf-8",
            )
            write_session_store(source)
            compile_artifact(source, artifact, framework="langgraph")

            fake_units = _FakeCompiledUnits(artifact / "source")
            real_loader = load_compiled_application

            def _load_with_units(path: Any) -> Any:
                """Attach fake compiled_units onto the loaded CompiledApplication."""

                return dc_replace(real_loader(path), compiled_units=fake_units)

            with patch("harnest.runtime.load_compiled_application", side_effect=_load_with_units):
                app = create_fastapi_app(artifact)

            self.assertIsNone(_active_units())
            with TestClient(app) as client:
                response = client.post("/hook-check")
                self.assertEqual(response.status_code, 200, response.text)
                self.assertEqual(
                    response.json(),
                    {"hook": "audit_request", "seen": {"stage": "route", "path": "/hook-check"}},
                )
            self.assertEqual(
                calls,
                [
                    ("audit_request", {"stage": "before", "path": "/hook-check"}),
                    ("audit_request", {"stage": "route", "path": "/hook-check"}),
                ],
            )
            self.assertIsNone(_active_units())


if __name__ == "__main__":
    unittest.main()

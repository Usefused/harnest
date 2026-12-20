"""Framework adapter contract: every registered framework is complete, and a new
framework plugs into shared Harnest code without editing it."""

from _framework_testing import build_for_framework

import ast
import asyncio
from contextlib import contextmanager
from contextvars import copy_context
import tempfile
from dataclasses import replace
import importlib
import importlib.util
from importlib import metadata as importlib_metadata
import inspect
import json
from pathlib import Path
import sys
import re
import tomllib
import unittest
from unittest.mock import patch
import warnings

from harnest.application import CompiledApplication
from harnest.frameworks import (
    Capability,
    FrameworkAdapter,
    FrameworkConventionError,
    RuntimeSessions,
    UnsupportedFrameworkFeature,
    framework_metadata,
    framework_names,
    get_framework,
)
from harnest.frameworks import UnknownFrameworkError, registry
from harnest.frameworks.base import adapter_contract_gaps
from harnest.testing import assert_framework_adapter
from harnest.frameworks.context import current_framework, framework_scope
from harnest.bundle import compile_application
from harnest._library import release_authored_library
from harnest.model import LiteLLMModel
from harnest.runtime import _runtime_driver
from harnest.runtime_contract import AgentInfo, InvocationRequest, InvocationResult
from harnest.store_postgres_schema import SCHEMA_SQL
from harnest.token_reduction import reduce_request
from harnest.tokens import TokenPolicy, TokenRequest

_ROOT = Path(__file__).resolve().parents[2]

class RegisteredFrameworkContractTests(unittest.TestCase):
    def test_every_registered_framework_has_a_complete_adapter(self):
        for name in framework_names():
            with self.subTest(framework=name):
                adapter = get_framework(name)
                self.assertIsInstance(adapter, FrameworkAdapter)
                self.assertFalse(inspect.isabstract(type(adapter)))
                # The same rule the registry enforces at load time (CAPABILITY_HOOKS).
                self.assertEqual(adapter_contract_gaps(type(adapter), adapter.metadata.capabilities), ())

    def test_defaults_pass_the_plugin_author_contract_check(self):
        """The public helper accepts the defaults, including their import-weight check."""
        for name in registry.default_adapter_names():
            with self.subTest(framework=name):
                self.assertEqual(assert_framework_adapter(name), framework_metadata()[name])

    def test_frameworks_without_a_capability_report_it_clearly(self):
        adapter = get_framework("langgraph")
        self.assertFalse(adapter.supports(Capability.FRAMEWORK_API_SERVER))
        with self.assertRaisesRegex(UnsupportedFrameworkFeature, "LangGraph does not support"):
            adapter.build_framework_server("artifact", object())

    def test_package_extras_match_framework_metadata(self):
        extras = tomllib.loads((_ROOT / "pyproject.toml").read_text())["project"][
            "optional-dependencies"
        ]
        for name, metadata in framework_metadata().items():
            with self.subTest(framework=name):
                extra = metadata.install_extra
                self.assertIn(f"harnest-{extra}", metadata.managed_requirements)
                self.assertEqual(extras[extra], [f"harnest-{extra}"])
                self.assertEqual(extras[f"{extra}-mcp"], [f"harnest-{extra}[mcp]"])

    def test_default_framework_is_registered(self):
        """One default in frameworks.json replaces scattered "adk" literals."""
        self.assertIn(registry.default_framework(), framework_names())
        self.assertEqual(registry.DEFAULT_FRAMEWORK, registry.default_framework())

    def test_shared_code_names_frameworks_only_where_expected(self):
        """Framework-specific code belongs in its adapter; new framework literals fail here."""
        names = set(framework_names())
        # Each remaining literal and why it is not adapter code.
        expected = {
            # The config.yaml name of the built-in evaluation runner, which
            # predates evaluation engines; it is not the agent framework.
            "src/harnest/_eval_runner_config.py": 1,
            "engine/evaluation.go": 1,
            # harnest upgrade rewrites retired LangGraph-only method names.
            "src/harnest/upgrade_framework_source.py": 1,
        }
        found = {**_python_framework_literals(names), **_go_framework_literals(names)}
        self.assertEqual(found, expected)

    def test_go_cli_embeds_the_generated_default_catalogue(self):
        """The Go CLI validates projects before Python exists, so it embeds the defaults."""
        catalogue = _load_script("framework_catalogue")
        embedded = _ROOT / "internal/frameworks/frameworks.json"
        self.assertEqual(
            embedded.read_text(encoding="utf-8"),
            catalogue.render_catalogue(),
            "run python scripts/framework_catalogue.py",
        )

    def test_defaults_register_like_plugins_from_their_own_metadata(self):
        """Each default adapter's metadata is the framework.json in its package."""
        for name in registry.default_adapter_names():
            with self.subTest(framework=name):
                package = type(get_framework(name)).__module__.rpartition(".")[0]
                declared = json.loads(
                    (_ROOT / "src" / Path(*package.split(".")) / "framework.json").read_text()
                )
                self.assertEqual(declared["name"], name)
                self.assertEqual(framework_metadata()[name].distribution, declared["distribution"])

    def test_config_schema_offers_exactly_the_default_frameworks(self):
        config = json.loads((_ROOT / "schemas/config.schema.json").read_text())
        framework = config["properties"]["spec"]["properties"]["framework"]
        self.assertEqual(framework["properties"]["name"]["anyOf"][0]["enum"], list(registry.default_adapter_names()))
        self.assertEqual(framework["if"]["properties"]["name"]["enum"], list(registry.default_adapter_names()))

    def test_postgres_schema_is_framework_neutral(self):
        """Framework registration no longer requires a database schema migration."""
        self.assertNotIn("CHECK (framework IN", SCHEMA_SQL)


class _EchoDriver:
    """A framework runtime with no SDK: it answers with the user's input."""

    def __init__(self, application):
        self.info = AgentInfo(
            id=application.name,
            name=application.name,
            description="echo fixture",
            card={},
            framework="echo",
            mode=application.mode,
        )
        self.closed = False

    async def invoke(self, request: InvocationRequest) -> InvocationResult:
        return InvocationResult(
            text=request.input,
            events=({"type": "message", "text": request.input},),
            result=request.input,
            session_id=request.session_id,
            metadata={**request.metadata, "model_adapter": LiteLLMModel("echo/model").build()[0]},
        )

    async def create_session(self, *, session_id, user_id, state):
        raise NotImplementedError

    async def get_session(self, *, session_id, user_id):
        return None

    async def list_sessions(self, *, user_id, after=None, limit=None):
        return ()

    async def get_session_messages(self, *, session_id, user_id, **options):
        return ()

    async def update_session(self, *, session_id, user_id, **changes):
        raise NotImplementedError

    async def delete_session(self, *, session_id, user_id):
        return False

    async def stream(self, request: InvocationRequest):
        result = await self.invoke(request)
        yield {"type": "message", "text": result.text}

    async def close(self) -> None:
        self.closed = True


class _EchoFramework(FrameworkAdapter):
    """The smallest adapter: only the required hooks, no optional capabilities."""

    framework_extension_label = "EchoExtension"

    def lower_agent(self, definition, *, framework_extensions, checkpointer):
        return definition

    def validate_advanced(self, value, *, fallback_name):
        raise NotImplementedError

    def build_litellm_model(self, model):
        return ("echo-model", model)

    def create_runtime_driver(
        self, application, *, card, extra_endpoints, sessions, extension_manager
    ):
        return _EchoDriver(application)

    def framework_extension_type(self):
        return object

    def model_lifecycle_extension(self, pipeline):
        return None

    def is_user_turn(self, message):
        return message.get("speaker") == "person"

    def is_instruction(self, message):
        return message.get("speaker") == "system"

    def reduce_tool_result(self, message, limit):
        if message.get("speaker") == "tool":
            message["text"] = message["text"][:limit]

    def mcp_tools(self, calls, schemas, *, server_name, interceptors):
        return list(schemas)


def _load_script(name):
    """Import one repository script by file path."""

    spec = importlib.util.spec_from_file_location(name, _ROOT / "scripts" / f"{name}.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _clear_registry_caches():
    """Forget discovered adapters so the next lookup rescans entry points."""

    for cached in (registry._discovery, registry.framework_metadata, registry.get_framework):
        cached.cache_clear()


_ECHO_METADATA = {
    "name": "echo",
    "display_name": "Echo",
    "distribution": "echo-framework",
    "versions": ">=1,<2",
    "requirements": ["echo-framework>=1,<2"],
    "capabilities": [],
}


@contextmanager
def _installed_plugins(plugins):
    """Install adapter packages through the ``harnest.frameworks`` entry-point group.

    ``plugins`` maps an entry-point name to ``(package, metadata, adapter source)``.
    Yield the import root so tests can customize packages before discovery.
    Each package holds ``framework.json`` and ``adapter.py`` as an installed distribution would.
    """

    with tempfile.TemporaryDirectory() as directory:
        points = []
        for name, (package, metadata, source) in plugins.items():
            root = Path(directory) / package
            root.mkdir()
            (root / "__init__.py").write_text("")
            (root / "framework.json").write_text(json.dumps(metadata))
            (root / "adapter.py").write_text(source)
            points.append(
                importlib_metadata.EntryPoint(name=name, value=f"{package}.adapter:Adapter", group=registry.ENTRY_POINT_GROUP)
            )
        sys.path.insert(0, directory)
        _clear_registry_caches()
        try:
            with patch.object(registry, "_plugin_entry_points", return_value=points):
                yield Path(directory)
        finally:
            sys.path.remove(directory)
            for package, _, _ in plugins.values():
                for module in [key for key in sys.modules if key == package or key.startswith(package + ".")]:
                    del sys.modules[module]
            _clear_registry_caches()


# A plugin that subclasses the contract but implements no hooks.
_ABSTRACT_ADAPTER = "from harnest.frameworks import FrameworkAdapter\n\nclass Adapter(FrameworkAdapter):\n    pass\n"


@contextmanager
def _registered_echo_framework():
    """Register the fixture as a plugin, the same way any third-party adapter is."""

    source = f"from {__name__} import _EchoFramework as Adapter\n"
    with _installed_plugins({"echo": ("echo_plugin", _ECHO_METADATA, source)}):
        yield get_framework("echo")


class NewFrameworkExtensibilityTests(unittest.TestCase):
    def test_new_framework_plugs_into_shared_code_without_edits(self):
        with _registered_echo_framework() as adapter:
            self.assertIsInstance(adapter, _EchoFramework)
            self.assertIn("echo", framework_names())

            connector = LiteLLMModel("echo/model")
            self.assertEqual(build_for_framework(connector, "echo"), ("echo-model", connector))

            request = TokenRequest(
                framework="echo",
                model="echo/model",
                messages=(
                    {"speaker": "system", "text": "rules"},
                    {"speaker": "person", "text": "first"},
                    {"speaker": "tool", "text": "a long tool result"},
                    {"speaker": "person", "text": "second"},
                ),
            )
            reduced = reduce_request(
                request, TokenPolicy(keep_recent_turns=1, max_tool_result_chars=4)
            )
            self.assertEqual(
                [message["text"] for message in reduced.messages], ["rules", "second"]
            )

            application = CompiledApplication(
                name="echo_agent", framework="echo", mode="managed", target=object()
            )
            runtime = _runtime_driver(application, sessions=RuntimeSessions())
            request = InvocationRequest(
                input="hello",
                user_id="alice",
                session_id="session",
                invocation_id="invocation",
                metadata={},
                state_delta={},
            )

            async def exercise():
                result = await runtime.invoke(request)
                await runtime.close()
                return result

            result = asyncio.run(exercise())
            self.assertEqual(result.text, "hello")
            self.assertEqual(result.metadata["model_adapter"], "echo-model")

    def test_plugin_metadata_comes_from_its_package(self):
        with _registered_echo_framework() as adapter:
            self.assertEqual(adapter.metadata.distribution, "echo-framework")
            self.assertEqual(adapter.metadata.install_extra, "")
            self.assertEqual(framework_names()[: len(registry.default_adapter_names())], registry.default_adapter_names())
            self.assertNotIn("echo", registry.default_adapter_names())

    def test_unusable_plugins_are_reported_without_breaking_other_frameworks(self):
        echo = f"from {__name__} import _EchoFramework as Adapter\n"
        default = registry.default_adapter_names()[0]
        plugins = {
            "renamed": ("renamed_plugin", {**_ECHO_METADATA, "name": "other"}, echo),
            default: ("shadow_plugin", {**_ECHO_METADATA, "name": default}, echo),
            "future": ("future_plugin", {**_ECHO_METADATA, "name": "future", "capabilities": ["time-travel"]}, echo),
            "notadapter": ("object_plugin", {**_ECHO_METADATA, "name": "notadapter"}, "Adapter = object\n"),
        }
        with self.assertLogs(registry.__name__, level="WARNING"), _installed_plugins(plugins):
            self.assertNotIn("renamed", framework_names())
            self.assertNotIn("future", framework_names())
            self.assertEqual(type(get_framework(default)).__module__.split(".")[:2], ["harnest", "frameworks"])
            with self.assertRaisesRegex(UnknownFrameworkError, "declares framework 'other'"):
                registry.require_framework("renamed")
            with self.assertRaisesRegex(UnknownFrameworkError, "unknown capability"):
                get_framework("future")
            with self.assertRaisesRegex(UnknownFrameworkError, "not a FrameworkAdapter subclass"):
                get_framework("notadapter")

    def test_plugin_initializer_failure_is_isolated_during_discovery(self):
        """A crashing package must leave defaults and later plugins usable."""
        defaults = registry.default_adapter_names()
        echo = f"from {__name__} import _EchoFramework as Adapter\n"
        plugins = {
            "broken": ("broken_plugin", {**_ECHO_METADATA, "name": "broken"}, echo),
            "echo": ("echo_plugin", _ECHO_METADATA, echo),
        }
        with _installed_plugins(plugins) as root:
            # Reading package resources executes __init__.py before adapter.py loads.
            (root / "broken_plugin" / "__init__.py").write_text('raise RuntimeError("plugin startup failed")\n')
            with self.assertLogs(registry.__name__, level="WARNING") as logs:
                self.assertEqual(framework_names(), (*defaults, "echo"))
            self.assertIsInstance(get_framework(defaults[0]), FrameworkAdapter)
            self.assertIsInstance(get_framework("echo"), _EchoFramework)
            with self.assertRaisesRegex(UnknownFrameworkError, "broken.*plugin startup failed") as failure:
                get_framework("broken")
            self.assertEqual([record.getMessage() for record in logs.records], [str(failure.exception)])

    def test_runtime_checks_skip_broken_adapters_but_explicit_selection_still_fails(self):
        """Lazy import and contract failures must not disable later adapters."""
        from harnest.agent.approval import _bound_arguments
        from harnest.durable import is_framework_suspension
        from harnest.sandbox_runtime import validate_backend

        plugins = {
            "broken": ("broken_plugin", {**_ECHO_METADATA, "name": "broken"}, 'raise RuntimeError("import failed")\n'),
            "partial": ("partial_plugin", {**_ECHO_METADATA, "name": "partial"}, _ABSTRACT_ADAPTER),
            "echo": ("echo_plugin", _ECHO_METADATA, f"from {__name__} import _EchoFramework as Adapter\n"),
        }
        with _installed_plugins(plugins):
            echo = get_framework("echo")
            context, executor = object(), object()
            pause = RuntimeError("pause")
            with (
                patch.object(echo, "is_suspension", side_effect=lambda error: error is pause),
                patch.object(echo, "is_injected_tool_context", side_effect=lambda value: value is context),
                patch.object(echo, "is_framework_code_executor", side_effect=lambda value: value is executor),
                self.assertLogs(registry.__name__, level="WARNING") as logs,
            ):
                self.assertTrue(is_framework_suspension(pause))
                self.assertFalse(is_framework_suspension(ValueError()))
                self.assertEqual(_bound_arguments({"ctx": context, "amount": 10}), {"amount": 10})
                self.assertIs(validate_backend(executor), executor)
                with self.assertRaisesRegex(TypeError, "sandbox provider must return"):
                    validate_backend(object())

            # Repeated checks across all three callers should warn once per failed adapter.
            self.assertEqual(len(logs.records), 2)
            self.assertRegex(logs.output[0], "broken.*import failed")
            self.assertRegex(logs.output[1], "partial.*required hooks")
            with self.assertRaisesRegex(RuntimeError, "import failed"):
                get_framework("broken")
            with self.assertRaisesRegex(UnknownFrameworkError, "required hooks"):
                get_framework("partial")

    def test_runtime_checks_propagate_builtin_load_and_plugin_hook_errors(self):
        """Only third-party load failures are optional during a runtime check."""
        from harnest.durable import is_framework_suspension

        # Start with fresh registrations so an earlier check cannot mask a failed load.
        with _installed_plugins({}), patch.object(registry, "get_framework", side_effect=RuntimeError("bad default")):
            with self.assertRaisesRegex(RuntimeError, "bad default"):
                is_framework_suspension(ValueError())

        with _registered_echo_framework() as echo:
            with patch.object(echo, "is_suspension", side_effect=RuntimeError("hook failed")):
                with self.assertRaisesRegex(RuntimeError, "hook failed"):
                    is_framework_suspension(ValueError())

    def test_incomplete_adapters_are_rejected_when_they_load(self):
        """A plugin missing hooks fails at load, naming the adapter and the hooks."""
        echo = f"from {__name__} import _EchoFramework as Adapter\n"
        plugins = {
            "partial": ("partial_plugin", {**_ECHO_METADATA, "name": "partial"}, _ABSTRACT_ADAPTER),
            "grapher": ("grapher_plugin", {**_ECHO_METADATA, "name": "grapher", "capabilities": ["graphs"]}, echo),
        }
        with _installed_plugins(plugins):
            with self.assertRaisesRegex(UnknownFrameworkError, r"partial_plugin.adapter:Adapter .*required hooks: .*lower_agent"):
                get_framework("partial")
            with self.assertRaisesRegex(UnknownFrameworkError, "declares 'graphs' without overriding: lower_graph"):
                get_framework("grapher")
            self.assertIn("partial", framework_names())

    def test_contract_helper_reports_every_problem_to_plugin_authors(self):
        echo = f"from {__name__} import _EchoFramework as Adapter\n"
        plugins = {
            "echo": ("echo_plugin", _ECHO_METADATA, echo),
            "partial": ("partial_plugin", {**_ECHO_METADATA, "name": "partial", "capabilities": ["evals"]}, _ABSTRACT_ADAPTER),
            "heavy": ("heavy_plugin", {**_ECHO_METADATA, "name": "heavy", "doctor_modules": [{"module": "wave", "distribution": "wave"}]},
                      "import wave\n" + echo),
            "broken": ("broken_plugin", {"name": "broken"}, echo),
            "self": ("self_plugin", {**_ECHO_METADATA, "name": "self", "doctor_modules": [{"module": "self_plugin", "distribution": "self-plugin"}]}, echo),
        }
        with self.assertLogs(registry.__name__, level="WARNING"), _installed_plugins(plugins):
            self.assertEqual(assert_framework_adapter("echo_plugin.adapter:Adapter").name, "echo")
            # Listing the adapter's own package as a doctor module is not an SDK import.
            self.assertEqual(assert_framework_adapter("self_plugin.adapter:Adapter").name, "self")
            with self.assertRaisesRegex(AssertionError, r"required hooks: .*declares 'evals' without overriding: evaluator"):
                assert_framework_adapter("partial")
            # A class is checked against the framework.json beside its own module.
            partial_class = importlib.import_module("partial_plugin.adapter").Adapter
            with self.assertRaisesRegex(AssertionError, "partial_plugin.adapter:Adapter .*required hooks"):
                assert_framework_adapter(partial_class)
            with self.assertRaisesRegex(AssertionError, r"imports SDK modules \['wave'\]"):
                assert_framework_adapter("heavy_plugin.adapter:Adapter")
            with self.assertRaisesRegex(AssertionError, "missing"):
                assert_framework_adapter("broken_plugin.adapter:Adapter")
            with self.assertRaisesRegex(AssertionError, "not a registered framework"):
                assert_framework_adapter("missing")

    def test_optional_hooks_fail_with_a_named_feature(self):
        with _registered_echo_framework() as adapter:
            with self.assertRaisesRegex(UnsupportedFrameworkFeature, "Echo does not support managed graphs"):
                adapter.lower_graph(object(), framework_extensions=(), checkpointer=None)
            with self.assertRaisesRegex(UnsupportedFrameworkFeature, "built-in evaluations"):
                adapter.run_builtin_evals(
                    artifact=None,
                    application=None,
                    suite=None,
                    trajectory="none",
                    print_results=False,
                    result_output=None,
                )
            with self.assertRaisesRegex(
                UnsupportedFrameworkFeature, "Echo does not support live model replacement"
            ):
                adapter.replace_model(object(), object())


_SRC = _ROOT / "src" / "harnest"
_SDK_ROOTS = ("google.adk", "google.genai", "langgraph", "langchain")

# The only shared modules allowed to import a framework SDK. Framework adapters
# (frameworks/<name>/) and evaluation engines (evaluators/<name>/) own their
# SDKs; anything else belongs in one of them.
_SDK_IMPORT_DEBT = {
    "eval_metrics.py": "@metric adapts scorers to the ADK engine's custom-metric contract",
}

# Shared modules that may import an evaluation engine directly. Everything else
# reaches the engine through FrameworkAdapter.evaluator().
_ENGINE_IMPORT_EXCEPTIONS = {
    "_evaluation.py": "keeps the public eval_config/eval_dependencies/supported_metric_names helpers",
}


def _engine_names():
    """Name every evaluation engine package under harnest/evaluators/."""

    return {path.name for path in (_SRC / "evaluators").iterdir() if (path / "__init__.py").is_file()}


def _crosses_ownership(relative, module):
    """Report a shared import of a framework adapter or, outside the allowed exceptions, an engine."""

    parts = module.split(".")
    if parts[:2] == ["harnest", "frameworks"] and len(parts) > 2:
        return parts[2] in framework_names()
    if parts[:2] == ["harnest", "evaluators"] and len(parts) > 2:
        return parts[2] in _engine_names() and relative not in _ENGINE_IMPORT_EXCEPTIONS
    return False


def _is_engine_module(relative):
    """Recognize code inside one evaluation engine package (evaluators/<name>/...)."""

    parts = relative.removeprefix("src/harnest/").split("/")
    return len(parts) > 2 and parts[0] == "evaluators"


def _python_framework_literals(names):
    """Count string constants naming a framework in shared Python and Studio code."""

    found = {}
    for path in sorted((_ROOT / "src/harnest").rglob("*.py")) + sorted((_ROOT / "studio/src").rglob("*.py")):
        relative = path.relative_to(_ROOT).as_posix()
        if relative.startswith("src/harnest/frameworks/") or _is_engine_module(relative):
            continue
        tree = ast.parse(path.read_text(encoding="utf-8"))
        count = sum(isinstance(node, ast.Constant) and node.value in names for node in ast.walk(tree))
        if count:
            found[relative] = count
    return found


def _go_framework_literals(names):
    """Count quoted framework names in Go code outside internal/frameworks and tests."""

    literal = re.compile(r'"(?:%s)"' % "|".join(map(re.escape, sorted(names))))
    found = {}
    for root in ("cmd", "engine", "internal"):
        for path in sorted((_ROOT / root).rglob("*.go")):
            relative = path.relative_to(_ROOT).as_posix()
            if relative.endswith("_test.go") or relative.startswith("internal/frameworks/"):
                continue
            count = len(literal.findall(path.read_text(encoding="utf-8")))
            if count:
                found[relative] = count
    return found


def _shared_modules():
    """Yield every Harnest module outside the framework adapter packages."""

    for path in sorted(_SRC.rglob("*.py")):
        relative = path.relative_to(_SRC).as_posix()
        if not relative.startswith(("frameworks/", "_playground/", "_studio/")) and not _is_engine_module(relative):
            yield relative, ast.parse(path.read_text())


def _imported_modules(relative, tree):
    """Resolve absolute module names for every import in one shared module."""

    package = ["harnest", *relative.split("/")[:-1]]
    for node in ast.walk(tree):
        if isinstance(node, ast.Import):
            yield from (alias.name for alias in node.names)
        elif isinstance(node, ast.ImportFrom):
            if node.level:
                base = package[: len(package) - node.level + 1]
                module = ".".join(base + ([node.module] if node.module else []))
            else:
                module = node.module or ""
            yield module
            yield from (f"{module}.{alias.name}" for alias in node.names)


class OwnershipBoundaryTests(unittest.TestCase):
    def test_shared_imports_respect_adapter_ownership(self):
        """Check adapter internals and SDK debt in one shared-source inventory."""
        violations = []
        sdk_importers = set()
        for relative, tree in _shared_modules():
            for module in _imported_modules(relative, tree):
                if _crosses_ownership(relative, module):
                    violations.append(f"{relative}: {module}")
                if module.startswith(_SDK_ROOTS):
                    sdk_importers.add(relative)
        self.assertEqual(violations, [], "go through get_framework(...) and adapter.evaluator() instead")
        self.assertEqual(sdk_importers, set(_SDK_IMPORT_DEBT), "update SDK debt when imports change")


class FrameworkSelectionTests(unittest.IsolatedAsyncioTestCase):
    """Authoring follows compiler selection without shared mutable defaults."""

    def test_nested_selection_restores_after_failure_and_revokes_copied_context(self):
        with framework_scope("adk"):
            with self.assertRaisesRegex(ValueError, "compile failed"):
                with framework_scope("langgraph"):
                    self.assertEqual(current_framework().name, "langgraph")
                    raise ValueError("compile failed")
            self.assertEqual(current_framework().name, "adk")
            copied = copy_context()
        with self.assertRaisesRegex(RuntimeError, "requires Harnest compilation"):
            copied.run(current_framework)
        with self.assertRaisesRegex(RuntimeError, "requires Harnest compilation"):
            LiteLLMModel("openai/test").build()

    async def test_concurrent_selections_are_task_local(self):
        ready = asyncio.Event()

        async def selected(name):
            with framework_scope(name):
                if name == "langgraph":
                    ready.set()
                await ready.wait()
                await asyncio.sleep(0)
                return current_framework().name

        self.assertEqual(
            await asyncio.gather(selected("adk"), selected("langgraph")),
            ["adk", "langgraph"],
        )

    def test_compiler_selects_models_before_importing_author_code(self):
        source = '''from harnest.agent import Agent
from harnest.model import LiteLLMModel, resolve_model
root_agent = Agent(name="root", instruction="Respond briefly.",
                   model=resolve_model(LiteLLMModel("openai/test")))
'''
        for framework in ("adk", "langgraph"):
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                (root / "agent.py").write_text(source)
                (root / "instructions.md").write_text("Respond briefly.")
                (root / "lifecycle").mkdir()
                (root / "lifecycle" / "storage.py").write_text(
                    "from harnest import lifecycle\nfrom harnest.store import MemoryStore\n"
                    "store = MemoryStore()\n"
                    "@lifecycle.storage.sessions\ndef sessions(): return store\n"
                    "@lifecycle.storage.durability\ndef checkpoints(): return store\n"
                )
                try:
                    application = compile_application(
                        root, entrypoint="agent:root_agent", framework=framework
                    )
                    self.assertEqual(application.framework, framework)
                    self.assertIsNotNone(application.target)
                finally:
                    release_authored_library(root)
            with self.assertRaisesRegex(RuntimeError, "requires Harnest compilation"):
                current_framework()

    def test_compiler_failure_does_not_leave_a_framework_selected(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "agent.py").write_text('raise RuntimeError("authored failure")')
            with self.assertRaises(Exception):
                compile_application(root, entrypoint="agent:root_agent", framework="langgraph")
        with self.assertRaisesRegex(RuntimeError, "requires Harnest compilation"):
            current_framework()



class GenerationConfigWarningTests(unittest.TestCase):
    """generate_content_config is ADK-only; other frameworks warn and ignore it."""

    @staticmethod
    def _warnings(root, framework):
        from harnest.bundle import _warn_unused_generation_config

        with warnings.catch_warnings(record=True) as caught:
            warnings.simplefilter("always")
            _warn_unused_generation_config(root, framework)
        return [str(item.message) for item in caught]

    @staticmethod
    def _graph():
        from harnest.agent import Agent
        from harnest.graph import START, Edge, Graph

        return Graph(
            name="flow",
            nodes={
                "draft": Agent(
                    name="drafter",
                    model="openai:test",
                    instruction="Draft.",
                    generate_content_config={"temperature": 0.2},
                ),
                "check": Agent(name="checker", model="openai:test", instruction="Check."),
            },
            edges=(Edge(START, "draft"), Edge("draft", "check")),
        )

    def test_frameworks_without_the_capability_warn_with_agent_names(self):
        from harnest.agent import Agent
        from harnest.graph import Edge

        graph = self._graph()
        # Direct and wrapped references to the same target produce one warning entry.
        graph = replace(
            graph, nodes={**graph.nodes, "alias": Agent.advanced(graph.nodes["draft"])},
            edges=(*graph.edges, Edge("check", "alias")),
        )
        self.assertEqual(
            self._warnings(graph, "langgraph"),
            ["LangGraph does not use generate_content_config; ignoring it on 'drafter'"],
        )
        with _registered_echo_framework():
            self.assertEqual(
                self._warnings(graph, "echo"),
                ["Echo does not use generate_content_config; ignoring it on 'drafter'"],
            )

    def test_adk_uses_the_config_so_nothing_is_reported(self):
        self.assertTrue(get_framework("adk").supports(Capability.GENERATE_CONTENT_CONFIG))
        self.assertEqual(self._warnings(self._graph(), "adk"), [])

    @unittest.skipUnless(importlib.util.find_spec("langchain"), "langchain is not installed")
    def test_artifact_warns_but_runtime_compilation_is_quiet(self):
        from harnest.bundle import compile_artifact

        with tempfile.TemporaryDirectory() as directory:
            source = Path(directory) / "source"
            source.mkdir()
            (source / "instructions.md").write_text("Write.")
            (source / "agent.py").write_text(
                'from harnest.agent import Agent\n'
                'from langchain_core.language_models.fake_chat_models import GenericFakeChatModel\n'
                'from langchain_core.messages import AIMessage\n'
                'root_agent = Agent(name="writer", instruction="Write.",\n'
                '    model=GenericFakeChatModel(messages=iter([AIMessage(content="hi")])),\n'
                '    generate_content_config={"temperature": 0.2})\n'
            )
            (source / "lifecycle").mkdir()
            (source / "lifecycle" / "storage.py").write_text(
                "from harnest import lifecycle\nfrom harnest.store import MemoryStore\n"
                "store = MemoryStore()\n"
                "@lifecycle.storage.sessions\ndef sessions(): return store\n"
                "@lifecycle.storage.durability\ndef checkpoints(): return store\n"
            )
            artifact = Path(directory) / "compiled"
            try:
                with self.assertWarnsRegex(UserWarning, "ignoring it on 'writer'"):
                    manifest = compile_artifact(source, artifact, framework="langgraph")
                self.assertEqual(manifest["framework"]["name"], "langgraph")
                with warnings.catch_warnings(record=True) as caught:
                    warnings.simplefilter("always")
                    application = compile_application(
                        artifact / "source", entrypoint="agent:root_agent", framework="langgraph"
                    )
                self.assertIsNotNone(application.target)
                self.assertFalse(any("generate_content_config" in str(w.message) for w in caught))
                # Promoting warnings to errors must still release compiler-owned extensions.
                with warnings.catch_warnings(), patch("harnest.bundle._release_compiled_extensions") as release:
                    warnings.filterwarnings("error", message=".*does not use generate_content_config")
                    with self.assertRaisesRegex(UserWarning, "generate_content_config"):
                        compile_artifact(source, artifact, framework="langgraph")
                release.assert_called_once()
            finally:
                release_authored_library(source)
                release_authored_library(artifact / "source")


class HostSessionTests(unittest.TestCase):
    def test_adk_accepts_a_portable_host_session_store(self):
        application = CompiledApplication(
            name="root", framework="adk", mode="managed", target=object()
        )
        store, service = object(), object()
        with patch(
            "harnest.frameworks.adk.sessions.create_adk_session_service", return_value=service
        ) as bridge:
            sessions = get_framework("adk").host_sessions(
                "artifact", application, framework_storage=None, store=store
            )
        bridge.assert_called_once_with(store)
        self.assertIs(sessions.framework_service, service)

    def test_portable_and_native_host_storage_cannot_be_combined(self):
        application = CompiledApplication(
            name="root", framework="adk", mode="managed", target=object()
        )
        with self.assertRaisesRegex(FrameworkConventionError, "cannot be combined"):
            get_framework("adk").host_sessions(
                "artifact", application, framework_storage=object(), store=object()
            )

    def test_frameworks_without_native_sessions_reject_framework_storage(self):
        application = CompiledApplication(
            name="root", framework="langgraph", mode="managed", target=object()
        )
        with self.assertRaisesRegex(
            FrameworkConventionError, "framework_session_storage cannot be used with a LangGraph agent"
        ):
            get_framework("langgraph").host_sessions(
                "artifact", application, framework_storage=object(), store=None
            )


if __name__ == "__main__":
    unittest.main()

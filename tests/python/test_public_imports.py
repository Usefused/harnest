"""Keep every public contract inside its owning Harnest domain."""

import importlib
import inspect
import json
from pathlib import Path
import pickle
import re
import subprocess
import sys
import tempfile
import unittest

from _test_sources import authored_files
from _typing_probes import public_api_probes


CONTRACTS = {
    "agent": {
        "agent_principal": [
            "AgentRuntimePermissionError",
            "AgentRuntimePrincipal",
        ],
        "_agent_tool": ["tool"],
        "client_input": ["client_input"],
        "client_tool": [
            "client_tool",
            "client_tool_execution",
            "ClientToolError",
            "ClientToolExecution",
            "InMemoryClientToolStore",
            "PendingClientTool",
            "current_transient_media",
        ],
        "tool_lifecycle": [
            "ToolCallRequest",
            "ToolLifecycleContext",
            "ToolLifecycleError",
        ],
    },
    "auth": {
        "runtime_auth": [
            "AuthPrincipal",
            "AuthenticationError",
            "Authenticator",
            "active_principal",
            "principal_for",
        ]
    },
    "http": {
        "http_routes": ["AgentInvoker", "AgentResponse", "HTTPRouteError"],
        "http_lifecycle": ["HTTPCallRequest", "HTTPLifecycleContext", "HTTPLifecycleError", "HTTPResponseHead"],
    },
    "server": {
        "server_config": [
            "ServerConfig",
            "ServerConfigError",
            "ServerLimits",
            "TLSServerConfig",
            "load_server_config",
        ]
    },
    "mcp": {"mcp_context": ["MCPContext", "MCPToolCallRequest", "MCPToolCallError", "ManagedMCPClient"]},
    "model": {"model_lifecycle": ["LiteLLMContext"], "model_hooks": ["ModelLifecycleError"]},
    "lifecycle": {"lifecycle_coverage": ["LifecycleCoverage", "CoverageLevel", "lifecycle_coverage"]},
    "context": {
        "context_session": ["SessionContext", "SessionDataError"],
        "context_storage": ["StorageContext"],
        "_context_agent": ["AgentResponse", "AgentInvocationTimeout", "LocalAgentRuntime"],
        "context_assets": ["ScopedAssets"],
    },
    "runtime": {
        "runtime_contract": [
            "AgentInfo",
            "InvocationRequest",
            "InvocationResult",
            "NoCustomerFacingOutputError",
            "ResponseRequest",
            "RuntimeDriver",
            "RuntimeEvent",
            "SessionConflictError",
            "SessionMessage",
            "SessionRecord",
        ]
    },
    "sandbox": {
        "sandbox_runtime": [
            "SandboxExecutionError",
            "SandboxInputFilesUnsupportedError",
        ],
    },
    "assets": {"asset_policy": ["Stored"]},
    "store": {"storage_registry": ["CustomStorage", "StorageRegistry"]},
    "cron": {
        "_cron_storage": ["CronRecord", "CronStoreConflictError"],
        "cron_storage": ["CronRecord", "CronStoreConflictError"],
    },
    "testing": {"runtime": ["AppRuntime"]},
}


PUBLIC_API_SNAPSHOT = Path(__file__).resolve().parents[1] / "fixtures/public-api.json"


def _check_consumer_types(filename: str) -> dict:
    """Type-check consumer code without executing invocation-bound expressions."""
    root = Path(__file__).resolve().parents[2]
    fixture = root / "tests/typing" / filename
    result = subprocess.run(
        [sys.executable, "-m", "pyright", "--project", str(root / "tests/typing/pyrightconfig.json"),
         "--pythonpath", sys.executable, "--outputjson", str(fixture)],
        cwd=root, capture_output=True, text=True, timeout=60,
    )
    if result.returncode not in {0, 1}:
        raise AssertionError(f"Pyright failed to run: {result.stderr or result.stdout}")
    return json.loads(result.stdout)


def _public_api_snapshot() -> dict[str, list[str]]:
    """Load the reviewed API surface without importing implementation paths."""

    return json.loads(PUBLIC_API_SNAPSHOT.read_text(encoding="utf-8"))


def _defined_public_callables(value: type) -> list[tuple[str, object]]:
    """Return methods and properties authored directly on a public class."""

    callables: list[tuple[str, object]] = []
    for name, descriptor in value.__dict__.items():
        if name.startswith("_"):
            continue
        if isinstance(descriptor, (staticmethod, classmethod)):
            function = descriptor.__func__
        elif isinstance(descriptor, property):
            function = descriptor.fget
        else:
            function = descriptor if inspect.isfunction(descriptor) else None
        if function is not None:
            callables.append((name, function))
    return callables


def _annotation_gaps(function: object) -> list[str]:
    """List parameters and returns that provide no IDE-visible annotation."""

    signature = inspect.signature(function)
    missing = [
        parameter.name
        for parameter in signature.parameters.values()
        if parameter.name not in {"self", "cls"}
        and parameter.annotation is inspect.Signature.empty
    ]
    if signature.return_annotation is inspect.Signature.empty:
        missing.append("return")
    return missing


def _has_authored_class_docstring(value: type) -> bool:
    """Distinguish authored hover help from a dataclass-generated signature."""

    documentation = (value.__doc__ or "").strip()
    return bool(documentation) and not documentation.startswith(f"{value.__name__}(")


def _public_harnest_objects() -> list[tuple[str, object]]:
    """Load each distinct Harnest-owned object in the reviewed public API."""

    values: list[tuple[str, object]] = []
    seen: set[int] = set()
    for module_name, exports in _public_api_snapshot().items():
        module = importlib.import_module(module_name)
        for export in exports:
            value = getattr(module, export)
            owner = getattr(value, "__module__", "")
            if id(value) in seen or not owner.startswith("harnest"):
                continue
            seen.add(id(value))
            values.append((owner, value))
    return values


def _callable_ide_gaps(
    qualified: str, function: object
) -> tuple[list[str], list[str]]:
    """Return documentation and annotation defects for one public callable."""

    missing_docs = (
        [] if (getattr(function, "__doc__", None) or "").strip() else [qualified]
    )
    gaps = _annotation_gaps(function)
    missing_annotations = [] if not gaps else [f"{qualified}: {', '.join(gaps)}"]
    return missing_docs, missing_annotations


def _initializer_annotation_gaps(owner: str, value: type) -> list[str]:
    """Check an authored or generated constructor while skipping protocol shims."""

    initializer = value.__dict__.get("__init__")
    if not inspect.isfunction(initializer) or initializer.__module__ != owner:
        return []
    gaps = _annotation_gaps(initializer)
    if not gaps:
        return []
    return [f"{owner}.{value.__qualname__}.__init__: {', '.join(gaps)}"]


def _class_ide_gaps(owner: str, value: type) -> tuple[list[str], list[str]]:
    """Return hover and signature defects for a public class surface."""

    missing_docs = (
        []
        if _has_authored_class_docstring(value)
        else [f"{owner}.{value.__qualname__}"]
    )
    missing_annotations = _initializer_annotation_gaps(owner, value)
    for name, function in _defined_public_callables(value):
        callable_docs, callable_annotations = _callable_ide_gaps(
            f"{owner}.{value.__qualname__}.{name}", function
        )
        missing_docs.extend(callable_docs)
        missing_annotations.extend(callable_annotations)
    return missing_docs, missing_annotations


def _object_ide_gaps(owner: str, value: object) -> tuple[list[str], list[str]]:
    """Dispatch public functions and classes to their IDE contract checks."""

    if inspect.isfunction(value):
        return _callable_ide_gaps(f"{owner}.{value.__qualname__}", value)
    if inspect.isclass(value):
        return _class_ide_gaps(owner, value)
    return [], []


class PublicImportTests(unittest.TestCase):
    def test_context_agent_implementation_has_no_public_module_path(self):
        """Public context access must not recreate the removed helper namespace."""
        import harnest
        from harnest import context
        from harnest._context_agent import AgentSession

        self.assertIs(context.AgentSession, AgentSession)
        self.assertIsNotNone(context.agent)
        self.assertNotIn("context_agent", harnest.__all__)
        self.assertNotIn("context_agent", dir(harnest))
        self.assertFalse(hasattr(harnest, "context_agent"))
        with self.assertRaises(ModuleNotFoundError):
            importlib.import_module("harnest.context_agent")

    def test_public_namespaces_preserve_consumer_types(self):
        """Use Pylance's checker to reject public access chains that degrade to Any."""
        result = _check_consumer_types("public_api.py")
        self.assertEqual(result["summary"]["errorCount"], 0, result["generalDiagnostics"])

    def test_every_public_class_and_method_resolves_statically(self):
        """Catch unknown exported types, including inherited and protocol members."""
        source = public_api_probes(_public_api_snapshot())
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "public_surface.py"
            path.write_text(source, encoding="utf-8")
            result = _check_consumer_types(str(path))
        diagnostics = result["generalDiagnostics"]
        self.assertEqual(result["summary"]["errorCount"], 0, diagnostics)
        reveals = [item for item in diagnostics if item["severity"] == "information"]
        self.assertEqual(len(reveals), source.count("reveal_type("))
        self.assertGreater(len(reveals), 2000)
        self.assertEqual([item["message"] for item in reveals if "Unknown" in item["message"]], [])
        lines = source.splitlines()
        erased = [item["message"] for item in reveals
                  if lines[item["range"]["start"]["line"]].endswith("# callable-contract")
                  and item["message"].endswith('is "Any"')]
        self.assertEqual(erased, [])

    def test_signature_audit_covers_private_nested_and_async_methods(self):
        """The package gate must catch omissions beyond the exported namespace."""
        from scripts.check_python_typing import audit, package_exclusions

        source = "class _Private:\n    async def method(self, x, /, *args, y, **kwargs):\n        def nested(z):\n            return z\n"
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory)
            (path / "sample.py").write_text(source, encoding="utf-8")
            (path / "retired").mkdir()
            (path / "retired/prototype.py").write_text("def obsolete(x): return x\n", encoding="utf-8")
            (path / "pyproject.toml").write_text(
                '[tool.hatch.build.targets.wheel]\nexclude = ["./retired/**"]\n', encoding="utf-8")
            classes, functions, gaps = audit(path, exclude=package_exclusions(path, path))
        self.assertEqual((classes, functions), (1, 2))
        self.assertEqual(len(gaps), 2)
        self.assertIn("method: x, y, args, kwargs, return", gaps[0])
        self.assertIn("nested: z, return", gaps[1])

    def test_decorators_preserve_authored_argument_validation(self):
        """Task and lifecycle wrappers must not erase their original signatures."""
        result = _check_consumer_types("invalid_decorators.py")
        errors = [item for item in result["generalDiagnostics"] if item["severity"] == "error"]
        self.assertEqual([item["rule"] for item in errors], [
            "reportArgumentType", "reportArgumentType", "reportCallIssue",
            "reportArgumentType", "reportArgumentType", "reportArgumentType", "reportArgumentType",
            "reportArgumentType", "reportArgumentType", "reportArgumentType",
        ], errors)

    def test_public_context_types_reject_invalid_calls(self):
        """Concrete types must detect bad arguments and misspelled members."""
        result = _check_consumer_types("invalid_api.py")
        errors = [item for item in result["generalDiagnostics"] if item["severity"] == "error"]
        self.assertEqual(
            [item["rule"] for item in errors],
            ["reportArgumentType", "reportAttributeAccessIssue", "reportAttributeAccessIssue",
             "reportArgumentType", "reportArgumentType", "reportArgumentType", "reportArgumentType"],
            errors,
        )

    def test_studio_embedding_types_accept_supported_calls_and_reject_bad_arguments(self):
        """Check company launchers and direct Studio imports as an IDE consumer sees them."""
        valid = _check_consumer_types("studio_api.py")
        self.assertEqual(valid["summary"]["errorCount"], 0, valid["generalDiagnostics"])
        invalid = _check_consumer_types("invalid_studio_api.py")
        errors = [item for item in invalid["generalDiagnostics"] if item["severity"] == "error"]
        self.assertEqual([item["rule"] for item in errors], ["reportArgumentType"] * 11, errors)
        # Each invalid call has its own diagnostic; extra errors cannot mask a missed case.
        self.assertEqual([item["range"]["start"]["line"] for item in errors], list(range(9, 20)))

    def test_cron_storage_legacy_pickles_and_helper_keep_working(self):
        """Existing serialized records and helper imports survive the private move."""

        from harnest import _cron_storage, cron, cron_storage

        record = cron.CronRecord(
            schedule_id="cron_test", application_id="agent", user_id="user",
            key="daily", expression="0 9 * * *", task_name="report",
            arguments={}, next_run_at=100.0,
        )
        current = pickle.dumps(record, protocol=0)
        legacy = current.replace(b"harnest._cron_storage\n", b"harnest.cron_storage\n")
        self.assertNotEqual(current, legacy)
        self.assertEqual(pickle.loads(legacy), record)
        self.assertIs(cron_storage.cron_fingerprint, _cron_storage.cron_fingerprint)
        self.assertEqual(cron_storage.__all__, _cron_storage.__all__)

    def test_task_storage_implementation_has_no_public_module_path(self):
        """Provider contracts stay public while their source module is private."""

        import harnest
        from harnest import _task_storage, task

        self.assertIs(task.TaskRecord, _task_storage.TaskRecord)
        self.assertFalse(hasattr(task, "TaskStore"))
        self.assertIs(task.TaskStoreConflictError, _task_storage.TaskStoreConflictError)
        self.assertNotIn("task_storage", harnest.__all__)
        self.assertFalse(hasattr(harnest, "task_storage"))
        with self.assertRaises(ModuleNotFoundError):
            importlib.import_module("harnest.task_storage")

    def test_cron_storage_import_orders_do_not_create_cycles(self):
        """Task providers load private contracts without depending on the legacy shim."""

        code = '''
import importlib
import sys
importlib.import_module(sys.argv[1])
from harnest.durability import LeasedDurabilityStore
from harnest.task import MemoryTaskStore
assert isinstance(MemoryTaskStore(), LeasedDurabilityStore)
assert ('harnest.cron_storage' in sys.modules) == (sys.argv[1] == 'harnest.cron_storage')
'''
        for first in ("harnest.task", "harnest.cron", "harnest.cron_storage"):
            with self.subTest(first=first):
                result = subprocess.run(
                    [sys.executable, "-c", code, first],
                    capture_output=True, text=True, timeout=30,
                )
                self.assertEqual(result.returncode, 0, result.stderr)

    def test_public_exports_match_reviewed_snapshot(self):
        """Require every public export addition, removal, or rename to be reviewed."""

        for module_name, expected in _public_api_snapshot().items():
            module = importlib.import_module(module_name)
            exported = getattr(module, "__all__", None)
            with self.subTest(module=module_name):
                self.assertIsInstance(exported, list)
                self.assertEqual(len(exported), len(set(exported)), "duplicate export")
                self.assertTrue(all(isinstance(name, str) for name in exported))
                self.assertTrue(all(not name.startswith("_") for name in exported))
                self.assertEqual(sorted(exported), expected)
                for name in exported:
                    self.assertTrue(hasattr(module, name), f"missing export {name!r}")

    def test_public_contracts_preserve_type_and_exception_identity(self):
        """Old instances, decorators, and exception handlers survive an import migration."""
        for domain, implementations in CONTRACTS.items():
            public = importlib.import_module(f"harnest.{domain}")
            for module, names in implementations.items():
                original = importlib.import_module(f"harnest.{module}")
                for name in names:
                    with self.subTest(domain=domain, symbol=name):
                        self.assertIs(getattr(public, name), getattr(original, name))

    def test_root_exports_only_feature_modules(self):
        """Prevent classes, functions, and decorators from returning to the root."""

        import harnest

        for name in harnest.__all__:
            with self.subTest(name=name):
                self.assertTrue(inspect.ismodule(getattr(harnest, name)))
        for removed in ("Agent", "MCPClient", "Stored", "approval", "tool"):
            with self.subTest(removed=removed):
                self.assertIsNone(getattr(harnest, removed, None))
        with self.assertRaises(ModuleNotFoundError):
            importlib.import_module("harnest.tool")
        with self.assertRaises(ModuleNotFoundError):
            importlib.import_module("harnest.approval")

    def test_approval_is_the_agent_owned_submodule(self):
        """Expose approvals below agents without duplicating the module identity."""

        from harnest import agent

        approval = importlib.import_module("harnest.agent.approval")
        self.assertIs(agent.approval, approval)

    def test_extensions_have_no_plugin_namespace_alias(self):
        """Reserve plugin terminology for declarative Agent Plugin packages."""

        import harnest

        self.assertFalse(hasattr(harnest, "plugins"))
        with self.assertRaises(ModuleNotFoundError):
            importlib.import_module("harnest.plugins")

    def test_public_callables_have_hover_docs_and_complete_signatures(self):
        """Keep IDE documentation and types complete across the reviewed API."""

        missing_docs: list[str] = []
        missing_annotations: list[str] = []
        for owner, value in _public_harnest_objects():
            object_docs, object_annotations = _object_ide_gaps(owner, value)
            missing_docs.extend(object_docs)
            missing_annotations.extend(object_annotations)

        self.assertEqual(missing_docs, [], "public hover documentation is incomplete")
        self.assertEqual(
            missing_annotations,
            [],
            "public callable annotations are incomplete",
        )

    def test_public_exports_import_without_optional_frameworks_or_provider_sdks(self):
        """Fresh domain and bundled-provider imports must not require optional SDKs."""
        code = '''
import importlib
import importlib.abc
import sys
class Unavailable(importlib.abc.MetaPathFinder):
    def find_spec(self, fullname, path=None, target=None):
        if fullname.startswith(('google.adk', 'langgraph', 'langchain', 'docker', 'asyncpg', 'redis')):
            raise ModuleNotFoundError(fullname)
sys.meta_path.insert(0, Unavailable())
for name in sys.argv[1:]:
    module = importlib.import_module(name)
    for symbol in getattr(module, '__all__', []):
        getattr(module, symbol)
'''
        modules = [name for name in _public_api_snapshot() if name != "harnest"]
        result = subprocess.run(
            [sys.executable, "-c", code, *modules],
            capture_output=True,
            text=True,
            timeout=30,
        )
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_context_contracts_are_discoverable_and_unknown_names_fail(self):

        module = importlib.import_module("harnest.context")
        self.assertIn("AgentSession", dir(module))
        self.assertIn("SessionContext", module.__all__)
        with self.assertRaises(AttributeError):
            getattr(module, "UnknownPublicContract")

    def test_lifecycle_coverage_uses_domain_namespace(self):
        from harnest import lifecycle
        from harnest.lifecycle import CoverageLevel

        coverage = lifecycle.coverage("langgraph", "managed")
        self.assertEqual(coverage.framework, "langgraph")
        self.assertIsInstance(coverage.application, CoverageLevel)

    def test_lifecycle_and_context_are_first_class_modules(self):
        """Keep package attributes identical to their importable domain modules."""

        import harnest

        lifecycle_module = importlib.import_module("harnest.lifecycle")
        context_module = importlib.import_module("harnest.context")
        self.assertIs(harnest.lifecycle, lifecycle_module)
        self.assertIs(harnest.context, context_module)
        self.assertIs(harnest.lifecycle.storage, lifecycle_module.storage)
        self.assertTrue(callable(harnest.context.provider))
        self.assertFalse(hasattr(lifecycle_module, "lifecycle"))
        self.assertFalse(hasattr(context_module, "context"))
        for name in (
            "session_store",
            "checkpointer",
            "asset_store",
            "before_invoke",
            "after_invoke",
            "on_event",
            "on_error",
            "before_model",
            "after_model",
            "on_model_error",
            "before_tool",
            "after_tool",
            "on_tool_error",
            "before_http",
            "after_http",
            "on_http_error",
            "before_mcp",
            "after_mcp",
            "on_mcp_error",
        ):
            self.assertFalse(hasattr(lifecycle_module, name))

    def test_authored_examples_do_not_recommend_helper_module_imports(self):
        """Keep public authoring examples on domain imports as new guides are added."""
        root = Path(__file__).resolve().parents[2]
        paths = authored_files(root / "examples", "*.py")
        paths += list((root / "cmd/harnest/authoring_skill").rglob("*.md"))
        pattern = re.compile(r"(?:from|import) harnest\.[a-z]+_[a-z_]+\b")
        for path in paths:
            with self.subTest(path=str(path.relative_to(root))):
                self.assertIsNone(pattern.search(path.read_text()))

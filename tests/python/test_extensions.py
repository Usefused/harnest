import tempfile
import unittest
from pathlib import Path

from harnest.assets import MemoryAssetStore
from harnest.extension_loader import (
    ExtensionDiscoveryError,
    ExtensionSource,
    discover_extension_sources,
    discover_extensions,
)
from harnest.output import OutputPolicy
from harnest.session import InMemorySessionStore
from harnest.telemetry import TelemetryExporterError, resolve_telemetry_exporters


class ExtensionDiscoveryTests(unittest.TestCase):
    @staticmethod
    def _write(path: Path, contents: str) -> None:
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(contents, encoding="utf-8")

    @staticmethod
    def _session_store(root: Path) -> None:
        root.mkdir(parents=True, exist_ok=True)
        (root / "sessions.py").write_text(
            "from harnest import lifecycle\n"
            "from harnest.session import InMemorySessionStore\n"
            "@lifecycle.storage.sessions\n"
            "def session_store(): return InMemorySessionStore()\n",
            encoding="utf-8",
        )
        (root / "checkpoints.py").write_text(
            "from harnest.checkpoint import MemoryStore\n"
            "from harnest import lifecycle\n"
            "@lifecycle.storage.durability\n"
            "def checkpointer(): return MemoryStore()\n",
            encoding="utf-8",
        )

    def test_discovers_arbitrary_nested_files_and_orders_shared_phases(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "extensions"
            (root / "nested").mkdir(parents=True)
            self._session_store(root)
            (root / "zeta.py").write_text(
                "from harnest import lifecycle\n"
                "def helper(): return 'ignored'\n"
                "@lifecycle.agent.before(order=10)\n"
                "def late(context, value): return value\n",
                encoding="utf-8",
            )
            (root / "nested" / "alpha.py").write_text(
                "from harnest import lifecycle\n"
                "@lifecycle.agent.before(order=10)\n"
                "def first(context, value): return value\n"
                "@lifecycle.agent.before(order=-1)\n"
                "def earliest(context, value): return value\n",
                encoding="utf-8",
            )

            result = discover_extensions(root, framework="adk")

        self.assertEqual(
            [item.function_name for item in result.listeners],
            ["earliest", "first", "late"],
        )
        self.assertEqual(result.framework_extensions, ())
        self.assertIsInstance(result.session_store, InMemorySessionStore)

    def test_discover_multiple_online_evaluations_alongside_ordinary_hooks(self):
        """Load local functions in the same pass and bind factories from later files."""
        from harnest._eval_policy import online_registration

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self._session_store(root)
            provider = """
from harnest import lifecycle
class Company:
    async def start(self): pass
    async def close(self): pass
    def resolve(self, call): return None
    def save_evaluation(self, record): pass

@lifecycle.storage.custom("archive")
@lifecycle.storage.custom("registry")
def archive(): return Company()
"""
            hook = """
from harnest import lifecycle, evals
@lifecycle.agent.before
def before(ctx, request): return ctx.next()

@evals.online(store="archive", registry="registry")
async def review(event):
    raise AssertionError("worker only")
"""
            self._write(root / "z_store.py", provider)
            self._write(root / "_ignored.py", hook)
            self.assertFalse(discover_extensions(root, framework="adk").listeners)
            self._write(root / "billing.py", hook)
            nested = root / "quality" / "tools.py"
            self._write(nested, hook.replace('evals.online(', 'evals.on_tool_call(name="tools", '))
            found = discover_extensions(root, framework="adk")
            self.assertEqual([h.phase for h in found.listeners].count("before_invoke"), 2)
            policies = [online_registration(h.callback) for h in found.listeners if h.phase == "eval_online"]
            self.assertEqual([p.name for p in policies], ["review", "tools"])
            self.assertEqual([p.scope for p in policies], ["invocation", "tool_call"])
            self.assertEqual(policies[1].source, nested.resolve())
            self.assertEqual(policies[1].project, root.resolve().parent)
            self.assertIs(policies[0].store_factory, policies[1].registry_factory)
            self.assertIsNot(policies[0].store_factory(), found.storage_registry.custom["archive"])

            self._write(nested, hook)
            with self.assertRaisesRegex(ExtensionDiscoveryError, "duplicate online evaluation.*billing.py.*tools.py"):
                discover_extensions(root, framework="adk")
            self._write(nested, "")
            self._write(root / "billing.py", "")
            self.assertFalse(discover_extensions(root, framework="adk").listeners)

    def test_failed_worker_store_start_unwinds_other_resources_once(self):
        """Reconstruct only referenced factories and release their successfully started resources."""
        import asyncio
        import io
        from unittest.mock import patch

        from harnest._eval_process import _main, _manifest

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "lifecycle"
            self._session_store(root)
            journal = root / "startup.txt"
            source = """
from pathlib import Path
from harnest import evals, lifecycle

class Store:
    def __init__(self, name): self.name = name
    def log(self, action):
        with (Path(__file__).parent.parent / "startup.txt").open("a") as journal:
            print(action, self.name, file=journal)
    async def start(self):
        self.log("start")
        if self.name == "broken":
            raise RuntimeError("startup failed")
    async def close(self): self.log("close")
    def resolve(self, call): return None
    async def save_evaluation(self, record): pass

@lifecycle.storage.custom("db")
@lifecycle.storage.custom("resolver")
def database(): return Store("shared")

@lifecycle.storage.custom("broken")
def broken(): return Store("broken")

@lifecycle.storage.custom("unrelated")
def unrelated(): return Store("unused")

@evals.online(store="db", registry="resolver")
def first(event): return None

@evals.on_tool_call(store="broken")
async def second(call): return None
"""
            self._write(root / "nested" / "policy.py", source)
            found = discover_extensions(root, framework="adk")
            self.assertFalse(journal.exists())
            manifest = _manifest([item.callback for item in found.listeners])
            with patch("sys.stdin", io.TextIOWrapper(io.BytesIO(manifest))):
                with self.assertRaisesRegex(RuntimeError, "startup failed"):
                    asyncio.run(_main())
            self.assertEqual(journal.read_text().splitlines(), ["start shared", "start broken", "close shared"])

    def test_online_store_capability_and_retired_hook_diagnostics(self):
        """Identify absent or inappropriate custom providers before any request."""
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self._session_store(root)
            policy = """
from harnest import evals, lifecycle
class Store:
    async def start(self): pass
    async def close(self): pass

@lifecycle.storage.custom("db")
def storage(): return Store()

@evals.online(store="db")
def review(event): return None
"""
            custom = policy.replace("class Store:", "class Store:\n    def save_evaluation(self, record): pass")
            metered = custom.replace(
                'store="db"',
                'store="db", max_calls_per_day=1, project=lambda e: e, '
                'metrics=[evals.Metric.from_judge(evals.Judge.llm("quality", rubric="ok"))]',
            )
            cases = (
                (policy, "save_evaluation"),
                (custom.replace("save_evaluation(self, record)", "save_evaluation(self)"), "save_evaluation"),
                (custom + "alias = review\n", "module-level"),
                (metered, "reserve_call"),
                (custom.replace('store="db"', 'store="db", registry="db"'), "EvaluationRegistry"),
                (policy.replace('store="db"', 'store="missing"'), "missing"),
                ("from harnest import lifecycle\nlifecycle.evals", "harnest upgrade"),
                ("from harnest.eval_online import Metric", "harnest upgrade"),
            )
            for text, message in cases:
                self._write(root / "billing.py", text)
                with self.subTest(message=message), self.assertRaisesRegex(ExtensionDiscoveryError, message):
                    discover_extensions(root, framework="adk")

    def test_multi_root_discovery_preserves_source_order_and_public_identity(self):
        """Use dependency-ranked roots while retaining artifact-relative diagnostics."""

        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory)
            root = workspace / "extensions"
            dependency = workspace / "plugins" / "z-base" / "extensions"
            dependent = workspace / "plugins" / "a-dependent" / "extensions"
            self._session_store(root)
            for target, function_name in (
                (root / "hooks.py", "root_hook"),
                (dependency / "hooks.py", "dependency_hook"),
                (dependent / "hooks.py", "dependent_hook"),
            ):
                self._write(
                    target,
                    "from harnest import lifecycle\n"
                    "@lifecycle.agent.before\n"
                    f"def {function_name}(context, value): return context.next(value)\n",
                )

            result = discover_extension_sources(
                (
                    ExtensionSource(root, "root/extensions"),
                    ExtensionSource(
                        dependency, "plugins/z-base/extensions"
                    ),
                    ExtensionSource(
                        dependent, "plugins/a-dependent/extensions"
                    ),
                ),
                framework="langgraph",
            )

        self.assertEqual(
            [listener.function_name for listener in result.listeners],
            ["root_hook", "dependency_hook", "dependent_hook"],
        )
        self.assertEqual(
            [listener.relative_path for listener in result.listeners],
            [
                "root/extensions/hooks.py",
                "plugins/z-base/extensions/hooks.py",
                "plugins/a-dependent/extensions/hooks.py",
            ],
        )
        self.assertTrue(
            result.listeners[1].identity.startswith(
                "plugins/z-base/extensions/hooks.py:"
            )
        )

    def test_multi_root_exclusive_authorities_are_validated_globally(self):
        """Reject root-plugin ownership conflicts before selecting one authority."""

        provider = (
            "from harnest.credentials import CredentialProvider\n"
            "from harnest import lifecycle\n"
            "class Provider(CredentialProvider):\n"
            "  async def resolve(self, request): return None\n"
            "@lifecycle.credential_provider\n"
            "def provider(): return Provider()\n"
        )
        output = (
            "from harnest import lifecycle\n"
            "from harnest.output import OutputPolicy\n"
            "@lifecycle.output_policy\n"
            "def policy(): return OutputPolicy()\n"
        )
        cases = (
            (
                None,
                "from harnest import lifecycle\n"
                "from harnest.session import InMemorySessionStore\n"
                "@lifecycle.storage.sessions\n"
                "def sessions(): return InMemorySessionStore()\n",
                "exactly one @lifecycle.storage.sessions factory; found 2",
            ),
            (
                None,
                "from harnest import lifecycle\n"
                "from harnest.store import MemoryStore\n"
                "@lifecycle.storage.durability\n"
                "def checkpoints(): return MemoryStore()\n",
                "only one.*storage.durability",
            ),
            (provider, provider, "at most one.*credential_provider"),
            (output, output, "at most one.*output_policy"),
        )
        for root_source, plugin_source, message in cases:
            with self.subTest(message=message), tempfile.TemporaryDirectory() as directory:
                workspace = Path(directory)
                root = workspace / "extensions"
                plugin = workspace / "plugins" / "policy" / "extensions"
                self._session_store(root)
                if root_source is not None:
                    self._write(root / "authority.py", root_source)
                self._write(plugin / "authority.py", plugin_source)

                with self.assertRaisesRegex(ExtensionDiscoveryError, message):
                    discover_extension_sources(
                        (
                            ExtensionSource(root, "root/extensions"),
                            ExtensionSource(plugin, "plugins/policy/extensions"),
                        ),
                        framework="langgraph",
                    )

    def test_multi_root_stacked_plugin_factory_is_instantiated_once(self):
        """Let one plugin-owned connection fulfil globally assembled storage roles."""

        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory)
            root = workspace / "extensions"
            plugin = workspace / "plugins" / "state" / "extensions"
            self._write(
                plugin / "state.py",
                "from harnest import lifecycle\n"
                "from harnest.store import MemoryStore\n"
                "@lifecycle.storage.sessions\n"
                "@lifecycle.storage.durability\n"
                "@lifecycle.storage.custom('users')\n"
                "def state(): return MemoryStore()\n",
            )

            result = discover_extension_sources(
                (
                    ExtensionSource(root, "root/extensions"),
                    ExtensionSource(plugin, "plugins/state/extensions"),
                ),
                framework="langgraph",
            )

        self.assertIs(result.session_store, result.checkpointer)
        self.assertIs(
            result.session_store,
            result.storage_registry.custom["users"],
        )

    def test_multi_root_named_and_context_collisions_are_global(self):
        """Apply named registries once across independently owned plugin roots."""

        cases = (
            (
                "from harnest.assets import MemoryAssetStore\n"
                "from harnest import lifecycle\n"
                "@lifecycle.storage.assets('media')\n"
                "def media(): return MemoryAssetStore()\n",
                "duplicate asset store names: media",
            ),
            (
                "from harnest import lifecycle\n"
                "from harnest.store import MemoryStore\n"
                "@lifecycle.storage.custom('users')\n"
                "def users(): return MemoryStore()\n",
                "duplicate custom storage names: users",
            ),
            (
                "from harnest import context\n"
                "@context.provider('shared')\n"
                "def shared(): return object()\n",
                "duplicate context resource names: shared",
            ),
        )
        for source, message in cases:
            with self.subTest(message=message), tempfile.TemporaryDirectory() as directory:
                workspace = Path(directory)
                root = workspace / "extensions"
                first = workspace / "plugins" / "first" / "extensions"
                second = workspace / "plugins" / "second" / "extensions"
                self._session_store(root)
                self._write(first / "resource.py", source)
                self._write(second / "resource.py", source)

                with self.assertRaisesRegex(ExtensionDiscoveryError, message):
                    discover_extension_sources(
                        (
                            ExtensionSource(root, "root/extensions"),
                            ExtensionSource(first, "plugins/first/extensions"),
                            ExtensionSource(second, "plugins/second/extensions"),
                        ),
                        framework="langgraph",
                    )

    def test_multi_root_http_routes_are_validated_as_one_route_table(self):
        """Prevent plugins from publishing a method/path already owned elsewhere."""

        route = (
            "from fastapi import APIRouter\n"
            "from harnest import lifecycle\n"
            "@lifecycle.http_routes\n"
            "def routes(agent):\n"
            "  router = APIRouter()\n"
            "  @router.get('/shared')\n"
            "  def shared(): return {'ok': True}\n"
            "  return router\n"
        )
        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory)
            root = workspace / "extensions"
            plugin = workspace / "plugins" / "routes" / "extensions"
            self._session_store(root)
            self._write(root / "routes.py", route)
            self._write(plugin / "routes.py", route)

            with self.assertRaisesRegex(ExtensionDiscoveryError, "conflicts with"):
                discover_extension_sources(
                    (
                        ExtensionSource(root, "root/extensions"),
                        ExtensionSource(plugin, "plugins/routes/extensions"),
                    ),
                    framework="langgraph",
                )

    def test_multi_root_native_names_are_validated_globally(self):
        """Keep framework-specific plugin identity unique across ownership roots."""

        try:
            from google.adk.plugins.base_plugin import BasePlugin  # noqa: F401
        except ImportError:
            self.skipTest("google-adk is not installed")
        native = (
            "from google.adk.plugins.base_plugin import BasePlugin\n"
            "from harnest import lifecycle\n"
            "@lifecycle.framework_extension\n"
            "def native(): return BasePlugin(name='shared-native')\n"
        )
        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory)
            root = workspace / "extensions"
            plugin = workspace / "plugins" / "native" / "extensions"
            self._session_store(root)
            self._write(root / "native.py", native)
            self._write(plugin / "native.py", native)

            with self.assertRaisesRegex(
                ExtensionDiscoveryError, "duplicate ADK framework.*shared-native"
            ):
                discover_extension_sources(
                    (
                        ExtensionSource(root, "root/extensions"),
                        ExtensionSource(plugin, "plugins/native/extensions"),
                    ),
                    framework="adk",
                )

    def test_multi_root_source_descriptors_reject_ambiguous_registration(self):
        """Fail before imports when origins or filesystem ownership are duplicated."""

        with self.assertRaisesRegex(ValueError, "extension source origin"):
            ExtensionSource("extensions", "plugin/extensions")
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "extensions"
            self._session_store(root)
            with self.assertRaisesRegex(
                ExtensionDiscoveryError, "duplicate extension source origins"
            ):
                discover_extension_sources(
                    (
                        ExtensionSource(root, "root/extensions"),
                        ExtensionSource(root / "other", "root/extensions"),
                    ),
                    framework="langgraph",
                )
            with self.assertRaisesRegex(
                ExtensionDiscoveryError, "already registered"
            ):
                discover_extension_sources(
                    (
                        ExtensionSource(root, "root/extensions"),
                        ExtensionSource(root, "plugins/shared/extensions"),
                    ),
                    framework="langgraph",
                )

    def test_storage_namespace_assembles_distributed_contributions(self):
        """Compile independently placed storage factories into one typed registry."""

        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary) / "extensions"
            (root / "storage").mkdir(parents=True)
            (root / "storage" / "sessions.py").write_text(
                "from harnest import lifecycle\n"
                "from harnest.session import InMemorySessionStore\n"
                "@lifecycle.storage.sessions\n"
                "def sessions(): return InMemorySessionStore()\n",
                encoding="utf-8",
            )
            (root / "storage" / "checkpoints.py").write_text(
                "from harnest import lifecycle\n"
                "from harnest.store import MemoryStore\n"
                "@lifecycle.storage.durability\n"
                "def checkpoints(): return MemoryStore()\n",
                encoding="utf-8",
            )
            (root / "storage" / "assets.py").write_text(
                "from harnest.assets import MemoryAssetStore\n"
                "from harnest import lifecycle\n"
                "@lifecycle.storage.assets('uploads')\n"
                "def uploads(): return MemoryAssetStore()\n",
                encoding="utf-8",
            )
            (root / "storage" / "users.py").write_text(
                "from harnest import lifecycle\n"
                "from harnest.store import MemoryStore\n"
                "@lifecycle.storage.custom('users')\n"
                "def users(): return MemoryStore()\n",
                encoding="utf-8",
            )

            result = discover_extensions(root, framework="langgraph")

        from harnest.checkpoint import MemoryStore

        self.assertIsInstance(result.checkpointer, MemoryStore)
        self.assertIs(result.storage_registry.sessions, result.session_store)
        self.assertIs(result.storage_registry.checkpoints, result.checkpointer)
        self.assertEqual(set(result.storage_registry.assets), {"uploads"})
        self.assertEqual(set(result.storage_registry.custom), {"users"})

    def test_custom_storage_names_are_unique_and_lifecycle_owned(self):
        """Require custom storage to support deterministic startup and cleanup."""

        for source, message in (
            (
                "@lifecycle.storage.custom('users')\n"
                "def first(): return MemoryStore()\n"
                "@lifecycle.storage.custom('users')\n"
                "def second(): return MemoryStore()\n",
                "duplicate custom storage names",
            ),
            (
                "@lifecycle.storage.custom('users')\n"
                "def users(): return object()\n",
                "async start.*close",
            ),
        ):
            with self.subTest(message=message), tempfile.TemporaryDirectory() as temporary:
                root = Path(temporary)
                self._session_store(root)
                (root / "custom.py").write_text(
                    "from harnest import lifecycle\n"
                    "from harnest.store import MemoryStore\n" + source,
                    encoding="utf-8",
                )
                with self.assertRaisesRegex(ExtensionDiscoveryError, message):
                    discover_extensions(root, framework="langgraph")

    def test_asset_store_is_optional_and_must_implement_the_contract(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            self._session_store(root)
            self.assertIsNone(
                discover_extensions(root, framework="langgraph").asset_store
            )
            (root / "assets.py").write_text(
                "from harnest.assets import MemoryAssetStore\n"
                "from harnest import lifecycle\n"
                "@lifecycle.storage.assets('default')\n"
                "def asset_store(): return MemoryAssetStore()\n",
                encoding="utf-8",
            )

            configured = discover_extensions(root, framework="langgraph")

            self.assertIsInstance(configured.asset_store, MemoryAssetStore)
            (root / "assets.py").write_text(
                "from harnest import lifecycle\n"
                "@lifecycle.storage.assets('default')\n"
                "def asset_store(): return object()\n",
                encoding="utf-8",
            )
            with self.assertRaisesRegex(ExtensionDiscoveryError, "AssetStore"):
                discover_extensions(root, framework="langgraph")

    def test_asset_stores_are_named_and_duplicate_names_fail(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            self._session_store(root)
            (root / "assets.py").write_text(
                "from harnest.assets import MemoryAssetStore\n"
                "from harnest import lifecycle\n"
                "@lifecycle.storage.assets(name='media')\n"
                "def media(): return MemoryAssetStore()\n"
                "@lifecycle.storage.assets('default')\n"
                "def default(): return MemoryAssetStore()\n",
                encoding="utf-8",
            )

            configured = discover_extensions(root, framework="langgraph")

            self.assertEqual(set(configured.asset_stores), {"default", "media"})
            self.assertIs(configured.asset_store, configured.asset_stores["default"])
            (root / "assets.py").write_text(
                "from harnest.assets import MemoryAssetStore\n"
                "from harnest import lifecycle\n"
                "@lifecycle.storage.assets(name='media')\n"
                "def first(): return MemoryAssetStore()\n"
                "@lifecycle.storage.assets('media')\n"
                "def second(): return MemoryAssetStore()\n",
                encoding="utf-8",
            )
            with self.assertRaisesRegex(ExtensionDiscoveryError, "duplicate.*media"):
                discover_extensions(root, framework="langgraph")

    def test_telemetry_exporter_factories_are_repeatable_and_runtime_only(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            self._session_store(root)
            (root / "telemetry.py").write_text(
                "from harnest import lifecycle\n"
                "@lifecycle.telemetry_exporter\n"
                "def first(): raise RuntimeError('runtime only')\n"
                "@lifecycle.telemetry_exporter(order=10)\n"
                "def second(): return object()\n",
                encoding="utf-8",
            )

            discovered = discover_extensions(root, framework="langgraph")

        self.assertEqual(
            [item.function_name for item in discovered.telemetry_exporters],
            ["first", "second"],
        )
        self.assertNotIn(
            "telemetry_exporter", [item.phase for item in discovered.listeners]
        )
        with self.assertRaisesRegex(
            TelemetryExporterError, "first.*RuntimeError"
        ):
            resolve_telemetry_exporters(discovered.telemetry_exporters)

    def test_telemetry_exporter_factory_requires_zero_arguments(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            self._session_store(root)
            (root / "telemetry.py").write_text(
                "from harnest import lifecycle\n"
                "@lifecycle.telemetry_exporter\n"
                "def exporter(endpoint): return endpoint\n",
                encoding="utf-8",
            )

            with self.assertRaisesRegex(
                ExtensionDiscoveryError, "must accept no arguments"
            ):
                discover_extensions(root, framework="adk")

    def test_output_policy_defaults_to_suppress_and_can_opt_in(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            self._session_store(root)
            default = discover_extensions(root, framework="langgraph")
            (root / "output.py").write_text(
                "from harnest import lifecycle\n"
                "from harnest.output import OutputPolicy\n"
                "@lifecycle.output_policy\n"
                "def output_policy():\n"
                "    return OutputPolicy(subagent_messages=True)\n",
                encoding="utf-8",
            )
            configured = discover_extensions(root, framework="langgraph")

        self.assertEqual(default.output_policy, OutputPolicy())
        self.assertIs(
            configured.output_policy.subagent_messages, True
        )
        self.assertNotIn(
            "output_policy", [item.phase for item in configured.listeners]
        )

    def test_output_policy_factory_is_unique_and_typed(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            self._session_store(root)
            (root / "output.py").write_text(
                "from harnest import lifecycle\n"
                "@lifecycle.output_policy\n"
                "def output_policy(): return object()\n",
                encoding="utf-8",
            )
            with self.assertRaisesRegex(ExtensionDiscoveryError, "OutputPolicy"):
                discover_extensions(root, framework="adk")
            (root / "other_output.py").write_text(
                "from harnest import lifecycle\n"
                "from harnest.output import OutputPolicy\n"
                "@lifecycle.output_policy\n"
                "def other_output(): return OutputPolicy()\n",
                encoding="utf-8",
            )
            with self.assertRaisesRegex(ExtensionDiscoveryError, "at most one"):
                discover_extensions(root, framework="adk")

    def test_optional_durability_factory_must_be_typed(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            self._session_store(root)
            (root / "checkpoints.py").unlink()
            self.assertIsNone(discover_extensions(root, framework="adk").checkpointer)
            (root / "checkpoints.py").write_text(
                "from harnest import lifecycle\n"
                "@lifecycle.storage.durability\n"
                "def checkpointer(): return object()\n",
                encoding="utf-8",
            )
            with self.assertRaisesRegex(ExtensionDiscoveryError, "must implement DurabilityStore"):
                discover_extensions(root, framework="adk")

    def test_harnest_checkpointer_must_implement_the_store_contract(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            self._session_store(root)
            (root / "checkpoints.py").write_text(
                "from harnest.checkpoint import HarnestStore\n"
                "from harnest import lifecycle\n"
                "class IncompleteStore(HarnestStore): pass\n"
                "@lifecycle.storage.durability\n"
                "def checkpointer(): return IncompleteStore()\n",
                encoding="utf-8",
            )

            with self.assertRaisesRegex(
                ExtensionDiscoveryError, "must implement DurabilityStore"
            ):
                discover_extensions(root, framework="adk")

    def test_native_adk_store_is_the_single_session_and_checkpoint_authority(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            root.mkdir(parents=True, exist_ok=True)
            (root / "storage.py").write_text(
                "from harnest.frameworks.adk import ADKStore\n"
                "from harnest import lifecycle\n"
                "store = ADKStore(object())\n"
                "@lifecycle.storage.sessions\n"
                "def session_store(): return store\n"
                "@lifecycle.storage.durability\n"
                "def checkpointer(): return store\n",
                encoding="utf-8",
            )

            result = discover_extensions(root, framework="adk")

        self.assertIs(result.session_store, result.checkpointer)

    def test_native_adk_store_rejects_a_competing_session_store(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            self._session_store(root)
            (root / "checkpoints.py").write_text(
                "from harnest.frameworks.adk import ADKStore\n"
                "from harnest import lifecycle\n"
                "@lifecycle.storage.durability\n"
                "def checkpointer(): return ADKStore(object())\n",
                encoding="utf-8",
            )

            with self.assertRaisesRegex(
                ExtensionDiscoveryError, "same ADKStore object"
            ):
                discover_extensions(root, framework="adk")

    def test_runtime_resource_factory_is_discovered_without_invocation(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "extensions"
            self._session_store(root)
            (root / "retrieval.py").write_text(
                "from harnest import lifecycle\n"
                "@lifecycle.resource\n"
                "def vector_client():\n"
                "  raise RuntimeError('compile must not create clients')\n",
                encoding="utf-8",
            )

            result = discover_extensions(root, framework="langgraph")

        self.assertEqual(
            [item.function_name for item in result.listeners], ["vector_client"]
        )

    def test_context_providers_are_discovered_without_invocation(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "extensions"
            self._session_store(root)
            (root / "memory.py").write_text(
                "from harnest import context\n"
                "@context.provider('request_cache')\n"
                "async def request_cache():\n"
                "  raise RuntimeError('compile must not create context values')\n",
                encoding="utf-8",
            )
            (root / "client.py").write_text(
                "from harnest import context\n"
                "from harnest import lifecycle\n"
                "@lifecycle.resource\n"
                "@context.provider('memory')\n"
                "async def memory():\n"
                "  yield object()\n",
                encoding="utf-8",
            )

            result = discover_extensions(root, framework="langgraph")

        self.assertEqual(
            [(item.phase, item.context_name) for item in result.listeners],
            [("resource", "memory"), ("context", "request_cache")],
        )

    def test_storage_is_exposed_only_when_its_factory_declares_context(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "extensions"
            root.mkdir(parents=True)
            (root / "storage.py").write_text(
                "from harnest.checkpoint import MemoryStore\n"
                "from harnest import context\n"
                "from harnest import lifecycle\n"
                "store = MemoryStore()\n"
                "@lifecycle.storage.sessions\n"
                "@context.provider('sessions')\n"
                "def session_store(): return store\n"
                "@lifecycle.storage.durability\n"
                "@context.provider('checkpoints')\n"
                "def checkpointer(): return store\n",
                encoding="utf-8",
            )

            result = discover_extensions(root, framework="adk")

        self.assertEqual(
            [item.name for item in result.context_values],
            ["sessions", "checkpoints"],
        )
        self.assertIs(result.context_values[0].value, result.session_store)
        self.assertIs(result.context_values[1].value, result.checkpointer)

    def test_context_names_and_lifecycle_roles_are_strict(self):
        for source, message in (
            (
                "from harnest import context\n"
                "@context.provider('same')\ndef first(): return 1\n"
                "@context.provider('same')\ndef second(): return 2\n",
                "duplicate context resource names",
            ),
            (
                "from harnest import context\n"
                "from harnest import lifecycle\n"
                "@lifecycle.agent.before\n"
                "@context.provider('invalid')\n"
                "def before(ctx, value): return value\n",
                "cannot also use @lifecycle.agent.before",
            ),
            (
                "from harnest import context\n"
                "@context.provider('invalid')\n"
                "def invalid():\n  yield object()\n",
                "combine it with @lifecycle.resource",
            ),
        ):
            with self.subTest(message=message), tempfile.TemporaryDirectory() as directory:
                root = Path(directory) / "extensions"
                self._session_store(root)
                (root / "providers.py").write_text(source, encoding="utf-8")

                with self.assertRaisesRegex(ExtensionDiscoveryError, message):
                    discover_extensions(root, framework="adk")

    def test_runtime_resource_factory_signature_is_validated_without_calling_it(self):
        for source, message in (
            (
                "@lifecycle.resource\ndef resource(value): return value\n",
                "no arguments",
            ),
            (
                "@lifecycle.resource\nasync def resource(): return None\n",
                "must be synchronous",
            ),
        ):
            with self.subTest(message=message), tempfile.TemporaryDirectory() as directory:
                root = Path(directory) / "extensions"
                self._session_store(root)
                (root / "resource.py").write_text(
                    "from harnest import lifecycle\n" + source,
                    encoding="utf-8",
                )

                with self.assertRaisesRegex(ExtensionDiscoveryError, message):
                    discover_extensions(root, framework="adk")

    def test_adk_plugin_factory_is_explicit_and_validated(self):
        try:
            from google.adk.plugins.base_plugin import BasePlugin  # noqa: F401
        except ImportError:
            self.skipTest("google-adk is not installed")
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "extensions"
            root.mkdir(parents=True)
            self._session_store(root)
            (root / "audit.py").write_text(
                "from harnest import lifecycle\n"
                "@lifecycle.framework_extension(order=4)\n"
                "def plugin():\n"
                "  from google.adk.plugins.base_plugin import BasePlugin\n"
                "  return BasePlugin(name='audit')\n",
                encoding="utf-8",
            )
            result = discover_extensions(root, framework="adk")
        self.assertEqual([item.name for item in result.framework_extensions], ["audit"])

    def test_framework_extension_filter_and_context_injection(self):
        """@lifecycle.framework_extension accepts framework arrays and injects FrameworkExtensionContext."""
        from harnest import lifecycle

        # Array framework filter + 1-arg FrameworkExtensionContext branching in one shared factory.
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "extensions"
            root.mkdir(parents=True)
            self._session_store(root)
            (root / "audit.py").write_text(
                "from harnest import lifecycle\n"
                "@lifecycle.framework_extension(order=4, framework=['adk', 'langgraph'])\n"
                "def shared_extension(ctx: lifecycle.FrameworkExtensionContext):\n"
                "  if ctx.framework == 'adk':\n"
                "    from google.adk.plugins.base_plugin import BasePlugin\n"
                "    return BasePlugin(name=f'{ctx.agent_name}_{ctx.mode}')\n"
                "  from langchain.agents.middleware import AgentMiddleware\n"
                "  class AuditMiddleware(AgentMiddleware):\n"
                "    agent_name = ctx.agent_name\n"
                "    mode = ctx.mode\n"
                "  return AuditMiddleware()\n",
                encoding="utf-8",
            )
            adk_ctx = lifecycle.FrameworkExtensionContext(
                framework="adk", mode="managed", agent_name="billing", project_root=Path(directory)
            )
            lg_ctx = lifecycle.FrameworkExtensionContext(
                framework="langgraph", mode="managed", agent_name="billing", project_root=Path(directory)
            )
            adk_result = discover_extension_sources(
                (ExtensionSource(root, "root/extensions"),), framework="adk", framework_context=adk_ctx
            )
            lg_result = discover_extension_sources(
                (ExtensionSource(root, "root/extensions"),), framework="langgraph", framework_context=lg_ctx
            )
        self.assertEqual([item.name for item in adk_result.framework_extensions], ["billing_managed"])
        self.assertEqual(len(lg_result.framework_extensions), 1)
        self.assertEqual(lg_result.framework_extensions[0].agent_name, "billing")

        # An ADK-only factory must be skipped without executing when compiling a LangGraph agent.
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "extensions"
            root.mkdir(parents=True)
            self._session_store(root)
            (root / "adk_only.py").write_text(
                "from harnest import lifecycle\n"
                "@lifecycle.framework_extension(framework=['adk'])\n"
                "def adk_only(ctx):\n"
                "  raise AssertionError('ADK factory must not run for LangGraph')\n",
                encoding="utf-8",
            )
            skipped = discover_extensions(root, framework="langgraph")
        self.assertEqual(skipped.framework_extensions, ())

        # Invalid framework filter names, empty collections, or non-strings must fail at decoration time.
        with self.assertRaisesRegex(ValueError, "unsupported framework_extension framework"):
            lifecycle.framework_extension(framework="unknown")
        with self.assertRaisesRegex(ValueError, "cannot be empty"):
            lifecycle.framework_extension(framework=[])
        with self.assertRaisesRegex(ValueError, "unsupported framework_extension framework"):
            lifecycle.framework_extension(framework=["adk", "unknown"])
        with self.assertRaisesRegex(TypeError, "framework name"):
            lifecycle.framework_extension(framework=123)  # type: ignore[arg-type]

    def test_wrong_native_value_and_factory_arguments_are_rejected(self):
        for source, message in (
            (
                "@lifecycle.framework_extension\ndef plugin(first, second): return first\n",
                "no arguments or one FrameworkExtensionContext argument",
            ),
            ("@lifecycle.framework_extension\ndef plugin(): return object()\n", "BasePlugin"),
        ):
            with self.subTest(message=message), tempfile.TemporaryDirectory() as directory:
                root = Path(directory) / "extensions"
                root.mkdir(parents=True)
                self._session_store(root)
                (root / "bad.py").write_text(
                    "from harnest import lifecycle\n" + source,
                    encoding="utf-8",
                )
                with self.assertRaisesRegex(ExtensionDiscoveryError, message):
                    discover_extensions(root, framework="adk")

    def test_public_non_python_resources_and_invalid_framework_fail(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "extensions"
            root.mkdir(parents=True)
            self._session_store(root)
            (root / "notes.txt").write_text("not executable")
            with self.assertRaisesRegex(ExtensionDiscoveryError, "Python files"):
                discover_extensions(root, framework="adk")
        with self.assertRaisesRegex(ExtensionDiscoveryError, "unsupported"):
            discover_extensions("missing", framework="other")

    def test_invalid_extension_declarations_fail_during_discovery(self):
        cases = (
            (
                "native.py",
                "@lifecycle.framework_extension\n"
                "def middleware(): return object()\n",
                "must return ADK BasePlugin",
            ),
            (
                "listener.py",
                "@lifecycle.agent.on_event\n"
                "def event(context): return None\n",
                "exactly two",
            ),
            (
                "duplicate.py",
                "@lifecycle.agent.on_error\n"
                "def notify(context, error): pass\n"
                "also_notify = notify\n",
                "multiple names",
            ),
        )
        for filename, source, message in cases:
            with (
                self.subTest(filename=filename),
                tempfile.TemporaryDirectory() as directory,
            ):
                root = Path(directory) / "extensions"
                root.mkdir(parents=True)
                self._session_store(root)
                (root / filename).write_text(
                    "from harnest import lifecycle\n" + source,
                    encoding="utf-8",
                )
                with self.assertRaisesRegex(ExtensionDiscoveryError, message):
                    discover_extensions(root, framework="adk")

    def test_requires_exactly_one_session_store_factory(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "extensions"
            with self.assertRaisesRegex(
                ExtensionDiscoveryError, "exactly one.*found 0"
            ):
                discover_extensions(root, framework="adk")

            self._session_store(root)
            (root / "other.py").write_text(
                "from harnest import lifecycle\n"
                "from harnest.session import InMemorySessionStore\n"
                "@lifecycle.storage.sessions\n"
                "def other(): return InMemorySessionStore()\n",
                encoding="utf-8",
            )
            with self.assertRaisesRegex(ExtensionDiscoveryError, "exactly one.*found 2"):
                discover_extensions(root, framework="adk")

    def test_session_store_factory_is_synchronous_zero_argument_and_typed(self):
        cases = (
            (
                "@lifecycle.storage.sessions\ndef session_store(value): return value\n",
                "no arguments",
            ),
            (
                "@lifecycle.storage.sessions\nasync def session_store(): return None\n",
                "synchronous",
            ),
            (
                "@lifecycle.storage.sessions\ndef session_store(): return object()\n",
                "must return SessionStore",
            ),
        )
        for source, message in cases:
            with self.subTest(message=message), tempfile.TemporaryDirectory() as directory:
                root = Path(directory) / "extensions"
                root.mkdir(parents=True)
                (root / "sessions.py").write_text(
                    "from harnest import lifecycle\n" + source,
                    encoding="utf-8",
                )
                with self.assertRaisesRegex(ExtensionDiscoveryError, message):
                    discover_extensions(root, framework="langgraph")


if __name__ == "__main__":
    unittest.main()

import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch

from harnest.bundle import (
    BundleConventionError,
    _attach_advanced_framework_extensions,
    compile_application,
)
from harnest.lifecycle_coverage import (
    CoverageLevel,
    LifecycleCoverage,
    lifecycle_coverage,
)
from harnest.lifecycle_transition import Finish, Next, TransitionContext, UNCHANGED
from harnest.session import InMemorySessionStore


class ExtensionCompilerTests(unittest.TestCase):
    @staticmethod
    def _agent(root: Path) -> None:
        (root / "agent.py").write_text(
            "from harnest.durable import Agent\n"
            "root_agent = Agent(name='root', model='unused/model')\n",
            encoding="utf-8",
        )
        (root / "instructions.md").write_text("Answer.\n", encoding="utf-8")

    @staticmethod
    def _backend() -> SimpleNamespace:
        return SimpleNamespace(
            lower_managed=Mock(side_effect=lambda value, **_kwargs: value),
            wrap_managed=Mock(return_value=None),
        )

    @staticmethod
    def _session_store(path: Path) -> None:
        library = path.parent / "lib"
        library.mkdir(exist_ok=True)
        (path / "sessions.py").write_text(
            "from harnest import lifecycle\n"
            "from harnest.session import InMemorySessionStore\n"
            "@lifecycle.storage.sessions\n"
            "def session_store(): return InMemorySessionStore()\n",
            encoding="utf-8",
        )
        (path / "checkpoints.py").write_text(
            "from harnest.lib.checkpoints import checkpoints\n"
            "from harnest import lifecycle\n"
            "@lifecycle.storage.durability\n"
            "def checkpointer(): return checkpoints\n",
            encoding="utf-8",
        )
        (library / "checkpoints.py").write_text(
            "from harnest.checkpoint import MemoryStore\n"
            "checkpoints = MemoryStore()\n",
            encoding="utf-8",
        )

    def test_compiler_keeps_all_portable_listeners_on_application(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self._agent(root)
            path = root / "lifecycle"
            path.mkdir()
            self._session_store(path)
            (path / "history.py").write_text(
                "from harnest import lifecycle\n"
                "@lifecycle.agent.before\n"
                "def before(context, value): return value\n"
                "@lifecycle.agent.after\n"
                "def after(context, value): return value\n",
                encoding="utf-8",
            )
            backend = self._backend()
            with patch("harnest.bundle._lowering_adapter", return_value=backend):
                application = compile_application(
                    root, entrypoint="agent:root_agent", framework="adk"
                )

        self.assertEqual(
            [item.phase for item in application.lifecycle_extensions],
            ["before_invoke", "after_invoke"],
        )
        self.assertIsInstance(application.session_store, InMemorySessionStore)
        backend.wrap_managed.assert_called_once_with(
            application.target, framework_extensions=()
        )

    def test_compiler_forwards_selected_langgraph_middleware(self):
        try:
            from langchain.agents.middleware import AgentMiddleware
        except ImportError:
            self.skipTest("langchain is not installed")
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self._agent(root)
            path = root / "lifecycle"
            path.mkdir()
            self._session_store(path)
            (path / "guardrail.py").write_text(
                "from harnest import lifecycle\n"
                "@lifecycle.framework_extension\n"
                "def middleware():\n"
                "  from langchain.agents.middleware import AgentMiddleware\n"
                "  return AgentMiddleware()\n",
                encoding="utf-8",
            )
            backend = self._backend()
            with patch("harnest.bundle._lowering_adapter", return_value=backend):
                compile_application(
                    root, entrypoint="agent:root_agent", framework="langgraph"
                )

        middleware = backend.lower_managed.call_args.kwargs["framework_extensions"]
        self.assertEqual(len(middleware), 1)
        self.assertIsInstance(middleware[0], AgentMiddleware)

    def test_adk_plugin_factory_is_attached_to_official_app(self):
        try:
            from google.adk.plugins.base_plugin import BasePlugin  # noqa: F401
        except ImportError:
            self.skipTest("google-adk is not installed")
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "agent.py").write_text(
                "from harnest.graph import START, Edge, Event, Graph\n"
                "def respond(value): return Event(message='ok')\n"
                "root_agent = Graph(name='root', nodes={'respond': respond}, "
                "edges=(Edge(START, 'respond'),))\n",
                encoding="utf-8",
            )
            path = root / "lifecycle"
            path.mkdir()
            self._session_store(path)
            (path / "audit.py").write_text(
                "from harnest import lifecycle\n"
                "@lifecycle.framework_extension\n"
                "def plugin():\n"
                "  from google.adk.plugins.base_plugin import BasePlugin\n"
                "  return BasePlugin(name='audit')\n",
                encoding="utf-8",
            )
            application = compile_application(
                root, entrypoint="agent:root_agent", framework="adk"
            )
        self.assertEqual([plugin.name for plugin in application.framework_app.plugins], ["audit"])

    def test_advanced_adk_app_keeps_existing_and_discovered_plugins(self):
        from google.adk.agents import BaseAgent
        from google.adk.apps import App
        from google.adk.plugins.base_plugin import BasePlugin

        target = BaseAgent(name="root")
        existing = BasePlugin(name="existing")
        discovered = BasePlugin(name="discovered")
        advanced = SimpleNamespace(
            name="root",
            target=target,
            framework_app=App(name="root", root_agent=target, plugins=[existing]),
        )
        # The production value is a dataclass; use it here to exercise model-copy
        # preservation without compiling an unrelated advanced entrypoint.
        from harnest.frameworks import AdvancedTarget as AdvancedBackendResult

        result = _attach_advanced_framework_extensions(
            AdvancedBackendResult(
                name=advanced.name,
                target=advanced.target,
                framework_app=advanced.framework_app,
            ),
            (discovered,),
            framework="adk",
        )
        self.assertEqual(
            [plugin.name for plugin in result.framework_app.plugins],
            ["existing", "discovered"],
        )

    def test_advanced_mode_accepts_portable_extensions(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "agent.py").write_text(
                "from harnest.durable import Agent\n"
                "root_agent = Agent.advanced(object())\n",
                encoding="utf-8",
            )
            path = root / "lifecycle"
            path.mkdir()
            self._session_store(path)
            (path / "history.py").write_text(
                "from harnest import lifecycle\n"
                "@lifecycle.agent.on_error\n"
                "def notify(context, error): pass\n",
                encoding="utf-8",
            )
            def advanced_result(*_args, **_kwargs):
                from harnest.lib.checkpoints import checkpoints

                target = SimpleNamespace(
                    checkpointer=checkpoints.framework_checkpointer()
                )
                return SimpleNamespace(name="root", target=target, framework_app=None)

            backend = SimpleNamespace(
                validate_advanced=Mock(side_effect=advanced_result)
            )
            with patch("harnest.bundle._lowering_adapter", return_value=backend):
                application = compile_application(
                    root,
                    entrypoint="agent:root_agent",
                    framework="langgraph",
                    mode="advanced",
                )
        self.assertEqual([item.phase for item in application.lifecycle_extensions], ["on_error"])

    def test_advanced_langgraph_rejects_late_native_middleware(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "agent.py").write_text(
                "from harnest.agent import Agent\nroot_agent = Agent.advanced(object())\n"
            )
            path = root / "lifecycle"
            path.mkdir()
            self._session_store(path)
            (path / "native.py").write_text(
                "from harnest import lifecycle\n"
                "@lifecycle.framework_extension\n"
                "def native():\n"
                "  from langchain.agents.middleware import AgentMiddleware\n"
                "  return AgentMiddleware()\n"
            )
            backend = SimpleNamespace(
                validate_advanced=Mock(
                    return_value=SimpleNamespace(
                        name="root", target=object(), framework_app=None
                    )
                )
            )
            with patch("harnest.bundle._lowering_adapter", return_value=backend):
                with self.assertRaisesRegex(BundleConventionError, "cannot attach"):
                    compile_application(
                        root,
                        entrypoint="agent:root_agent",
                        framework="langgraph",
                        mode="advanced",
                    )

    def test_compiler_requires_a_session_store_lifecycle(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self._agent(root)
            backend = self._backend()
            with patch("harnest.bundle._lowering_adapter", return_value=backend):
                with self.assertRaisesRegex(
                    BundleConventionError, "exactly one.*found 0"
                ):
                    compile_application(
                        root, entrypoint="agent:root_agent", framework="adk"
                    )


class LifecycleTransitionTests(unittest.TestCase):
    def test_next_without_replacement_is_distinct_from_none(self):
        context = TransitionContext()

        unchanged = context.next()
        replaced = context.next(None)

        self.assertIsInstance(unchanged, Next)
        self.assertIs(unchanged.value, UNCHANGED)
        self.assertFalse(unchanged.replaces)
        self.assertTrue(replaced.replaces)
        self.assertIsNone(replaced.value)

    def test_finish_preserves_the_terminal_result(self):
        result = object()

        self.assertEqual(TransitionContext().finish(result), Finish(result))


class LifecycleCoverageTests(unittest.TestCase):
    def test_managed_mode_reports_full_portable_coverage(self):
        coverage = lifecycle_coverage("adk", "managed")

        self.assertIsInstance(coverage, LifecycleCoverage)
        self.assertEqual(coverage.tool, CoverageLevel.FULL)
        self.assertEqual(coverage.mcp, CoverageLevel.FULL)
        self.assertEqual(coverage.subagent, CoverageLevel.BEST_EFFORT)
        self.assertEqual(coverage.report()["framework"], "adk")
        with self.assertRaises(TypeError):
            coverage.report()["tool"] = "unavailable"  # type: ignore[index]

    def test_advanced_mode_reports_native_ownership_without_overclaiming(self):
        coverage = lifecycle_coverage("langgraph", "advanced")

        self.assertEqual(coverage.invocation, CoverageLevel.FULL)
        self.assertEqual(coverage.tool, CoverageLevel.WRAPPED_ONLY)
        self.assertEqual(coverage.mcp, CoverageLevel.WRAPPED_ONLY)
        self.assertEqual(coverage.subagent, CoverageLevel.BEST_EFFORT)
        self.assertEqual(coverage.checkpoint, CoverageLevel.FRAMEWORK_OWNED)

    def test_adapter_can_narrow_observed_coverage(self):
        coverage = lifecycle_coverage(
            "adk",
            "advanced",
            overrides={"model": CoverageLevel.UNAVAILABLE},
        )

        self.assertEqual(coverage.stage("model"), CoverageLevel.UNAVAILABLE)
        with self.assertRaises(KeyError):
            coverage.stage("unknown")
        with self.assertRaises(TypeError):
            coverage.with_overrides({"tool": "full"})  # type: ignore[dict-item]


class SessionPolicyLifecycleTests(unittest.TestCase):
    """Verify session policy decorators, discovery, and value-object invariants."""

    def test_session_policy_decorators_register_and_discover(self) -> None:
        """Discover @lifecycle.session.before_create and before_list hooks in order."""
        from harnest import lifecycle
        from harnest.extension_loader import discover_extensions
        from harnest.lifecycle import (
            SessionCreateRequest,
            SessionListQuery,
            SessionPolicyContext,
            registrations_for,
        )

        @lifecycle.session.before_create(order=5)
        def on_create(
            context: SessionPolicyContext, request: SessionCreateRequest
        ) -> SessionCreateRequest:
            """Echo session create request."""
            del context
            return request

        @lifecycle.session.before_list(order=10)
        def on_list(
            context: SessionPolicyContext, query: SessionListQuery
        ) -> SessionListQuery:
            """Echo session list query."""
            del context
            return query

        self.assertEqual(registrations_for(on_create)[0].phase, "before_create_session")
        self.assertEqual(registrations_for(on_create)[0].order, 5)
        self.assertEqual(registrations_for(on_list)[0].phase, "before_list_sessions")
        self.assertEqual(registrations_for(on_list)[0].order, 10)

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "storage.py").write_text(
                "from harnest import lifecycle\n"
                "from harnest.session import InMemorySessionStore\n"
                "@lifecycle.storage.sessions\n"
                "def store():\n"
                "  return InMemorySessionStore()\n"
            )
            (root / "policy.py").write_text(
                "from harnest import lifecycle\n"
                "@lifecycle.session.before_create(order=1)\n"
                "def stamp(context, request):\n"
                "  return request\n"
                "@lifecycle.session.before_list(order=2)\n"
                "def scope_list(context, query):\n"
                "  return query\n"
            )
            discovered = discover_extensions(root, framework="langgraph")
            self.assertEqual(
                [item.phase for item in discovered.listeners],
                ["before_create_session", "before_list_sessions"],
            )

    def test_session_policy_context_claims_and_request_validation(self) -> None:
        """SessionPolicyContext.claims fails closed on user mismatch and freezes models."""
        from harnest.lifecycle import (
            SessionCreateRequest,
            SessionListQuery,
            SessionPolicyContext,
        )
        from harnest.runtime_auth import (
            AuthPrincipal,
            _activate_authenticated_principal,
        )

        context = SessionPolicyContext(
            framework="langgraph", agent_name="support", user_id="alice"
        )
        # Unauthenticated calls see an empty immutable mapping.
        self.assertEqual(dict(context.claims), {})
        with _activate_authenticated_principal(
            AuthPrincipal("alice", {"client_type": "cli"})
        ):
            self.assertEqual(dict(context.claims), {"client_type": "cli"})
        with _activate_authenticated_principal(
            AuthPrincipal("bob", {"client_type": "web"})
        ):
            with self.assertRaisesRegex(RuntimeError, "does not match"):
                _ = context.claims

        req = SessionCreateRequest(
            session_id="s-1",
            user_id="alice",
            state={"a": 1},
            server_state={"client_type": "cli"},
            ttl_seconds=60,
            hidden=True,
        )
        self.assertEqual(req.ttl_seconds, 60.0)
        with self.assertRaises(TypeError):
            req.server_state["client_type"] = "web"  # type: ignore[index]
        with self.assertRaises(ValueError):
            SessionCreateRequest(session_id="s-1", user_id="alice", ttl_seconds=-1)
        with self.assertRaises(TypeError):
            SessionListQuery(user_id="alice", include_hidden="yes")  # type: ignore[arg-type]


if __name__ == "__main__":
    unittest.main()

"""Unit tests verifying pay-for-what-you-use runtime driver wrapper slimming."""

from __future__ import annotations

import asyncio
import base64
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

from fastapi.testclient import TestClient

from harnest.application import CompiledApplication
from harnest.bundle import compile_application, compile_artifact
from harnest.runtime import _maybe_with_skill_learning, _run_agent_message, _runtime_driver, create_fastapi_app
from harnest.runtime_contract import (
    AgentInfo,
    InvocationRequest,
    InvocationResult,
    RuntimeDriver,
    SessionRecord,
)
from harnest.lifecycle_runtime import LifecycleRuntimeDriver

_PNG = base64.b64decode(
    "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk"
    "YAAAAAYAAjCB0C8AAAAASUVORK5CYII="
)

_FORBIDDEN_MINIMAL_WRAPPERS = frozenset(
    {
        "StorageRuntimeDriver",
        "DynamicAgentPluginRuntimeDriver",
        "ContentRuntimeDriver",
        "RunOwnershipRuntimeDriver",
        "ExternalContinuationRuntimeDriver",
        "TaskRuntimeDriver",
        "ExtensionHostRuntimeDriver",
        "PlaygroundTraceRuntimeDriver",
        "SkillLearningRuntimeDriver",
    }
)


def _driver_stack_names(driver: object) -> list[str]:
    """Walk wrapper drivers from outermost to base and return their class names."""

    names: list[str] = []
    seen: set[int] = set()
    current: object | None = driver
    while current is not None and id(current) not in seen:
        seen.add(id(current))
        names.append(type(current).__name__)
        inner = getattr(current, "_driver", None)
        if inner is None:
            inner = getattr(current, "_inner", None)
        current = inner
    return names


class _StubBaseDriver(RuntimeDriver):
    """Minimal stateless base driver with no portable session store."""

    def __init__(self, *, output_schema: type[object] | None = None) -> None:
        self._info = AgentInfo(
            id="minimal",
            name="minimal",
            description="stateless test agent",
            card={},
            framework="adk",
            mode="managed",
            output_schema=output_schema,
        )
        self.sessions: dict[tuple[str, str], SessionRecord] = {}

    @property
    def info(self) -> AgentInfo:
        """Expose static agent metadata."""

        return self._info

    async def create_session(
        self, *, session_id: str, user_id: str, state: dict[str, object]
    ) -> SessionRecord:
        """Store one in-memory session record."""

        record = SessionRecord(session_id, user_id, dict(state))
        self.sessions[(user_id, session_id)] = record
        return record

    async def get_session(
        self, *, session_id: str, user_id: str
    ) -> SessionRecord | None:
        """Look up one owned session."""

        return self.sessions.get((user_id, session_id))

    async def list_sessions(
        self, *, user_id: str, after: str | None = None, limit: int | None = None
    ) -> tuple[SessionRecord, ...]:
        """Return sessions owned by ``user_id``."""

        del after, limit
        return tuple(
            rec for (owner, _), rec in self.sessions.items() if owner == user_id
        )

    async def get_session_messages(
        self, *, session_id: str, user_id: str
    ) -> tuple[object, ...] | None:
        """Return empty message transcript when session exists."""

        return () if (user_id, session_id) in self.sessions else None

    async def update_session(
        self, *, session_id: str, user_id: str, state_delta: dict[str, object]
    ) -> SessionRecord | None:
        """Merge state delta into an existing session."""

        record = self.sessions.get((user_id, session_id))
        if record is None:
            return None
        updated = SessionRecord(record.id, user_id, {**record.state, **state_delta})
        self.sessions[(user_id, session_id)] = updated
        return updated

    async def delete_session(self, *, session_id: str, user_id: str) -> bool:
        """Delete an owned session."""

        return self.sessions.pop((user_id, session_id), None) is not None

    async def invoke(self, request: InvocationRequest) -> InvocationResult:
        """Return a deterministic text response."""

        return InvocationResult("ok", (), None, request.session_id, {})

    async def stream(self, request: InvocationRequest):
        """Yield one text event."""

        del request
        yield {"type": "message", "text": "ok"}

    async def close(self) -> None:
        """No-op cleanup."""


class _StubAdapter:
    """Minimal framework adapter returning ``_StubBaseDriver``."""

    def __init__(self, driver: _StubBaseDriver) -> None:
        self._driver = driver

    def observability_defaults(self) -> dict[str, str]:
        """Declare no extra environment defaults."""

        return {}

    def host_sessions(
        self,
        artifact: object,
        application: object,
        *,
        framework_storage: object = None,
        store: object = None,
    ) -> object:
        """Return empty RuntimeSessions for stateless execution."""

        del artifact, application, framework_storage, store
        from harnest.frameworks.base import RuntimeSessions

        return RuntimeSessions()

    def create_runtime_driver(
        self,
        application: object,
        *,
        card: object = None,
        extra_endpoints: object = None,
        sessions: object = None,
        extension_manager: object = None,
    ) -> _StubBaseDriver:
        """Return the configured stub base driver."""

        del application, card, extra_endpoints, sessions, extension_manager
        return self._driver


class DriverPipelineSlimmingTests(unittest.TestCase):
    """Verify minimal managed agents wrap only core lifecycle and base drivers."""

    def _minimal_application(self) -> CompiledApplication:
        """Build a stateless text-only managed application."""

        return CompiledApplication(
            name="minimal",
            framework="adk",
            mode="managed",
            target=object(),
            framework_app=object(),
        )

    def test_minimal_managed_driver_stack_excludes_optional_wrappers(self) -> None:
        """Minimal managed pipeline contains only LifecycleRuntimeDriver over the base driver."""

        application = self._minimal_application()
        base = _StubBaseDriver()
        with patch("harnest.runtime.get_framework", return_value=_StubAdapter(base)):
            driver = _runtime_driver(application)

        stack = _driver_stack_names(driver)
        self.assertEqual(stack, ["LifecycleRuntimeDriver", "_StubBaseDriver"])
        self.assertIsInstance(driver, LifecycleRuntimeDriver)
        self.assertEqual(set(stack) & _FORBIDDEN_MINIMAL_WRAPPERS, set())

    def test_minimal_fastapi_app_avoids_storage_and_content_wrappers_while_serving_assets(
        self,
    ) -> None:
        """Stateless HTTP apps skip StorageRuntimeDriver/ContentRuntimeDriver yet serve lazy assets."""

        application = self._minimal_application()
        base = _StubBaseDriver()
        with tempfile.TemporaryDirectory() as tmp:
            artifact = Path(tmp)
            (artifact / "source").mkdir()
            (artifact / "source" / "agent-card.yaml").write_text(
                "name: Minimal\ndescription: Test\n", encoding="utf-8"
            )
            with (
                patch("harnest.runtime.load_compiled_application", return_value=application),
                patch("harnest.runtime.get_framework", return_value=_StubAdapter(base)),
                patch("harnest.runtime.release_authored_library"),
            ):
                app = create_fastapi_app(artifact, playground_enabled=False)

            runtime_handle = app.state.harnest
            stack = _driver_stack_names(runtime_handle.driver)
            self.assertEqual(stack, ["LifecycleRuntimeDriver", "_StubBaseDriver"])
            self.assertEqual(set(stack) & _FORBIDDEN_MINIMAL_WRAPPERS, set())
            self.assertIsNone(runtime_handle.application.asset_store)

            # Asset routes still work seamlessly via the lazy HTTP-layer MemoryAssetStore.
            with TestClient(app) as client:
                created = client.post("/sessions", json={"id": "s1"})
                self.assertEqual(created.status_code, 201)
                uploaded = client.post(
                    "/sessions/s1/assets",
                    content=_PNG,
                    headers={"Content-Type": "image/png"},
                )
                self.assertEqual(uploaded.status_code, 201, uploaded.text)
                asset_id = uploaded.json()["assetId"]
                fetched = client.get(f"/sessions/s1/assets/{asset_id}")
                self.assertEqual(fetched.status_code, 200)
                self.assertEqual(fetched.content, _PNG)
                deleted = client.delete(f"/sessions/s1/assets/{asset_id}")
                self.assertEqual(deleted.status_code, 204)

    def test_skill_learning_wrapper_skipped_when_unset_in_http_and_direct_paths(
        self,
    ) -> None:
        """Neither create_fastapi_app nor _run_agent_message imports _learning_runtime when unset."""

        application = self._minimal_application()
        base = _StubBaseDriver()
        self.assertIs(_maybe_with_skill_learning(base, application), base)

        with tempfile.TemporaryDirectory() as tmp:
            artifact = Path(tmp)
            (artifact / "source").mkdir()
            (artifact / "source" / "agent-card.yaml").write_text(
                "name: Minimal\ndescription: Test\n", encoding="utf-8"
            )
            with (
                patch("harnest.runtime.get_framework", return_value=_StubAdapter(base)),
                patch.dict(sys.modules, {"harnest._learning_runtime": None}),
            ):
                result = asyncio.run(
                    _run_agent_message(
                        artifact,
                        application,
                        "hello",
                        request_timeout=10,
                        agent_principal=None,
                    )
                )
                self.assertEqual(result["text"], "ok")

    def test_compile_application_succeeds_when_compiled_units_modules_are_pruned(
        self,
    ) -> None:
        """Unit-free artifacts load cleanly even when compiled_units and units are absent."""

        from _session_store_fixture import write_session_store
        from test_authoring import _fake_adk_modules

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "source"
            output = Path(tmp) / "artifact"
            root.mkdir()
            write_session_store(root)
            (root / "instructions.md").write_text("Help.\n", encoding="utf-8")
            (root / "agent.py").write_text(
                "from harnest.agent import Agent\n"
                "root_agent = Agent(name='root', model='gemini-test', instruction='Help.')\n",
                encoding="utf-8",
            )
            with patch.dict(sys.modules, _fake_adk_modules()):
                compile_artifact(root, output)
                # Simulate an embedded executable where compiled_units and units were pruned.
                with patch.dict(
                    sys.modules,
                    {"harnest.compiled_units": None, "harnest.units": None},
                ):
                    built = compile_application(
                        output / "source", entrypoint="agent:root_agent"
                    )
            self.assertEqual(built.name, "root")
            self.assertIsNone(built.compiled_units)


if __name__ == "__main__":
    unittest.main()

"""Exercise the runtime pipeline with real session storage and transport boundaries."""

from __future__ import annotations

import asyncio
from contextlib import asynccontextmanager, contextmanager
import os
from pathlib import Path
from types import ModuleType
from typing import Any, AsyncIterator, Mapping, Sequence
import unittest
import uuid

from fastapi import FastAPI
from fastapi.testclient import TestClient
import httpx

from harnest.application import RuntimeCapabilities
from harnest import context
from harnest.client_tool import client_tool
from harnest.credentials import Credential, CredentialProvider
from harnest.lifecycle import LifecycleListener
from harnest.extension_runtime_manager import ExtensionRuntimeManager
from harnest.extensions import ActivatedExtension, Extension, ExtensionContext
from harnest.runtime import _attach_driver_lifecycle
from harnest.runtime_contract import (
    AgentInfo,
    InvocationRequest,
    InvocationResult,
    RuntimeEvent,
    SessionMessage,
    SessionRecord,
)
from harnest.runtime_pipeline import build_runtime_pipeline, start_runtime_pipeline
from harnest.extension_descriptors import ExtensionDescriptor
from harnest.session import InMemorySessionStore, SessionStore
from harnest.store import PostgresStore, RedisStore
from harnest.neutral_runtime import create_neutral_app


class _Store(InMemorySessionStore):
    """Record lifecycle events around an ordinary portable session store."""

    def __init__(self, events: list[str]) -> None:
        super().__init__()
        self.events = events
        self.ready = False

    async def start(self) -> None:
        self.ready = True
        self.events.append("storage:start")

    async def close(self) -> None:
        self.events.append("storage:close")
        self.ready = False
        await super().close()


class _Credentials(CredentialProvider):
    """Record the private provider stage without exposing secret data."""

    def __init__(self, events: list[str]) -> None:
        self.events = events

    async def start(self) -> None:
        self.events.append("credentials:start")

    async def resolve(self, _request: Any) -> Credential | None:
        return None

    async def close(self) -> None:
        self.events.append("credentials:close")


class _View(ExtensionContext):
    """One invocation-specific extension view used to prove fresh binding."""


class _HarnestExtension(Extension[_View]):
    """Record application ownership and expose a typed invocation view."""

    def __init__(self, events: list[str]) -> None:
        self.events = events
        self.store: _Store | None = None

    async def start(self, start_context: Any) -> None:
        self.store = start_context.storage("users", _Store)
        self.events.append(f"extension:start:{self.store.ready}")

    async def stop(self) -> None:
        ready = self.store is not None and self.store.ready
        self.events.append(f"extension:stop:{ready}")

    def create_context(self, base: ExtensionContext) -> _View:
        return _View(base.extension_name)


class _Backend:
    """Minimal deterministic driver whose sessions use the configured store."""

    def __init__(self, events: list[str], store: SessionStore) -> None:
        self.events = events
        self.store = store
        self.info = AgentInfo(
            id="root",
            name="root",
            description="fixture",
            card={},
            framework="langgraph",
            mode="managed",
        )

    async def create_session(
        self, *, session_id: str, user_id: str, state: Mapping[str, Any]
    ) -> SessionRecord:
        return await self.store.create(
            session_id=session_id, user_id=user_id, state=state
        )

    async def get_session(
        self, *, session_id: str, user_id: str
    ) -> SessionRecord | None:
        return await self.store.get(session_id=session_id, user_id=user_id)

    async def list_sessions(
        self,
        *,
        user_id: str,
        after: str | None = None,
        limit: int | None = None,
    ) -> Sequence[SessionRecord]:
        return await self.store.list(user_id=user_id, after=after, limit=limit)

    async def get_session_messages(
        self, *, session_id: str, user_id: str
    ) -> Sequence[SessionMessage] | None:
        return ()

    async def update_session(
        self,
        *,
        session_id: str,
        user_id: str,
        state_delta: Mapping[str, Any],
    ) -> SessionRecord | None:
        return await self.store.update(
            session_id=session_id,
            user_id=user_id,
            state_delta=state_delta,
        )

    async def delete_session(self, *, session_id: str, user_id: str) -> bool:
        return await self.store.delete(session_id=session_id, user_id=user_id)

    async def invoke(self, request: InvocationRequest) -> InvocationResult:
        self.events.append("backend:invoke")
        return InvocationResult(
            text="ok",
            events=(),
            result="ok",
            session_id=request.session_id,
            metadata={},
        )

    async def stream(
        self, _request: InvocationRequest
    ) -> AsyncIterator[RuntimeEvent]:
        if False:  # pragma: no cover - satisfies the async iterator contract
            yield {}

    async def close(self) -> None:
        self.events.append("backend:close")


def _activated(extension: _HarnestExtension) -> ActivatedExtension:
    """Create one manager-owned descriptor without filesystem activation."""

    name = "pipeline_extension"
    descriptor = ExtensionDescriptor(
        name=name,
        version="1.0.0",
        directory=Path(f"/extensions/{name}"),
        entrypoint="extension:extension",
        requires=(),
        capabilities=("context.storage", "lifecycle.agent"),
        digest="sha256:pipeline",
    )
    extension._bind_identity(name)
    return ActivatedExtension(
        descriptor, ModuleType(f"harnest.extensions.{name}"), extension
    )


def _request(invocation_id: str) -> InvocationRequest:
    """Build one stable request against the shared fixture session."""

    return InvocationRequest(
        input="hello",
        user_id="user",
        session_id="session",
        invocation_id=invocation_id,
        metadata={},
        state_delta={},
    )


@client_tool
def _ask_user() -> str:
    """Request a reply that the test deliberately withholds."""
    raise AssertionError("client tool bodies must not execute on the server")


class _ParkedBackend(_Backend):
    """Hold the execution lease until the client answers or deletes the session."""

    async def invoke(self, request: InvocationRequest) -> InvocationResult:
        """Park inside the lease as a managed driver does during a client call."""
        async with self.store.acquire(session_id=request.session_id, user_id=request.user_id):
            await _ask_user()
            raise AssertionError("a deleted session must not resume")


class SessionDeletionTests(unittest.IsolatedAsyncioTestCase):
    async def _client(self, store: SessionStore) -> httpx.AsyncClient:
        """Give each replica its own driver, application and in-process receipts."""
        await store.start()
        self.addAsyncCleanup(store.close)
        app = create_neutral_app(_ParkedBackend([], store), playground_enabled=False)
        await self.enterAsyncContext(app.router.lifespan_context(app))
        return await self.enterAsyncContext(httpx.AsyncClient(
            transport=httpx.ASGITransport(app=app), base_url="http://test"
        ))

    async def _check_delete(self, owner: httpx.AsyncClient, deleter: httpx.AsyncClient) -> None:
        """Verify cancellation and receipt invalidation before and after ID reuse."""
        session_id = uuid.uuid4().hex
        path = f"/sessions/{session_id}"
        session = {"id": session_id}
        self.assertEqual((await owner.post("/sessions", json=session)).status_code, 201)
        response = await owner.post("/responses", json={"sessionId": session_id, "input": "ask"})
        receipt = response.json()
        self.assertEqual(receipt["status"], "requires_action")
        poll = f"/responses/{receipt['id']}"
        params = {"sessionId": session_id}
        self.assertEqual((await owner.get(poll, params=params)).status_code, 200)
        deleted = await asyncio.wait_for(deleter.delete(path), timeout=2)
        self.assertEqual(deleted.status_code, 204)
        self.assertEqual((await owner.get(path)).status_code, 404)
        self.assertEqual((await owner.get(poll, params=params)).status_code, 404)

        # Reusing the public ID must not restore the previous session's action.
        self.assertEqual((await owner.post("/sessions", json=session)).status_code, 201)
        try:
            late = await owner.post(
                f"/client-tools/{receipt['requiredAction']['id']}", json={"output": "late"}
            )
            self.assertEqual(late.status_code, 404)
            self.assertEqual((await owner.get(poll, params=params)).status_code, 404)
        finally:
            await owner.delete(path)

    async def test_delete_parked_session_revokes_action_and_receipt(self) -> None:
        """The owning replica can delete a parked call directly."""
        client = await self._client(_Store([]))
        await self._check_delete(client, client)

    async def test_redis_peer_invalidates_owners_receipt(self) -> None:
        """Exercise the Redis cancellation protocol without a live service."""
        from fakeredis.aioredis import FakeRedis

        server = FakeRedis()
        self.addAsyncCleanup(server.aclose)
        owner = await self._client(RedisStore("redis://unused", _client=server))
        peer = await self._client(RedisStore("redis://unused", _client=server))
        await self._check_delete(owner, peer)

    @unittest.skipUnless(os.getenv("HARNEST_TEST_POSTGRES_URL"), "requires live PostgreSQL")
    async def test_postgres_replica_delete(self) -> None:
        """Use independent one-connection pools to rule out a hidden listener pool."""
        url = os.environ["HARNEST_TEST_POSTGRES_URL"]
        options = {"min_size": 1, "max_size": 1}
        owner = await self._client(PostgresStore(url, pool_options=options))
        peer = await self._client(PostgresStore(url, pool_options=options))
        await self._check_delete(owner, peer)

    @unittest.skipUnless(os.getenv("HARNEST_TEST_REDIS_URL"), "requires live Redis")
    async def test_redis_replica_delete(self) -> None:
        """Check two clients sharing only a Redis namespace."""
        url = os.environ["HARNEST_TEST_REDIS_URL"]
        prefix = "delete-test-" + uuid.uuid4().hex
        owner = await self._client(RedisStore(url, prefix=prefix))
        peer = await self._client(RedisStore(url, prefix=prefix))
        await self._check_delete(owner, peer)


class HarnestExtensionPipelineTests(unittest.IsolatedAsyncioTestCase):
    async def test_lazy_start_bindings_and_reverse_shutdown_order(self) -> None:
        """Prove one pipeline owns every stage without duplicate acquisition."""

        events: list[str] = []
        views: list[_View] = []
        store = _Store(events)
        credentials = _Credentials(events)
        extension = _HarnestExtension(events)
        activated = _activated(extension)
        manager = ExtensionRuntimeManager(
            (activated,),
            framework="langgraph",
            root_agent_name="root",
            custom_stores={"users": store},
        )

        @contextmanager
        def resource():
            events.append("resource:start")
            try:
                yield object()
            finally:
                events.append("resource:close")

        def before(_lifecycle: Any, request: InvocationRequest) -> None:
            view = context.extensions("pipeline_extension", _View)
            self.assertIs(extension.context, view)
            views.append(view)
            events.append(f"before:{request.invocation_id}")

        listeners = (
            LifecycleListener("resource", resource, 0, "resource.py", 1, "resource"),
            LifecycleListener("before_invoke", before, 0, "before.py", 1, "before"),
        )
        capabilities = RuntimeCapabilities(
            session_store=store,
            custom_stores={"users": store},
            credential_provider=credentials,
        )
        pipeline = build_runtime_pipeline(
            _Backend(events, store),
            capabilities,
            listeners,
            extension_manager=manager,
        )

        try:
            await pipeline.create_session(
                session_id="session", user_id="user", state={}
            )
            await start_runtime_pipeline(pipeline)
            await pipeline.invoke(_request("one"))
            await pipeline.invoke(_request("two"))
            await pipeline.close()
            await pipeline.close()
        finally:
            extension._clear_identity("pipeline_extension")

        self.assertEqual(len({id(view) for view in views}), 2)
        self.assertTrue(all(not view.active for view in views))
        self.assertEqual(
            events,
            [
                "storage:start",
                "extension:start:True",
                "credentials:start",
                "resource:start",
                "before:one",
                "backend:invoke",
                "before:two",
                "backend:invoke",
                "backend:close",
                "resource:close",
                "credentials:close",
                "extension:stop:True",
                "storage:close",
            ],
        )


class _LifespanDriver:
    """Expose only lifecycle methods needed by empty FastAPI lifespans."""

    def __init__(self, events: list[str]) -> None:
        self.events = events
        self.info = AgentInfo(
            id="root",
            name="root",
            description="fixture",
            card={},
            framework="langgraph",
            mode="managed",
        )

    async def start(self) -> None:
        self.events.append("runtime:start")

    async def close(self) -> None:
        self.events.append("runtime:close")


class RuntimePipelineLifespanTests(unittest.TestCase):
    def test_neutral_http_eagerly_starts_before_accepting_traffic(self) -> None:
        events: list[str] = []
        app = create_neutral_app(
            _LifespanDriver(events), playground_enabled=False
        )

        with TestClient(app):
            self.assertEqual(events, ["runtime:start"])

        self.assertEqual(events, ["runtime:start", "runtime:close"])

    def test_native_adk_lifespan_eagerly_starts_final_pipeline(self) -> None:
        events: list[str] = []

        @asynccontextmanager
        async def adk_lifespan(_app: Any) -> AsyncIterator[None]:
            events.append("adk:start")
            try:
                yield
            finally:
                events.append("adk:stop")

        app = FastAPI(lifespan=adk_lifespan)
        driver = _LifespanDriver(events)
        _attach_driver_lifecycle(app, driver)

        with TestClient(app):
            self.assertEqual(events, ["runtime:start", "adk:start"])

        self.assertEqual(
            events,
            ["runtime:start", "adk:start", "runtime:close", "adk:stop"],
        )


if __name__ == "__main__":
    unittest.main()

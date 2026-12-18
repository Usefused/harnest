"""LangGraph implementation of Harnest's framework-neutral runtime driver.

This module deliberately contains no HTTP concerns.  It translates between the
portable runtime contract and LangGraph's state/message protocol while keeping
the public Harnest session state authoritative.
"""

from __future__ import annotations

from collections.abc import Iterator

import asyncio
import base64
import binascii
import contextvars
import inspect
import json
import sys
import uuid
from collections.abc import AsyncIterator, Mapping, Sequence
from contextlib import aclosing, asynccontextmanager, contextmanager
from dataclasses import dataclass, field, replace
from typing import TYPE_CHECKING, Any

from pydantic import BaseModel

from ..._exception_notes import add_exception_note
from ..._json import json_value
from ...application import CompiledApplication
from ...context_session import current_session_lease, invocation_session_context
from ...runtime_contract import (
    AgentInfo,
    InvocationRequest,
    InvocationResult,
    RuntimeDriver,
    SessionMessage,
    SessionRecord,
)
from ...output import (
    AgentMetadata,
    AgentMetadataMode,
    OutputPolicy,
    TokenUsage,
    _reported_token_usage,
)
from ...session import (
    InMemorySessionStore,
    SessionLease,
    SessionStore,
    _SERVER_STATE_APPLICATION_KEY,
    _forward_create_session,
    _forward_list_sessions,
    _forward_update_session,
)
from ...structured import validate_runtime_output

if TYPE_CHECKING:
    from ...agent.approval import ApprovalPolicy
    from ...assets import AssetScope, AssetStore
    from ...checkpoint import CheckpointStore, RunScope
    from ...durable import FrameworkResumeInput
    from ...mcp_lifecycle import _MCPClientLifecycleBinding
    from ...stored_media_view import FileView
    from ...transient_media import TransientMediaAccess, TransientMediaLease


def current_transient_media() -> TransientMediaAccess | None:
    """Resolve active transient media lazily without importing client_tool at startup."""

    from ...client_tool import current_transient_media as _current_transient_media

    return _current_transient_media()


def _is_framework_durable_suspended(exc: BaseException) -> bool:
    """Detect FrameworkDurableSuspended without importing durable modules when unused."""

    module = sys.modules.get("harnest.durable")
    if module is None:
        return False
    cls = getattr(module, "FrameworkDurableSuspended", None)
    return isinstance(cls, type) and isinstance(exc, cls)


_TURN_START_KEY = "_harnest_turn_start"
_SESSION_STATE_KEY = "_harnest_state"
_BRANCHES_KEY = "_harnest_branches"
_GRAPH_RUNTIME_KEYS = frozenset(
    {"messages", "value", "route", _TURN_START_KEY, _SESSION_STATE_KEY}
)
_MODEL_ASSET_SCOPE: contextvars.ContextVar[AssetScope | None] = (
    contextvars.ContextVar("harnest_langgraph_asset_scope", default=None)
)
_MODEL_ASSET_STORES: contextvars.ContextVar[Mapping[str, AssetStore]] = (
    contextvars.ContextVar("harnest_langgraph_model_asset_stores", default={})
)
_MCP_NATIVE_CALL_SCOPE: contextvars.ContextVar[
    tuple[object, Any, Any, Mapping[str, Any]] | None
] = contextvars.ContextVar("harnest_langgraph_mcp_native_call", default=None)


@dataclass(slots=True)
class _StreamState:
    final_state: Any = None
    text: str = ""
    text_message_id: str | None = None
    tools: set[tuple[Any, ...]] = field(default_factory=set)
    active_agents: set[str] = field(default_factory=set)
    active_task_counts: dict[str, int] = field(default_factory=dict)
    metadata: set[tuple[Any, ...]] = field(default_factory=set)
    # Seeded from the pre-turn session state so the first "values" snapshot
    # reports only what this turn actually changed, not the whole session.
    state_snapshot: dict[str, Any] = field(default_factory=dict)


class LangGraphRuntimeDriver(RuntimeDriver):
    """Adapt one compiled LangGraph application to the neutral runtime.

    The driver owns the development store or uses one injected production
    store. Checkpointed runs receive a fresh internal ``thread_id`` so the
    LangGraph checkpointer cannot become a second session authority.
    """

    def __init__(
        self,
        application: CompiledApplication,
        *,
        card: Mapping[str, Any] | None = None,
        recursion_limit: int = 64,
        session_store: SessionStore | None = None,
        asset_store: AssetStore | None = None,
        asset_stores: Mapping[str, AssetStore] | None = None,
    ) -> None:
        plan = _runtime_plan(application, recursion_limit)
        card_value = dict(card or {})
        self._card = card_value
        self._application = application
        self._plan = plan
        self._target = None if plan is not None else application.target
        self._mcp_clients: list[Any] = []
        self._mcp_lifecycles: list[_MCPClientLifecycleBinding] = []
        self._mcp_context_clients: dict[str, dict[str, Any]] = {}
        self._materialize_lock = asyncio.Lock()
        self._recursion_limit = recursion_limit
        self._info = _agent_info(application, card_value)
        self._session_store = (
            session_store
            if session_store is not None
            else InMemorySessionStore()
        )
        self._owns_session_store = session_store is None
        if not isinstance(self._session_store, SessionStore):
            raise TypeError("session_store must implement SessionStore")
        configured_assets = (
            asset_store
            if asset_store is not None
            else getattr(application, "asset_store", None)
        )
        if configured_assets is not None:
            from ...assets import AssetStore

            if not isinstance(configured_assets, AssetStore):
                raise TypeError("asset_store must implement AssetStore")
        stores = dict(getattr(application, "asset_stores", {}))
        stores.update(asset_stores or {})
        if configured_assets is not None:
            stores["default"] = configured_assets
        self._asset_stores = stores
        self._asset_store = stores.get("default")
        self._closed = False

    def fork_application(
        self, application: CompiledApplication
    ) -> "LangGraphRuntimeDriver":
        """Create a dynamic target that shares this driver's session authority."""

        self._ensure_open()
        return LangGraphRuntimeDriver(
            application,
            card=self._card,
            recursion_limit=self._recursion_limit,
            session_store=self._session_store,
            asset_store=self._asset_store,
            asset_stores=self._asset_stores,
        )

    @property
    def info(self) -> AgentInfo:
        return self._info

    @property
    def session_context_store(self) -> SessionStore:
        """Expose the portable authority so outer lifecycle hooks reuse its lease."""

        return self._session_store

    async def create_session(
        self,
        *,
        session_id: str,
        user_id: str,
        state: Mapping[str, Any],
        ttl_seconds: float | None = None,
        hidden: bool = False,
        server_state: Mapping[str, Any] | None = None,
    ) -> SessionRecord:
        """Create one LangGraph session with optional TTL, visibility, and server_state."""
        self._ensure_open()
        record = await _forward_create_session(
            self._session_store,
            session_id=session_id,
            user_id=user_id,
            state=state,
            ttl_seconds=ttl_seconds,
            hidden=hidden,
            server_state=server_state,
            method="create",
        )
        return self._public_session(record)

    async def get_session(
        self, *, session_id: str, user_id: str
    ) -> SessionRecord | None:
        self._ensure_open()
        record = await self._session_store.get(
            session_id=session_id,
            user_id=user_id,
        )
        return None if record is None else self._public_session(record)

    async def list_sessions(
        self,
        *,
        user_id: str,
        after: str | None = None,
        limit: int | None = None,
        include_hidden: bool = False,
    ) -> Sequence[SessionRecord]:
        """Project an ordered store-level keyset page into public records."""

        self._ensure_open()
        records = await _forward_list_sessions(
            self._session_store,
            user_id=user_id,
            after=after,
            limit=limit,
            include_hidden=include_hidden,
            method="list",
        )
        return tuple(self._public_session(record) for record in records)

    async def get_session_messages(
        self, *, session_id: str, user_id: str
    ) -> Sequence[SessionMessage] | None:
        """Return the stored transcript without exposing Harnest state keys."""

        self._ensure_open()
        record = await self._session_store.get(
            session_id=session_id,
            user_id=user_id,
        )
        return None if record is None else _langgraph_session_messages(record)

    async def update_session(
        self,
        *,
        session_id: str,
        user_id: str,
        state_delta: Mapping[str, Any],
        server_state_delta: Mapping[str, Any] | None = None,
        ttl_seconds: float | None = None,
        hidden: bool | None = None,
    ) -> SessionRecord | None:
        """Apply client/server state deltas and optional TTL/visibility updates."""
        self._ensure_open()
        if self._application.kind != "graph":
            return await _forward_update_session(
                self._session_store,
                session_id=session_id,
                user_id=user_id,
                state_delta=state_delta,
                server_state_delta=server_state_delta,
                ttl_seconds=ttl_seconds,
                hidden=hidden,
                method="update",
            )
        filtered = _filter_client_state(self._session_store, state_delta)
        async with self._session_store.acquire(
            session_id=session_id, user_id=user_id
        ) as session:
            state = _managed_graph_user_state(session.record.state)
            state.update(filtered)
            internal = _managed_graph_internal_state(session.record.state, state)
            record = await session.replace_state(internal)
        # Apply optional server_state, TTL, or visibility mutations after releasing the lease.
        if (
            server_state_delta is not None
            or ttl_seconds is not None
            or hidden is not None
        ):
            updated = await _forward_update_session(
                self._session_store,
                session_id=session_id,
                user_id=user_id,
                state_delta={},
                server_state_delta=server_state_delta,
                ttl_seconds=ttl_seconds,
                hidden=hidden,
                method="update",
            )
            if updated is not None:
                record = updated
        return self._public_session(record)

    async def delete_session(self, *, session_id: str, user_id: str) -> bool:
        self._ensure_open()
        return await self._session_store.delete(
            session_id=session_id,
            user_id=user_id,
        )

    async def invoke(self, request: InvocationRequest) -> InvocationResult:
        """Run an independent graph invocation and return canonical neutral events."""

        session_id = await self._session_id_for_request(request)
        native_resume = _native_resume(request.input)
        async with _invocation_session(
            self._session_store, request, session_id
        ) as session:
            from ..._run_recovery import recovery_id
            from ...assets import AssetScope

            scope = AssetScope(user_id=request.user_id, session_id=session_id)
            config = self._execution_config(request, session_id)
            if recovery_id(request) is not None:
                # Pregel restores its input and pending writes on the original thread.
                graph_input = None
                turn_start = _message_count(session.record.state)
            elif native_resume is None:
                await self._apply_request_delta(session, request)
                graph_input = await _graph_input(
                    self._application,
                    request.input,
                    session.record.state,
                    stores=self._asset_stores,
                    scope=scope,
                )
                turn_start = _message_count(graph_input)
                await self._begin_checkpoint(request, session_id)
            else:
                # The checkpoint is the suspended invocation's input. Applying
                # the original request again would duplicate the user turn.
                turn_start = _message_count(session.record.state)
                graph_input = _resume_command(native_resume, config)
            target = await self._target_for_run()
            scope_token = _MODEL_ASSET_SCOPE.set(scope)
            stores_token = _MODEL_ASSET_STORES.set(self._asset_stores)
            try:
                with _isolated_runnable_context(), self._mcp_invocation_scope():
                    result = await _target_invoke(target, graph_input, config)
                await self._store_result(session, result, scope=scope)
                if _has_native_interrupt(result):
                    # Pregel returns interrupts only after its sync checkpoint
                    # write, so another replica can safely consume the signal.
                    from ...durable import FrameworkDurableSuspended

                    raise FrameworkDurableSuspended
            except BaseException as exc:
                if _is_framework_durable_suspended(exc):
                    raise
                await self._finish_checkpoint(request, session_id, "failed")
                raise
            finally:
                _MODEL_ASSET_STORES.reset(stores_token)
                _MODEL_ASSET_SCOPE.reset(scope_token)
            await self._finish_checkpoint(request, session_id, "completed")

        text_value, public_result = _graph_output(
            self._application, result, turn_start=turn_start
        )
        events = _result_events(
            result,
            text_value,
            public_result,
            self._application.output_policy,
            turn_start=turn_start,
        )
        visible_text = _result_text(events, fallback=text_value)
        return InvocationResult(
            text=visible_text,
            events=tuple(events),
            result=public_result,
            session_id=session_id,
            metadata=dict(request.metadata),
        )

    async def stream(
        self, request: InvocationRequest
    ) -> AsyncIterator[dict[str, Any]]:
        """Yield this invocation's output without inheriting another run's stream."""

        target = await self._target_for_run()
        if not callable(getattr(target, "astream", None)):
            result = await self.invoke(request)
            for event in result.events:
                yield dict(event)
            return

        session_id = await self._session_id_for_request(request)
        native_resume = _native_resume(request.input)
        async with _invocation_session(
            self._session_store, request, session_id
        ) as session:
            from ...assets import AssetScope

            scope = AssetScope(user_id=request.user_id, session_id=session_id)
            config = self._execution_config(request, session_id)
            if native_resume is None:
                await self._apply_request_delta(session, request)
                graph_input = await _graph_input(
                    self._application,
                    request.input,
                    session.record.state,
                    stores=self._asset_stores,
                    scope=scope,
                )
                turn_start = _message_count(graph_input)
                await self._begin_checkpoint(request, session_id)
            else:
                # A resume consumes the persisted Pregel checkpoint directly;
                # portable session state remains the committed public history.
                turn_start = _message_count(session.record.state)
                graph_input = _resume_command(native_resume, config)
            # Seed the delta baseline from the committed pre-turn state so a
            # resumed native checkpoint still reports an accurate first delta.
            state = _StreamState(state_snapshot=dict(session.record.state))
            scope_token = _MODEL_ASSET_SCOPE.set(scope)
            stores_token = _MODEL_ASSET_STORES.set(self._asset_stores)
            try:
                with _isolated_runnable_context(), self._mcp_invocation_scope():
                    async for event in _target_stream(
                        target,
                        graph_input,
                        config,
                        state,
                        self._application.output_policy,
                    ):
                        yield event
                state.final_state = (
                    state.final_state if state.final_state is not None else {}
                )
                await self._store_result(session, state.final_state, scope=scope)
                if _has_native_interrupt(state.final_state):
                    from ...durable import FrameworkDurableSuspended

                    raise FrameworkDurableSuspended
            except BaseException as exc:
                if _is_framework_durable_suspended(exc):
                    raise
                await self._finish_checkpoint(request, session_id, "failed")
                raise
            finally:
                _MODEL_ASSET_STORES.reset(stores_token)
                _MODEL_ASSET_SCOPE.reset(scope_token)
            await self._finish_checkpoint(request, session_id, "completed")

        for event in _final_stream_events(
            self._application, state, turn_start=turn_start
        ):
            yield event

    async def close(self) -> None:
        """Close a lazily initialized backend resource, if it owns one."""

        if self._closed:
            return
        self._closed = True
        failure: BaseException | None = None
        try:
            async with self._materialize_lock:
                target = self._target
                try:
                    if target is not None:
                        await _close_resource(target)
                except BaseException as exc:
                    failure = exc
                try:
                    await self._close_mcp_resources(skip=target)
                except BaseException as exc:
                    if failure is None:
                        failure = exc
        finally:
            if self._owns_session_store:
                await self._session_store.close()
        if failure is not None:
            raise failure

    async def _target_for_run(self) -> Any:
        """Materialize MCP-backed agents during the driver's lifecycle."""

        self._ensure_open()
        if self._target is not None:
            return self._target
        async with self._materialize_lock:
            self._ensure_open()
            if self._target is not None:
                return self._target
            plan = self._plan
            if plan is None:  # pragma: no cover - protected by constructor
                raise RuntimeError("LangGraph target is unavailable")
            await self._materialize_plan(plan)
            return self._target

    async def _materialize_plan(self, plan: Any) -> None:
        """Build one target and unwind partial MCP ownership on startup failure."""

        try:
            from .lowering import (
                ManagedAgentPlan, managed_graph_mcp_clients,
                materialize_agent, materialize_graph,
            )
            configured = (
                (tuple(plan.definition.mcp),)
                if isinstance(plan, ManagedAgentPlan)
                else managed_graph_mcp_clients(plan)
            )
            tool_groups = await self._resolve_tool_groups(configured)
            from ..._journal import lowering_policy

            # MCP discovery postpones lowering until after compiler scope exits.
            with lowering_policy(self._application.checkpointer is not None):
                self._target = (
                    materialize_agent(plan, tool_groups[0])
                    if isinstance(plan, ManagedAgentPlan)
                    else materialize_graph(plan, tool_groups)
                )
        except BaseException as error:
            try:
                await self._close_mcp_resources(reset_lifecycles=True)
            except BaseException as cleanup_error:
                # Startup remains the actionable failure; lifecycle errors are
                # redacted and retained only as a type-level diagnostic note.
                add_exception_note(
                    error,
                    "MCP startup cleanup also failed with "
                    f"{type(cleanup_error).__name__}",
                )
            raise

    async def _resolve_tool_groups(
        self, configured_groups: Sequence[tuple[Any, ...]]
    ) -> list[list[Any]]:
        """Reuse identical MCP discovery groups within one materialized graph."""

        resolved: list[tuple[tuple[Any, ...], list[Any]]] = []
        groups: list[list[Any]] = []
        for configured in configured_groups:
            # Reuse an identical MCP group so nested graph nodes do not open
            # duplicate connections or repeat remote tool discovery.
            cached = next(
                (item for item in resolved if item[0] == configured), None
            )
            if cached is None:
                tools = await self._resolve_tool_group(configured)
                cached = (configured, tools)
                resolved.append(cached)
            groups.append(cached[1])
        return groups

    async def _resolve_tool_group(
        self, configured_group: tuple[Any, ...]
    ) -> list[Any]:
        """Share governed operations with context while projecting advertised model helpers."""

        await self._start_mcp_lifecycles(configured_group)
        client_type = _mcp_client_type()
        connections, names = _mcp_connections(configured_group)
        policies = _mcp_server_approval_policies(names)
        interceptors = [mcp_approval_interceptor(policies)] if policies else []
        client = client_type(
            connections,
            tool_interceptors=interceptors,
            tool_name_prefix=True,
        )
        self._mcp_clients.append(client)
        tools: list[Any] = []
        for server_name, configured in names:
            from ...mcp_resources import discover_remote_tools

            discovered = await discover_remote_tools(
                lambda: _discover_configured_mcp_tools(client, server_name, configured, resources=self._mcp_clients),
                configured, "langgraph", server_name=server_name, interceptors=interceptors)
            selected = _filtered_mcp_tools(
                discovered, server_name=server_name, allowed=configured.tool_filter
            )
            _validate_mcp_approval(selected, server_name, configured)
            _apply_mcp_permissions(selected, server_name, configured)
            from ...mcp_capability_tools import model_capability_tools
            from .mcp_capability_tools import langgraph_capability_tools
            from ...mcp_resources import tool_capabilities

            local = langgraph_capability_tools(configured, server_name, discovered)
            capabilities = await tool_capabilities(discovered, configured, "langgraph")
            public_name = configured.identity or server_name
            self._register_mcp_context_tools(public_name, server_name, [*selected, *local])
            selected.extend(model_capability_tools(local, configured, capabilities))
            tools.extend(selected)
        return tools

    def _register_mcp_context_tools(
        self,
        public_name: str,
        capability_id: str,
        tools: Sequence[Any],
    ) -> None:
        """Give native and context dispatch the same governed MCP marker."""

        if public_name in self._mcp_context_clients:
            raise ValueError(
                f"duplicate LangGraph MCP public name {public_name!r}"
            )
        governed: dict[str, Any] = {}
        for tool in tools:
            native_name = str(getattr(tool, "name", ""))
            public_tool_name = _remote_mcp_tool_name(native_name, capability_id)
            if public_tool_name in governed:
                raise ValueError(
                    "duplicate LangGraph MCP public tool name "
                    f"{public_tool_name!r}"
                )
            marker = _langgraph_mcp_marker(capability_id, public_tool_name, tool)
            governed[public_tool_name] = marker
        self._mcp_context_clients[public_name] = governed

    @contextmanager
    def _mcp_invocation_scope(self) -> Iterator[None]:
        """Bind MCP authority only while an outer managed context is active."""

        if not self._mcp_context_clients or not _has_agent_context():
            # Direct backend tests and unsupported advanced execution have no
            # capability context; marker invocation still fails closed there.
            yield
            return
        from ...mcp_context import _activate_mcp_context

        with _activate_mcp_context(
            self._mcp_context_clients, self._application.lifecycle_extensions
        ):
            yield

    async def _start_mcp_lifecycles(
        self, configured_group: Sequence[Any]
    ) -> None:
        """Start newly encountered MCP lifecycle owners before discovery."""

        owned = {id(binding.controller) for binding in self._mcp_lifecycles}
        new_bindings: list[_MCPClientLifecycleBinding] = []
        for configured in configured_group:
            for binding in configured._runtime_bindings("langgraph"):
                if id(binding.controller) not in owned:
                    owned.add(id(binding.controller))
                    new_bindings.append(binding)
        if not new_bindings:
            return
        from ...mcp_lifecycle import start_mcp_lifecycles

        await start_mcp_lifecycles(new_bindings)
        self._mcp_lifecycles.extend(new_bindings)

    async def start(self) -> None:
        """Start opt-in MCP listeners at serve time without eagerly loading ordinary agents."""

        from .lowering import ManagedAgentPlan, managed_graph_mcp_clients

        if self._plan is None:
            return
        groups = ((tuple(self._plan.definition.mcp),) if isinstance(self._plan, ManagedAgentPlan)
                  else managed_graph_mcp_clients(self._plan))
        try:
            for group in groups:
                subscribed = tuple(item for item in group if item.subscriptions)
                await self._start_mcp_lifecycles(subscribed)
        except BaseException:
            await self._close_mcp_resources(reset_lifecycles=True)
            raise

    async def _close_mcp_resources(
        self,
        *,
        skip: Any = None,
        reset_lifecycles: bool = False,
    ) -> None:
        """Close adapter sessions before their application lifecycle owners."""

        failure: BaseException | None = None
        for client in reversed(self._mcp_clients):
            try:
                if client is not skip:
                    await _close_resource(client)
            except BaseException as error:
                if failure is None:
                    failure = error
        self._mcp_clients.clear()
        self._mcp_context_clients.clear()
        if self._mcp_lifecycles:
            from ...mcp_lifecycle import close_mcp_lifecycles

            try:
                await close_mcp_lifecycles(
                    self._mcp_lifecycles, reset=reset_lifecycles
                )
            except BaseException as error:
                if failure is None:
                    failure = error
            self._mcp_lifecycles.clear()
        if failure is not None:
            raise failure

    async def _session_id_for_request(self, request: InvocationRequest) -> str:
        """Resolve an existing session without reacquiring its outer lease."""

        self._ensure_open()
        user_id = request.user_id
        _require_identifier(user_id, "request.user_id")
        requested_id = request.session_id
        if requested_id is not None:
            _require_identifier(requested_id, "request.session_id")
            active = current_session_lease(
                store=self._session_store,
                user_id=user_id,
                session_id=requested_id,
                invocation_id=request.invocation_id,
            )
            stored = (
                active.record
                if active is not None
                else await self._session_store.get(
                    user_id=user_id, session_id=requested_id
                )
            )
            if stored is None:
                raise KeyError("session not found")
            return requested_id

        session_id = uuid.uuid4().hex
        await self._session_store.create(
            user_id=user_id, session_id=session_id, state={}
        )
        return session_id

    async def _apply_request_delta(
        self, session: SessionLease, request: InvocationRequest
    ) -> None:
        delta = request.state_delta
        if not delta:
            return
        if self._application.kind != "graph":
            await session.patch_state(delta)
            return
        state = _managed_graph_user_state(session.record.state)
        state.update(delta)
        await session.replace_state(
            _managed_graph_internal_state(session.record.state, state)
        )

    async def _store_result(
        self,
        session: SessionLease,
        result: Any,
        *,
        scope: AssetScope,
    ) -> None:
        """Commit only reference-safe messages to Harnest session storage."""

        if isinstance(result, Mapping):
            # ``ainvoke`` returns the complete graph state.  Replacing instead of
            # merging also removes transient keys intentionally cleared by a graph.
            state = dict(result)
            state.pop(_TURN_START_KEY, None)
            if isinstance(state.get("messages"), (list, tuple)):
                state["messages"] = [
                    await _reference_safe_message(
                        message, store=self._asset_store, scope=scope
                    )
                    for message in state["messages"]
                ]
        else:
            state = {"value": result}
        await session.replace_state(state)

    async def _begin_checkpoint(
        self, request: InvocationRequest, session_id: str
    ) -> None:
        """Claim portable run ownership before invoking the compiled graph."""

        store = self._portable_checkpoints()
        if store is None:
            return
        await store.begin_run(
            application_id=self._application.name,
            user_id=request.user_id,
            session_id=session_id,
            run_id=request.invocation_id,
            framework="langgraph",
        )

    async def _finish_checkpoint(
        self, request: InvocationRequest, session_id: str, status: str
    ) -> None:
        """Release portable run ownership after the graph becomes terminal."""

        store = self._portable_checkpoints()
        if store is None:
            return
        from ..._run_recovery import recovery_id
        from ...runtime_session import durable_completion_deferred

        # A failed recovery attempt can still be retried by the lease owner.
        if status == "failed" and recovery_id(request) is not None:
            return
        if status == "completed" and durable_completion_deferred(
            request.invocation_id
        ):
            # The outer storage wrapper persists lifecycle-final metadata before
            # publishing terminal completion to another replica.
            return
        scope = self._run_scope(request, session_id)
        record = await store.get_run(scope=scope)
        if record is not None and record.status == "running":
            await store.transition(
                scope=scope,
                expected_status="running",
                status=status,
            )

    def _portable_checkpoints(self) -> CheckpointStore | None:
        """Use portable checkpoints only when Harnest owns the native adapter."""

        provider = self._application.checkpointer
        if provider is None:
            return None
        from ...checkpoint import HarnestStore

        return provider if isinstance(provider, HarnestStore) else None

    def _run_scope(
        self, request: InvocationRequest, session_id: str
    ) -> RunScope:
        from ...checkpoint import RunScope

        return RunScope(
            self._application.name,
            request.user_id,
            session_id,
            request.invocation_id,
        )

    def _execution_config(
        self, request: InvocationRequest, session_id: str
    ) -> dict[str, Any]:
        """Isolate native checkpoint threads while SessionStore carries history."""

        # The first MCP invocation builds its config before materializing the
        # graph. The authored target carries the saver even while it is a plan.
        if self._application.checkpointer is None and not getattr(self._application.target, "checkpointer", None):
            return {"recursion_limit": self._recursion_limit}
        from .checkpoint import managed_run_config

        # A thread represents one invocation. SessionStore remains the
        # committed multi-turn authority across these isolated runs.
        return {
            **managed_run_config(self._run_scope(request, session_id)),
            "recursion_limit": self._recursion_limit,
        }

    def _ensure_open(self) -> None:
        if self._closed:
            raise RuntimeError("LangGraph runtime driver is closed")

    def _public_session(self, record: SessionRecord) -> SessionRecord:
        """Separate portable state from lossless framework-owned session data."""

        from ...stored_media import sanitize_stored_media

        langgraph_state = sanitize_stored_media(json_value(record.state))
        # Ensure server-only session keys can never leak into metadata["langgraph"].
        if isinstance(langgraph_state, dict):
            langgraph_state.pop(_SERVER_STATE_APPLICATION_KEY, None)
        metadata = {
            **dict(record.metadata),
            "langgraph": langgraph_state,
        }
        if self._application.kind == "advanced":
            return replace(record, metadata=metadata)
        return replace(
            record,
            state=_managed_graph_user_state(record.state),
            metadata=metadata,
        )


def _filter_client_state(
    store: Any, state_delta: Mapping[str, Any]
) -> dict[str, Any]:
    """Apply store-level protected client state filters when supported."""

    filter_fn = getattr(store, "filter_client_state", None)
    # Delegate to the store's configured key/prefix filter when available.
    if callable(filter_fn):
        return filter_fn(state_delta)
    return dict(state_delta)


def _runtime_plan(application: Any, recursion_limit: int) -> Any | None:
    if not isinstance(application, CompiledApplication):
        raise TypeError("application must be a CompiledApplication")
    if application.framework != "langgraph":
        raise ValueError("LangGraphRuntimeDriver requires a LangGraph application")
    if recursion_limit < 1:
        raise ValueError("recursion_limit must be at least one")
    from .lowering import ManagedAgentPlan, ManagedGraphPlan

    if isinstance(application.target, (ManagedAgentPlan, ManagedGraphPlan)):
        return application.target
    if not callable(getattr(application.target, "ainvoke", None)):
        raise TypeError("compiled LangGraph target must expose ainvoke")
    return None


def _langgraph_asset_middleware(
    store: AssetStore | None = None, *, agent_name: str | None = None
) -> Any:
    """Build middleware that swaps scoped references only around model I/O.

    Agents are built before the runtime knows its stores, so each model call
    reads them from the active invocation. ``store`` overrides the default one.
    """

    from langchain.agents.middleware import AgentMiddleware
    from ...transient_media import (
        capture_transient_media,
        matching_transient_leases,
        transient_media_placeholders,
    )

    class AssetBoundaryMiddleware(AgentMiddleware):
        def __init__(self) -> None:
            self._transient_tools: dict[
                tuple[str, str, str, str],
                tuple[TransientMediaAccess, tuple[str, ...]],
            ] = {}

        async def awrap_tool_call(self, request: Any, handler: Any) -> Any:
            """Bind safe tool placeholders to their private native tool-call ID."""

            with capture_transient_media() as captured:
                result = await handler(request)
            access = current_transient_media()
            content = getattr(result, "content", None)
            sanitized, _, _ = _message_transient_value(content)
            leases = matching_transient_leases(
                transient_media_placeholders(sanitized),
                _captured_leases(access, captured),
            )
            tool_call_id = getattr(result, "tool_call_id", None)
            if access is not None and leases and isinstance(tool_call_id, str):
                self._transient_tools[_langgraph_tool_key(access, tool_call_id)] = (
                    access,
                    tuple(lease.lease_id for lease in leases),
                )
            return result

        def wrap_tool_call(self, request: Any, handler: Any) -> Any:
            """Keep direct synchronous use working; it has no leases to bind."""

            return handler(request)

        async def awrap_model_call(self, request: Any, handler: Any) -> Any:
            scope = _MODEL_ASSET_SCOPE.get()
            stores = {"default": store} if store is not None else _MODEL_ASSET_STORES.get()
            if scope is None:
                if _messages_have_asset_references(request.messages):
                    raise RuntimeError("asset model call requires invocation scope")
            access = current_transient_media()
            transient_by_message = _langgraph_pending_messages(
                request.messages, access, self._transient_tools
            )
            messages: list[Any] = []
            lease_ids: list[str] = []
            views = _langgraph_file_views(request, agent_name)
            for index, (message, view) in enumerate(zip(request.messages, views)):
                projected, discovered = await _materialize_model_message(
                    message,
                    stores=stores,
                    scope=scope,
                    view=view,
                    transient_leases=transient_by_message.get(index, ()),
                )
                messages.append(projected)
                lease_ids.extend(discovered)
            # Commit follows success only. Invocation cleanup owns terminal
            # failure, leaving framework retries able to reuse identical bytes.
            response = await handler(request.override(messages=messages))
            if access is not None and lease_ids:
                access.commit(lease_ids)
                _forget_langgraph_tools(self._transient_tools, lease_ids)
            default_store = stores.get("default")
            if default_store is None or scope is None:
                return response
            return await _reference_safe_model_response(
                response, store=default_store, scope=scope
            )

        def wrap_model_call(self, request: Any, handler: Any) -> Any:
            if _messages_have_asset_references(
                request.messages
            ) or _messages_have_transient_markers(request.messages):
                raise RuntimeError(
                    "media-backed LangGraph calls require asynchronous invocation"
                )
            return handler(request)

    return AssetBoundaryMiddleware()


def _langgraph_file_views(request: Any, agent_name: str | None) -> list[FileView]:
    """Say for each message what its files are to this agent's model.

    Agents of one graph share messages, so only answers under this agent's own
    name count, and a file that another agent saw is still new.
    """

    from ...stored_media_view import VIEW_STORED_FILE, FileView

    tools = getattr(request, "tools", None) or ()
    can_reopen = any(getattr(item, "name", None) == VIEW_STORED_FILE for item in tools)
    own = [
        getattr(message, "type", None) == "ai"
        and getattr(message, "name", None) in (None, agent_name)
        for message in request.messages
    ]
    answered = len(own) - own[::-1].index(True) if True in own else 0
    return [
        FileView(index < answered, can_reopen, getattr(message, "type", None) == "ai")
        for index, message in enumerate(request.messages)
    ]


def _captured_leases(
    access: TransientMediaAccess | None, captured: Sequence[str]
) -> tuple[TransientMediaLease, ...]:
    """Resolve what one tool call staged, including from its own task."""

    if access is None:
        return ()
    leases = tuple(
        lease for item in captured if (lease := access.peek(item)) is not None
    )
    return leases or access.pending()


def _messages_have_asset_references(messages: Sequence[Any]) -> bool:
    """Detect portable references without inspecting or reflecting their IDs."""

    return any(
        _content_has_asset_reference(getattr(message, "content", None))
        for message in messages
    )


def _messages_have_transient_markers(messages: Sequence[Any]) -> bool:
    """Detect legacy markers or safe placeholders requiring async lowering."""

    from ...transient_media import transient_media_placeholders

    for message in messages:
        value, lease_ids, _ = _message_transient_value(
            getattr(message, "content", None)
        )
        if lease_ids or transient_media_placeholders(value):
            return True
    return False


def _content_has_asset_reference(content: Any) -> bool:
    """Recognize reference blocks in one native message content value."""

    if isinstance(content, str):
        try:
            content = json.loads(content)
        except (TypeError, ValueError):
            return False
    if isinstance(content, Mapping):
        if isinstance(content.get("assetId") or content.get("asset_id"), str):
            return True
        return any(_content_has_asset_reference(item) for item in content.values())
    if isinstance(content, (list, tuple)):
        return any(_content_has_asset_reference(item) for item in content)
    return False


def _message_transient_value(content: Any) -> tuple[Any, tuple[str, ...], bool]:
    """Sanitize nested markers, including LangChain's JSON tool-result text."""

    value = content
    was_json = False
    if isinstance(content, str):
        try:
            value = json.loads(content)
        except (TypeError, ValueError):
            return content, (), False
        was_json = True
    from ...transient_media import sanitize_transient_media

    sanitized, lease_ids = sanitize_transient_media(value)
    return sanitized, lease_ids, was_json


def _langgraph_skeleton_blocks(value: Any) -> list[dict[str, Any]]:
    """Render marker-free tool JSON without provider-specific media syntax."""

    return [
        {
            "type": "text",
            "text": json.dumps(value, ensure_ascii=False, separators=(",", ":")),
        }
    ]


def _langgraph_pending_messages(
    messages: Sequence[Any],
    access: TransientMediaAccess | None,
    bindings: Mapping[
        tuple[str, str, str, str],
        tuple[TransientMediaAccess, tuple[str, ...]],
    ] | None = None,
) -> dict[int, tuple[TransientMediaLease, ...]]:
    """Bind pending bytes to newest matching messages in the current branch."""

    from ...transient_media import (
        matching_transient_leases,
        transient_media_placeholders,
    )

    remaining = list(access.pending()) if access is not None else []
    matched: dict[int, tuple[TransientMediaLease, ...]] = {}
    for index in range(len(messages) - 1, -1, -1):
        message = messages[index]
        content = getattr(message, "content", None)
        sanitized, _, _ = _message_transient_value(content)
        candidates = _langgraph_bound_leases(message, access, bindings)
        leases = matching_transient_leases(
            transient_media_placeholders(sanitized), candidates or remaining
        )
        if not leases:
            continue
        matched[index] = leases
        selected = {lease.lease_id for lease in leases}
        remaining = [lease for lease in remaining if lease.lease_id not in selected]
    return matched


def _langgraph_tool_key(
    access: TransientMediaAccess, tool_call_id: str
) -> tuple[str, str, str, str]:
    """Build a private invocation and native-tool correlation key."""

    scope = access.scope
    return scope.user_id, scope.session_id, scope.call_id, tool_call_id


def _langgraph_bound_leases(
    message: Any,
    access: TransientMediaAccess | None,
    bindings: Mapping[
        tuple[str, str, str, str],
        tuple[TransientMediaAccess, tuple[str, ...]],
    ] | None,
) -> tuple[TransientMediaLease, ...]:
    """Resolve the exact tool binding across LangGraph task boundaries."""

    tool_call_id = getattr(message, "tool_call_id", None)
    if access is None or not isinstance(tool_call_id, str) or not bindings:
        return ()
    binding = bindings.get(_langgraph_tool_key(access, tool_call_id))
    if binding is None:
        return ()
    owner, lease_ids = binding
    return tuple(
        lease
        for lease_id in lease_ids
        if (lease := owner.peek(lease_id)) is not None
    )


def _forget_langgraph_tools(
    bindings: dict[
        tuple[str, str, str, str],
        tuple[TransientMediaAccess, tuple[str, ...]],
    ],
    lease_ids: Sequence[str],
) -> None:
    """Remove successful tool correlations while preserving retry bindings."""

    committed = set(lease_ids)
    stale = [
        key
        for key, (_, values) in bindings.items()
        if committed.intersection(values)
    ]
    for key in stale:
        bindings.pop(key, None)


def _langgraph_transient_block(lease: TransientMediaLease) -> dict[str, Any]:
    """Translate one lease into LangChain's provider-neutral media block."""

    from ...stored_media_delivery import model_can_read, unsaved_file_note

    if not model_can_read(lease.kind, lease.media_type):
        return {"type": "text", "text": unsaved_file_note(lease.media_type, len(lease.data))}
    return {
        "type": lease.kind,
        "base64": base64.b64encode(lease.data).decode("ascii"),
        "mime_type": lease.media_type,
    }


async def _materialize_model_message(
    message: Any,
    *,
    stores: Mapping[str, AssetStore],
    scope: AssetScope | None,
    transient_leases: Sequence[TransientMediaLease] = (),
    view: FileView | None = None,
) -> tuple[Any, list[str]]:
    """Clone a message with provider-ready bytes for this model call only."""

    from ...stored_media import stored_media_references
    from ...stored_media_view import FileView

    effective_view = FileView() if view is None else view
    content = getattr(message, "content", None)
    sanitized, discovered, _ = _message_transient_value(content)
    durable = stored_media_references(_without_direct_assets(sanitized))
    native = _native_media_blocks(sanitized)
    if not native and not discovered and not durable and not transient_leases:
        return message, []
    blocks = await _langgraph_base_blocks(sanitized, stores, scope, effective_view)
    blocks.extend(_langgraph_transient_block(lease) for lease in transient_leases)
    blocks.extend(await _langgraph_durable_blocks(durable, stores, scope, effective_view))
    copier = getattr(message, "model_copy", None)
    if not callable(copier):
        raise TypeError("LangChain messages must support model_copy")
    return copier(update={"content": blocks}), [
        lease.lease_id for lease in transient_leases
    ]


def _is_direct_asset(block: Any) -> bool:
    """Detect a content block that is itself a reference to one asset."""

    return isinstance(block, Mapping) and isinstance(
        block.get("assetId") or block.get("asset_id"), str
    )


def _native_media_blocks(content: Any) -> bool:
    """Detect a content list with blocks that no provider would understand."""

    if not isinstance(content, (list, tuple)):
        return False
    from ...transient_media import is_transient_media_placeholder

    return any(
        _is_direct_asset(block) or is_transient_media_placeholder(block)
        for block in content
    )


def _without_direct_assets(content: Any) -> Any:
    """Leave out blocks that are resolved in place, so none is sent twice."""

    if not isinstance(content, (list, tuple)):
        return content
    return [block for block in content if not _is_direct_asset(block)]


async def _langgraph_base_blocks(
    sanitized: Any,
    stores: Mapping[str, AssetStore],
    scope: AssetScope | None,
    view: FileView,
) -> list[Any]:
    """Build the detached blocks that stand before any attached media."""

    from ...stored_media import sanitize_stored_media
    from ...transient_media import is_transient_media_placeholder

    if not isinstance(sanitized, (list, tuple)) or not all(
        isinstance(block, (str, Mapping)) for block in sanitized
    ):
        return _langgraph_skeleton_blocks(sanitize_stored_media(sanitized))
    blocks: list[Any] = []
    for block in sanitized:
        if is_transient_media_placeholder(block):
            # The bytes follow as their own block, and only for one model call.
            # Later calls keep this text, as on ADK.
            blocks.append({"type": "text", "text": f"[Harnest {block['type']} content]"})
        elif _is_direct_asset(block):
            if not stores or scope is None:
                raise RuntimeError("asset model call requires invocation scope")
            blocks.append(
                await _materialize_model_block(
                    block, stores=stores, scope=scope, view=view
                )
            )
        else:
            blocks.append(sanitize_stored_media(block))
    return blocks


async def _langgraph_durable_blocks(
    references: tuple[Any, ...],
    stores: Mapping[str, AssetStore],
    scope: AssetScope | None,
    view: FileView,
) -> list[dict[str, Any]]:
    """Resolve nested durable tool references for one model attempt."""

    # The result itself still names the assetId of a file that was seen before.
    references = tuple(item for item in references if not view.hides_stored(item))
    if not references:
        return []
    if scope is None:
        raise RuntimeError("asset model call requires invocation scope")
    return [
        await _langgraph_stored_block(item, stores, scope) for item in references
    ]


async def _materialize_model_block(
    block: Any, *, stores: Mapping[str, AssetStore], scope: AssetScope, view: FileView
) -> Any:
    """Resolve one opaque asset into a standard LangChain content block."""

    if not isinstance(block, Mapping):
        return block
    asset_id = block.get("assetId") or block.get("asset_id")
    if not isinstance(asset_id, str):
        return dict(block)
    from ...stored_media import stored_media_reference
    from ...stored_media_delivery import tool_only_note

    durable = stored_media_reference(block)
    if durable is not None:
        return await _langgraph_stored_block(durable, stores, scope, view)
    store_name = block.get("store", "default")
    store = stores.get(store_name) if isinstance(store_name, str) else None
    if store is None:
        raise ValueError("content asset storage is unavailable")
    note = await tool_only_note(str(block.get("type")), asset_id, store, scope)
    if note is None and view.hides_upload():
        note = view.note(str(block.get("type")), asset_id)
    if note is not None:
        return {"type": "text", "text": note}
    return await _langgraph_uploaded_block(block, store, scope, asset_id)


async def _langgraph_uploaded_block(
    block: Mapping[str, Any], store: AssetStore, scope: AssetScope, asset_id: str
) -> dict[str, Any]:
    """Read one ordinary reference into a LangChain media block."""

    record = await store.stat(scope=scope, asset_id=asset_id)
    if record is None:
        raise ValueError("content asset is unavailable")
    chunks = [chunk async for chunk in store.open(scope=scope, asset_id=asset_id)]
    kind = _provider_content_kind(str(block.get("type")), record.media_type)
    return {
        "type": kind,
        "base64": base64.b64encode(b"".join(chunks)).decode("ascii"),
        "mime_type": record.media_type,
    }


async def _langgraph_stored_block(
    reference: Any,
    stores: Mapping[str, AssetStore],
    scope: AssetScope,
    view: FileView | None = None,
) -> dict[str, Any]:
    """Turn one stored file into the block that this model call receives."""

    from ...stored_media_delivery import deliver_stored_media, tool_only_note
    from ...stored_media_view import FileView

    effective_view = FileView() if view is None else view
    if effective_view.hides_stored(reference):
        note = await tool_only_note(
            reference.kind, reference.asset_id, stores.get(reference.store), scope
        )
        return {
            "type": "text",
            "text": note or effective_view.note(reference.kind, reference.asset_id),
        }
    delivery = await deliver_stored_media(reference, stores, scope)
    if delivery.note is not None:
        return {"type": "text", "text": delivery.note}
    block = {
        "type": _provider_content_kind(reference.kind, delivery.media_type),
        "mime_type": delivery.media_type,
    }
    if delivery.url is not None:
        return {**block, "url": delivery.url}
    return {**block, "base64": base64.b64encode(delivery.data or b"").decode("ascii")}


def _provider_content_kind(kind: str, media_type: str) -> str:
    """Resolve generic asset references to a provider-neutral media family."""

    if kind != "asset":
        return kind
    family = media_type.partition("/")[0]
    return family if family in {"image", "audio", "video"} else "file"


async def _reference_safe_model_response(
    response: Any, *, store: AssetStore, scope: AssetScope
) -> Any:
    """Stage inline model output before LangGraph can checkpoint the response."""

    result = getattr(response, "result", None)
    if not isinstance(result, list):
        return response
    messages = [
        await _reference_safe_output_message(message, store=store, scope=scope)
        for message in result
    ]
    return replace(response, result=messages)


async def _reference_safe_output_message(
    message: Any, *, store: AssetStore, scope: AssetScope
) -> Any:
    """Replace inline output media while preserving the LangChain message type."""

    content = getattr(message, "content", None)
    if not isinstance(content, list) or not any(_is_inline_media(item) for item in content):
        return message
    blocks: list[Any] = []
    for block in content:
        # Only media changes. Reasoning signatures and tool-call blocks must
        # return to the provider exactly as it sent them.
        if _is_inline_media(block):
            blocks.extend(await _reference_safe_blocks([block], store=store, scope=scope))
        else:
            blocks.append(block)
    copier = getattr(message, "model_copy", None)
    if not callable(copier):
        raise TypeError("LangChain messages must support model_copy")
    return copier(update={"content": blocks})


def _is_inline_media(block: Any) -> bool:
    """Detect model output that carries file bytes instead of a reference."""

    return isinstance(block, Mapping) and _inline_asset(block) is not None


def _agent_info(application: CompiledApplication, card: dict[str, Any]) -> AgentInfo:
    """Build transport metadata including principal projection coverage."""

    projection_complete = application.mode == "managed"
    if projection_complete and application.kind == "graph":
        from .lowering import (
            ManagedGraphPlan,
            _AGENT_PRINCIPAL_PROJECTION_COMPLETE,
            _graph_agent_principal_projection_complete,
        )

        target = application.target
        projection_complete = (
            _graph_agent_principal_projection_complete(target.graph)
            if isinstance(target, ManagedGraphPlan)
            else getattr(
                target, _AGENT_PRINCIPAL_PROJECTION_COMPLETE, False
            )
            is True
        )
    return AgentInfo(
        id=application.name,
        name=str(card.get("name") or application.name),
        description=str(card.get("description") or ""),
        card=card,
        framework="langgraph",
        mode=application.mode,
        lifecycle_coverage=application.lifecycle_coverage.report(),
        input_schema=application.input_schema,
        output_schema=application.output_schema,
        agent_principal_projection_complete=projection_complete,
    )


def _native_resume(value: Any) -> FrameworkResumeInput | None:
    """Separate compiler-owned resume input from ordinary authored input."""

    # Avoid importing durable modules on ordinary turns when no resume artifact exists.
    module = sys.modules.get("harnest.durable")
    if module is None:
        return None
    cls = getattr(module, "FrameworkResumeInput", None)
    return value if isinstance(cls, type) and isinstance(value, cls) else None


def _resume_command(
    resume: FrameworkResumeInput, config: Mapping[str, Any]
) -> Any:
    """Build a Command only after its persisted thread matches request ownership."""

    artifact = resume.artifact
    if artifact.framework != "langgraph":
        raise ValueError("LangGraph runtime cannot resume another framework")
    configurable = config.get("configurable")
    thread_id = (
        configurable.get("thread_id")
        if isinstance(configurable, Mapping)
        else None
    )
    if artifact.framework_invocation_id != thread_id:
        # The persisted artifact is private, but checking it again prevents a
        # corrupt record from crossing application, principal, or run scope.
        raise ValueError("LangGraph durable resume thread does not match request")
    from langgraph.types import Command

    return Command(resume=resume.value)


def _durability_options(method: Any, config: Mapping[str, Any]) -> dict[str, str]:
    """Request synchronous checkpoints when the target supports that contract."""

    # Only a checkpoint owner supplies a thread. Skip signature inspection otherwise.
    if "thread_id" not in config.get("configurable", {}):
        return {}
    try:
        parameters = inspect.signature(method).parameters.values()
    except (TypeError, ValueError):
        return {}
    supported = any(
        parameter.name == "durability"
        or parameter.kind is inspect.Parameter.VAR_KEYWORD
        for parameter in parameters
    )
    # Older compatible targets do not expose durability. Pregel 1.2 does, and
    # sync ordering is what makes a returned interrupt safe for another replica.
    return {"durability": "sync"} if supported else {}


@contextmanager
def _isolated_runnable_context() -> Iterator[None]:
    """Keep a private runtime's output and checkpoint settings inside its driver."""

    from langchain_core.runnables.config import var_child_runnable_config

    # LangGraph inherits callbacks even when an explicit thread ID is supplied.
    # A runtime SubAgent must not publish messages into its caller's stream or
    # inherit its native checkpoint namespace; Harnest scopes remain active.
    token = var_child_runnable_config.set(None)
    try:
        yield
    finally:
        var_child_runnable_config.reset(token)


async def _target_invoke(
    target: Any, graph_input: Any, config: Mapping[str, Any]
) -> Any:
    """Invoke one target with the strongest checkpoint durability it supports."""

    return await target.ainvoke(
        graph_input,
        config=config,
        **_durability_options(target.ainvoke, config),
    )


def _has_native_interrupt(result: Any) -> bool:
    """Recognize Pregel's persisted top-level interruption result."""

    if not isinstance(result, Mapping):
        return False
    interrupts = result.get("__interrupt__")
    return isinstance(interrupts, (list, tuple)) and bool(interrupts)


async def _target_stream(
    target: Any,
    graph_input: Any,
    config: Mapping[str, Any],
    state: _StreamState,
    output_policy: OutputPolicy,
) -> AsyncIterator[dict[str, Any]]:
    """Normalize target events while keeping tool traces independently visible."""

    stream = target.astream(
        graph_input,
        config=config,
        stream_mode=["messages", "tasks", "values"],
        **_durability_options(target.astream, config),
    )
    async with aclosing(stream):
        async for item in stream:
            mode, value = _stream_item(item)
            if mode == "values":
                delta_event = _langgraph_state_delta(value, state)
                if delta_event is not None:
                    yield delta_event
                state.final_state = value
                continue
            if mode == "tasks":
                event = _langgraph_task_activity(value, state)
                if event is not None:
                    yield event
                continue
            for event in _langgraph_stream_message_events(
                value, state, output_policy
            ):
                yield event


def _langgraph_state_delta(value: Any, state: _StreamState) -> dict[str, Any] | None:
    """Diff the authored `_harnest_state` channel between consecutive snapshots.

    LangGraph's "values" stream mode yields the fully merged state after each
    super-step rather than the incremental update a node returned, so the
    delta an author wrote via `Event.state_delta` is not directly observable.
    `_SESSION_STATE_KEY` is merged with a shallow `dict.update`
    (`_merge_state` in the compiler backend), so a shallow key comparison
    against the last observed snapshot recovers exactly that patch.
    """

    if not isinstance(value, Mapping):
        return None
    current = value.get(_SESSION_STATE_KEY)
    if not isinstance(current, Mapping):
        return None
    changed = {
        key: item
        for key, item in current.items()
        if key not in state.state_snapshot or state.state_snapshot[key] != item
    }
    if not changed:
        return None
    state.state_snapshot = dict(current)
    return {"type": "state_delta", "delta": changed}


def _langgraph_stream_message_events(
    value: Any, state: _StreamState, output_policy: OutputPolicy
) -> list[dict[str, Any]]:
    """Normalize one message-mode item and update streaming reconciliation state."""

    message, metadata = (
        value if isinstance(value, tuple) and len(value) == 2 else (value, {})
    )
    agent = _langgraph_agent(message, metadata)
    events = _start_langgraph_agent(agent, state)
    events.extend(
        _langgraph_message_items(
            message,
            agent,
            include_message=False,
            include_tools=False,
            include_thinking=output_policy.thinking,
        )
    )
    tool_events = _message_tool_events(message)
    if output_policy.includes_event("tool_call"):
        for event in tool_events:
            identity = _event_identity(event)
            if identity not in state.tools:
                state.tools.add(identity)
                events.append(_with_langgraph_agent(event, agent))
    content = _message_text(message)
    has_tool_calls = any(
        event.get("type") == "tool_call" for event in tool_events
    )
    if content and output_policy.includes_intermediate_message(
        has_tool_calls=has_tool_calls
    ):
        # Included narration is public but is not part of the canonical reply
        # used to reconcile the graph's final values event.
        if not has_tool_calls:
            _record_stream_text(message, content, state)
        events.append(
            _with_langgraph_agent(
                {"type": "message", "role": "assistant", "text": content}, agent
            )
        )
    _append_stream_metadata(
        events,
        state,
        message,
        metadata,
        output_policy,
        agent=agent,
    )
    return events


def _record_stream_text(message: Any, content: str, state: _StreamState) -> None:
    """Reconcile the final reply against its chunks, excluding earlier messages."""

    identity = getattr(message, "id", None)
    if identity is not None and identity != state.text_message_id:
        # Graph nodes can emit separate complete messages in one run. Combining
        # their text makes final-value reconciliation publish the last one twice.
        state.text = ""
        state.text_message_id = identity
    state.text += content


def _append_stream_metadata(
    events: list[dict[str, Any]],
    state: _StreamState,
    message: Any,
    stream_metadata: Any,
    output_policy: OutputPolicy,
    *,
    agent: str | None,
) -> None:
    """Append a new metadata projection once across repeated message chunks."""

    event = _langgraph_metadata_event(
        message, stream_metadata, output_policy, agent=agent
    )
    if event is None:
        return
    identity = _metadata_event_identity(message, event)
    if identity in state.metadata:
        return
    state.metadata.add(identity)
    events.append(event)


def _metadata_event_identity(
    message: Any, event: Mapping[str, Any]
) -> tuple[Any, ...]:
    """Deduplicate chunks without collapsing equal usage from separate model calls."""

    native_id = getattr(message, "id", None)
    call_identity = (
        native_id
        if isinstance(native_id, str) and native_id
        else id(message)
    )
    return (call_identity, *_event_identity(event))


def _start_langgraph_agent(
    agent: str | None, state: _StreamState
) -> list[dict[str, Any]]:
    """Open one graph-node lifecycle span at its first observable activity."""

    if agent is None or agent in state.active_agents:
        return []
    state.active_agents.add(agent)
    return [_langgraph_activity(agent, "started")]


def _langgraph_agent(message: Any, metadata: Any) -> str | None:
    """Read the executing node identity supplied by LangGraph's message stream."""

    if isinstance(metadata, Mapping):
        for key in ("langgraph_node", "node"):
            value = metadata.get(key)
            if isinstance(value, str) and value:
                return value
    if not _is_ai_message(message):
        # ToolMessage.name identifies the invoked tool, not the agent or graph
        # node that owns it. Only AI messages can carry a fallback agent name.
        return None
    name = getattr(message, "name", None)
    return name if isinstance(name, str) and name else None


def _with_langgraph_agent(
    event: dict[str, Any], agent: str | None
) -> dict[str, Any]:
    """Attach a graph node identity without retaining native stream metadata."""

    return {**event, **({"agent": agent} if agent else {})}


def _langgraph_activity(agent: str, activity: str) -> dict[str, Any]:
    """Create one framework-neutral graph-node lifecycle event."""

    return {"type": "agent_activity", "agent": agent, "activity": activity}


def _langgraph_task_activity(
    task: Any, state: _StreamState
) -> dict[str, Any] | None:
    """Project an authoritative task lifecycle without its data or identifiers."""

    if not isinstance(task, Mapping):
        return None
    agent = task.get("name")
    if not isinstance(agent, str) or not agent or agent.startswith("__"):
        return None
    if "input" in task:
        message_fallback = (
            agent in state.active_agents
            and agent not in state.active_task_counts
        )
        state.active_task_counts[agent] = (
            state.active_task_counts.get(agent, 0) + 1
        )
        state.active_agents.add(agent)
        if message_fallback:
            return None
        return _langgraph_activity(agent, "started")
    activity = _langgraph_task_terminal_activity(task)
    if activity is None:
        return None
    _finish_langgraph_task(agent, state)
    return _langgraph_activity(agent, activity)


def _langgraph_task_terminal_activity(task: Mapping[str, Any]) -> str | None:
    """Classify only documented task terminal fields without exposing their values."""

    if not {"error", "interrupts", "result"}.issubset(task):
        return None
    if task.get("error"):
        return "failed"
    if task.get("interrupts"):
        return "interrupted"
    return "completed"


def _finish_langgraph_task(agent: str, state: _StreamState) -> None:
    """Close one same-named task while preserving concurrent task activity."""

    count = state.active_task_counts.get(agent)
    if count is not None and count > 1:
        state.active_task_counts[agent] = count - 1
        return
    state.active_task_counts.pop(agent, None)
    state.active_agents.discard(agent)


def _final_stream_events(
    application: CompiledApplication,
    state: _StreamState,
    *,
    turn_start: int,
) -> list[dict[str, Any]]:
    """Emit only missing terminal text, then tools, metadata and structured output."""

    final_text, public_result = _graph_output(
        application, state.final_state, turn_start=turn_start
    )
    events: list[dict[str, Any]] = []
    if final_text and final_text != state.text:
        delta = (
            final_text[len(state.text) :]
            if final_text.startswith(state.text)
            else final_text
        )
        if delta:
            events.append(
                _with_langgraph_agent(
                    {"type": "message", "role": "assistant", "text": delta},
                    _reconciled_stream_agent(
                        state, turn_start=turn_start
                    ),
                )
            )
    if application.output_policy.includes_event("tool_call"):
        for event in _tool_events(state.final_state, turn_start=turn_start):
            identity = _event_identity(event)
            if identity not in state.tools:
                state.tools.add(identity)
                events.append(event)
    events.extend(
        _unstreamed_metadata_events(application, state, turn_start=turn_start)
    )
    # A missing node update is treated as completion only after the caller has
    # ruled out a durable interrupt and reconciled any final answer text.
    events.extend(_complete_stream_agents(state))
    if public_result is not None:
        events.append(
            {
                "type": "graph_output",
                "output": public_result,
                "result": public_result,
            }
        )
    return events


def _unstreamed_metadata_events(
    application: CompiledApplication,
    state: _StreamState,
    *,
    turn_start: int,
) -> list[dict[str, Any]]:
    """Fall back to final messages only when no metadata streamed directly."""

    if state.metadata:
        return []
    return _turn_metadata_events(
        state.final_state,
        turn_start=turn_start,
        output_policy=application.output_policy,
    )


def _complete_stream_agents(state: _StreamState) -> list[dict[str, Any]]:
    """Close remaining successful tasks after final output reconciliation."""

    events: list[dict[str, Any]] = []
    for agent in sorted(state.active_agents):
        count = max(state.active_task_counts.get(agent, 1), 1)
        events.extend(
            _langgraph_activity(agent, "completed") for _ in range(count)
        )
    state.active_agents.clear()
    state.active_task_counts.clear()
    return events


def _reconciled_stream_agent(
    state: _StreamState, *, turn_start: int
) -> str | None:
    """Attribute final reconciliation only when its agent identity is unambiguous."""

    agent = _last_turn_agent(state.final_state, turn_start=turn_start)
    if agent is not None:
        return agent
    if len(state.active_agents) == 1:
        return next(iter(state.active_agents))
    return None


def _mcp_client_type() -> Any:
    try:
        from langchain_mcp_adapters.client import MultiServerMCPClient
    except ImportError as exc:  # pragma: no cover - optional backend
        raise RuntimeError(
            "LangGraph MCP connections require langchain-mcp-adapters"
        ) from exc
    return MultiServerMCPClient


def _langgraph_mcp_marker(
    client_name: str, tool_name: str, tool: Any
) -> Any:
    """Route native BaseTool and context calls through one governed marker."""

    original = getattr(tool, "ainvoke", None)
    if not callable(original):
        raise TypeError(
            f"LangGraph MCP tool {tool_name!r} must expose async invocation"
        )
    owner = object()

    async def operation(arguments: Mapping[str, Any]) -> Any:
        """Preserve native error envelopes and structured local developer results."""

        native = _MCP_NATIVE_CALL_SCOPE.get()
        if native is not None and native[0] is owner:
            _, tool_input, config, kwargs = native
            result = await original(tool_input, config=config, **dict(kwargs))
            return _checked_mcp_tool_result(result)
        if getattr(tool, "__harnest_mcp_capability__", None) is not None:
            # Local helpers raise failures directly. A ToolCall envelope would
            # stringify their dictionaries, breaking the developer read API.
            return await original(dict(arguments))
        result = await original(
            _context_mcp_tool_call(tool_name, arguments)
        )
        return _context_mcp_tool_result(result)

    from ...agent_principal import required_permissions
    from ...mcp_context import (
        MCPToolCallError,
        _managed_mcp_tool,
        _mark_governed_mcp_operation,
    )

    marker = _managed_mcp_tool(
        client_name,
        tool_name,
        operation,
        required_permissions=tuple(required_permissions(tool)),
    )

    async def routed(
        tool_input: Any,
        config: Any = None,
        **kwargs: Any,
    ) -> Any:
        """Carry only LangGraph's native ToolCall id into managed evaluation."""
        if not _has_agent_context():
            # Direct/advanced framework ownership has no managed context to
            # revoke. Preserve its native execution and adapter approval path.
            return await original(tool_input, config=config, **kwargs)
        arguments = _mcp_tool_arguments(tool_input)
        token = _MCP_NATIVE_CALL_SCOPE.set(
            (owner, tool_input, config, dict(kwargs))
        )
        try:
            try:
                # A plain arguments mapping may itself contain an unrelated id.
                call_id = tool_input.get("id") if _is_native_tool_call(tool_input) else None
                result = await marker.invoke(arguments, framework_id=call_id)
            except MCPToolCallError:
                if not _is_native_tool_call(tool_input):
                    raise
                return _native_mcp_tool_output(
                    tool,
                    tool_input,
                    "managed MCP tool returned an error",
                    status="error",
                )
            return _native_mcp_tool_output(tool, tool_input, result)
        finally:
            _MCP_NATIVE_CALL_SCOPE.reset(token)

    routed.__name__ = tool_name
    _mark_governed_mcp_operation(routed)
    # The adapter creates each discovered tool for this driver, so replacing
    # its entry point cannot affect another application or connection owner.
    object.__setattr__(tool, "ainvoke", routed)
    return marker


def _context_mcp_tool_call(
    tool_name: str, arguments: Mapping[str, Any]
) -> dict[str, Any]:
    """Preserve LangChain's error status for context-originated MCP calls."""

    # A plain BaseTool input discards ToolMessage status and turns MCP isError
    # into ordinary content. The public ToolCall envelope retains that status.
    return {
        "type": "tool_call",
        "name": tool_name,
        "args": dict(arguments),
        "id": f"harnest-mcp-{uuid.uuid4().hex}",
    }


def _context_mcp_tool_result(result: Any) -> Any:
    """Return successful content and turn provider errors into safe lifecycle flow."""

    _checked_mcp_tool_result(result)
    if getattr(result, "type", None) == "tool" and hasattr(result, "content"):
        return result.content
    return result


def _checked_mcp_tool_result(result: Any) -> Any:
    """Detach provider error results before authored lifecycle observers see them."""

    from ...mcp import _mcp_result_failed
    from ...mcp_context import MCPToolCallError

    if _mcp_result_failed(result):
        # ToolMessage content may contain an arbitrary provider response. The
        # replacement error deliberately retains no reference to that object.
        raise MCPToolCallError("managed MCP tool returned an error")
    return result


def _native_mcp_tool_output(
    tool: Any, tool_input: Any, result: Any, *, status: str = "success"
) -> Any:
    """Preserve native ToolCall correlation for finish, recovery, and failure."""

    from .lowering import _native_tool_call_output

    return _native_tool_call_output(
        tool, tool_input, result, status=status
    )


def _remote_mcp_tool_name(native_name: str, capability_id: str) -> str:
    """Recover the adapter's discovered name for the public client facade."""

    prefix = f"{capability_id}_"
    if not native_name.startswith(prefix):
        raise ValueError(
            f"LangGraph MCP tool {native_name!r} is missing its client prefix"
        )
    return native_name.removeprefix(prefix)


def _mcp_tool_arguments(tool_input: Any) -> Mapping[str, Any]:
    """Extract user arguments while retaining the native envelope for dispatch."""

    if not isinstance(tool_input, Mapping):
        raise TypeError("LangGraph MCP tool input must be a mapping")
    if tool_input.get("type") != "tool_call":
        return tool_input
    arguments = tool_input.get("args")
    if not isinstance(arguments, Mapping):
        raise TypeError("LangGraph MCP tool-call args must be a mapping")
    return arguments


def _is_native_tool_call(tool_input: Any) -> bool:
    """Identify calls for which LangGraph requires a ToolMessage response."""

    return (
        isinstance(tool_input, Mapping)
        and tool_input.get("type") == "tool_call"
    )


def _has_agent_context() -> bool:
    """Detect the outer runtime authority without broadening direct-driver use."""

    from ... import context

    try:
        context.current()
    except RuntimeError:
        return False
    return True


def _mcp_connections(
    configured_group: Sequence[Any],
) -> tuple[dict[str, dict[str, Any]], list[tuple[str, Any]]]:
    """Build one deduplicated adapter connection map and approval-policy index."""

    connections: dict[str, dict[str, Any]] = {}
    names: list[tuple[str, Any]] = []
    for index, configured in enumerate(configured_group):
        name = (
            configured.capability_id
            or configured.identity
            or configured.tool_name_prefix
            or f"mcp_{index + 1}"
        )
        if name in connections:
            raise ValueError(f"duplicate LangGraph MCP client name {name!r}")
        connection = _configured_mcp_connection(configured)
        if connection is not None:
            names.append((name, configured))
            connections[name] = connection
    return connections, names


def _configured_mcp_connection(configured: Any) -> dict[str, Any] | None:
    """Contain portable configuration failures without weakening native MCP policy."""
    try:
        # The driver knows its own framework even before an invocation context exists.
        return configured._connection_options(lifecycle=True, framework="langgraph")
    except Exception as error:
        if getattr(configured, "portable", None) is None:
            raise
        configured.portable.failed(error)
        return None


async def _discover_configured_mcp_tools(
    client: Any, name: str, configured: Any, *, resources: list[Any] | None = None,
) -> list[Any]:
    """Keep portable stdio literal and contain failures within their component."""
    try:
        if getattr(configured, "portable", None) is not None and configured.transport == "stdio":
            from .agent_plugins import PortableStdioOwner
            if resources is None:
                raise RuntimeError("portable stdio requires runtime-owned cleanup")
            owner = PortableStdioOwner(client, name, configured)
            resources.append(owner)
            return await owner.start()
        return await client.get_tools(server_name=name)
    except Exception as error:
        if getattr(configured, "portable", None) is None:
            raise
        configured.portable.failed(error)
        from ...mcp_resources import DiscoveredMCPTools
        return DiscoveredMCPTools()


def _mcp_server_approval_policies(
    configured: Sequence[tuple[str, Any]],
) -> dict[str, tuple[str, ApprovalPolicy]]:
    """Index policies by adapter server identity before tool execution exists."""

    return {
        server_name: (server_name, client.approval)
        for server_name, client in configured
        if client.approval is not None
    }


def _validate_mcp_approval(
    tools: Sequence[Any], server_name: str, configured: Any
) -> None:
    """Fail startup when approval selects tools the server did not expose."""

    policy = configured.approval
    if policy is None:
        return
    prefix = f"{server_name}_"
    remote_names = tuple(
        str(getattr(tool, "name", "")).removeprefix(prefix) for tool in tools
    )
    from ...mcp import _validate_approval_tools

    _validate_approval_tools(policy, remote_names, capability_id=server_name)


def _apply_mcp_permissions(
    tools: Sequence[Any], server_name: str, configured: Any
) -> None:
    """Attach declared MCP requirements to discovered native tool objects."""

    from ...agent_principal import attach_required_permissions
    from ...mcp import _validate_mcp_permission_tools, mcp_tool_info_from_remote

    prefix = f"{server_name}_"
    named = [
        (
            tool,
            str(getattr(tool, "name", "")).removeprefix(prefix),
        )
        for tool in tools
    ]
    _validate_mcp_permission_tools(
        configured.tool_permissions,
        tuple(name for _, name in named),
        server_name,
    )
    for tool, name in named:
        # Preserve the unprefixed remote tool name alongside adapter metadata so
        # dynamic classifiers see canonical names and server annotations.
        tool_info = mcp_tool_info_from_remote(tool, name=name)
        attach_required_permissions(
            tool, configured.permissions_for_tool(tool_info)
        )


def mcp_approval_interceptor(
    policies: Mapping[str, tuple[str, ApprovalPolicy]],
) -> Any:
    """Gate MCP transport calls using the adapter's original server/tool names."""

    async def require_approval(request: Any, handler: Any) -> Any:
        """Authorize selected remote calls immediately before MCP execution."""

        configured = policies.get(str(request.server_name))
        if configured is None:
            return await handler(request)
        client_name, policy = configured
        tool_name = str(request.name)
        if not policy.applies_to(tool_name):
            return await handler(request)
        from ...mcp import _invoke_governed_mcp_call

        return await _invoke_governed_mcp_call(
            lambda: handler(request),
            client_name=client_name,
            tool_name=tool_name,
            arguments=request.args,
            policy=policy,
        )

    return require_approval


def _require_identifier(value: Any, field_name: str) -> None:
    if not isinstance(value, str) or not value.strip():
        raise ValueError(f"{field_name} must be a non-empty string")


def _filtered_mcp_tools(
    discovered: Sequence[Any],
    *,
    server_name: str,
    allowed: Sequence[str] | None,
) -> list[Any]:
    tools = list(discovered)
    if allowed is None:
        return tools
    allowed_names = set(allowed)
    prefix = f"{server_name}_"
    tools = [
        tool
        for tool in tools
        if getattr(tool, "name", None) in allowed_names
        or str(getattr(tool, "name", "")).removeprefix(prefix) in allowed_names
    ]
    resolved = set()
    for tool in tools:
        name = str(getattr(tool, "name", ""))
        resolved.update((name, name.removeprefix(prefix)))
    missing = sorted(allowed_names - resolved)
    if missing:
        raise ValueError(
            f"MCP server {server_name!r} did not expose filtered tools: "
            f"{', '.join(missing)}"
        )
    return tools


async def _close_resource(resource: Any) -> None:
    try:
        closer = getattr(resource, "aclose", None)
        if not callable(closer):
            closer = getattr(resource, "close", None)
        if callable(closer):
            result = closer()
            if inspect.isawaitable(result):
                await result
    finally:
        from ...model_lifecycle import close_litellm_lifecycles

        await close_litellm_lifecycles(resource)


async def _graph_input(
    application: CompiledApplication,
    text_value: Any,
    state: Mapping[str, Any],
    *,
    stores: Mapping[str, AssetStore],
    scope: AssetScope,
) -> Any:
    """Build graph state with reference-only content safe for checkpointing."""

    if application.bridge is not None and application.bridge.input_adapter is not None:
        return application.bridge.input_adapter(text_value, state)
    try:
        from langchain_core.messages import HumanMessage
    except ImportError as exc:  # pragma: no cover - optional backend dependency
        raise RuntimeError("LangGraph serving requires langchain-core") from exc
    from .runtime_content import portable_input_content as _portable_input_content

    previous_messages = state.get("messages", ())
    if not isinstance(previous_messages, (list, tuple)):
        previous_messages = ()
    authored = _managed_authored_input(application, text_value)
    if isinstance(authored, BaseModel):
        from ...stored_media import stage_stored_media

        access = current_transient_media()
        authored = await stage_stored_media(
            authored, stores=stores, scope=scope
        )
        if access is not None:
            authored = access.stage(authored)
    messages = [
        *previous_messages,
        HumanMessage(
            content=_portable_input_content(authored)
        ),
    ]
    if application.kind == "graph":
        return {
            **{
                key: value
                for key, value in state.items()
                if key in _GRAPH_RUNTIME_KEYS
            },
            _SESSION_STATE_KEY: _managed_graph_user_state(state),
            "value": text_value,
            "messages": messages,
            "route": None,
            _TURN_START_KEY: len(previous_messages),
        }
    return {**dict(state), "messages": messages}


def _managed_authored_input(
    application: CompiledApplication, value: Any
) -> Any:
    """Restore authored model types after the neutral JSON transport boundary."""

    schema = application.input_schema
    if schema is None or isinstance(value, schema):
        return value
    return schema.model_validate(value)


def _graph_output(
    application: CompiledApplication,
    result: Any,
    *,
    turn_start: int = 0,
) -> tuple[str, Any]:
    """Return public output after Harnest enriches any declared metadata field."""

    adapter = (
        application.bridge.output_adapter
        if application.bridge is not None
        else None
    )
    adapted = adapter(result) if adapter is not None else result
    if adapted is not result:
        return _adapted_output(adapted)
    if isinstance(result, Mapping):
        if application.output_schema is not None:
            model = validate_runtime_output(
                application.output_schema,
                _structured_output_value(application, result),
                metadata=_langgraph_turn_metadata(result, turn_start=turn_start),
                boundary="model output",
            )
            structured = json_value(model)
            return _visible_value(structured), structured
        return _mapping_output(result)
    if isinstance(result, str):
        return result, result
    return _visible_value(result), json_value(result)


def _structured_output_value(
    application: CompiledApplication, result: Mapping[str, Any]
) -> Any:
    """Select the provider result for agents and the terminal value for graphs."""

    if getattr(application, "kind", "agent") == "graph":
        return result.get("value")
    return result.get("structured_response")


def _langgraph_turn_metadata(result: Any, *, turn_start: int) -> dict[str, Any]:
    """Preserve native current-turn state under an explicit framework namespace."""

    if not isinstance(result, Mapping):
        return {"langgraph": {"result": json_value(result)}}
    native = {
        key: value
        for key, value in result.items()
        if key not in {_TURN_START_KEY, _SESSION_STATE_KEY, _BRANCHES_KEY}
    }
    messages = result.get("messages")
    if isinstance(messages, (list, tuple)):
        # Session history remains durable, while output metadata describes only
        # the turn that produced this result and its framework bookkeeping.
        native["messages"] = messages[turn_start:]
    return {"langgraph": json_value(native)}


def _adapted_output(adapted: Any) -> tuple[str, Any]:
    if isinstance(adapted, str):
        return adapted, adapted
    return _visible_value(adapted), json_value(adapted)


def _mapping_output(result: Mapping[str, Any]) -> tuple[str, Any]:
    structured = json_value(
        {
            key: value
            for key, value in result.items()
            if key not in {"messages", _TURN_START_KEY, _SESSION_STATE_KEY, _BRANCHES_KEY}
        }
    )
    public_result = structured or None
    messages = result.get("messages")
    if isinstance(messages, (list, tuple)) and messages:
        content = _message_text(messages[-1])
        if content:
            return content, public_result
        if public_result is not None:
            return _visible_value(public_result), public_result
        # A reasoning-only AI message is not a customer response. Returning its
        # object representation could leak provider internals and would bypass
        # the neutral runtime's empty-output protection.
        return "", None
    value = result.get("value")
    if value is None:
        return _visible_value(result), json_value(result)
    return (value if isinstance(value, str) else _visible_value(value)), public_result


def _managed_graph_user_state(state: Mapping[str, Any]) -> dict[str, Any]:
    nested = state.get(_SESSION_STATE_KEY)
    if isinstance(nested, Mapping):
        return dict(nested)
    return {
        str(key): value
        for key, value in state.items()
        if key not in _GRAPH_RUNTIME_KEYS
    }


def _managed_graph_internal_state(
    state: Mapping[str, Any], user_state: Mapping[str, Any]
) -> dict[str, Any]:
    internal = {
        key: value for key, value in state.items() if key in _GRAPH_RUNTIME_KEYS
    }
    internal[_SESSION_STATE_KEY] = dict(user_state)
    return internal


@asynccontextmanager
async def _invocation_session(
    store: SessionStore,
    request: InvocationRequest,
    session_id: str,
) -> AsyncIterator[SessionLease]:
    """Acquire or reuse the one invocation lease shared with outer hooks."""

    async with invocation_session_context(
        store,
        framework="langgraph",
        user_id=request.user_id,
        session_id=session_id,
        invocation_id=request.invocation_id,
    ) as lease:
        # This adapter always supplies a portable store, so the helper cannot
        # yield its no-store sentinel at this managed boundary.
        if lease is None:  # pragma: no cover - protected by the store argument
            raise RuntimeError("LangGraph session lease is unavailable")
        yield lease


def _visible_value(value: Any) -> str:
    if isinstance(value, str):
        return value
    return json.dumps(json_value(value), ensure_ascii=False)


def _message_text(message: Any) -> str:
    if not _is_ai_message(message):
        return ""
    content = getattr(message, "content", message)
    if isinstance(content, str):
        return content
    if not isinstance(content, (list, tuple)):
        return ""
    parts = []
    for block in content:
        if not isinstance(block, Mapping):
            continue
        if block.get("type") in {"text", "output_text"} and isinstance(
            block.get("text"), str
        ):
            parts.append(block["text"])
    return "".join(parts)


def _is_ai_message(message: Any) -> bool:
    """Accept AI envelopes and untyped test/provider-compatible message values."""

    return getattr(message, "type", None) in {
        None,
        "ai",
        "AIMessage",
        "AIMessageChunk",
    }


def _message_thinking(message: Any) -> str:
    """Extract provider-emitted reasoning text without exposing signatures or metadata."""

    if not _is_ai_message(message):
        return ""
    content = getattr(message, "content", message)
    parts: list[str] = []
    if isinstance(content, (list, tuple)):
        for block in content:
            text = _reasoning_block_text(block)
            if text:
                parts.append(text)
    if parts:
        return "".join(parts)
    additional = getattr(message, "additional_kwargs", None)
    reasoning = (
        additional.get("reasoning_content")
        if isinstance(additional, Mapping)
        else None
    )
    return reasoning if isinstance(reasoning, str) else ""


def _reasoning_block_text(block: Any) -> str:
    """Project text from a reasoning block and discard provider-only fields."""

    if not isinstance(block, Mapping) or block.get("type") not in {
        "thinking",
        "reasoning",
    }:
        return ""
    for key in ("thinking", "reasoning", "text"):
        value = block.get(key)
        if isinstance(value, str) and value:
            return value
    return ""


def _langgraph_metadata_event(
    message: Any,
    stream_metadata: Any,
    output_policy: OutputPolicy,
    *,
    agent: str | None,
) -> dict[str, Any] | None:
    """Normalize one AI message's reported metadata under the shared model."""

    if not output_policy.includes_event("agent_metadata") or not _is_ai_message(
        message
    ):
        return None
    response = _message_mapping(message, "response_metadata")
    usage_metadata = _message_mapping(message, "usage_metadata")
    additional = _message_mapping(message, "additional_kwargs")
    stream = stream_metadata if isinstance(stream_metadata, Mapping) else {}
    usage = _langgraph_token_usage(usage_metadata, response)
    model = _first_text(
        stream,
        ("ls_model_name", "model_name", "model"),
        response,
        ("model_name", "model", "model_id"),
    )
    provider = _first_text(
        stream,
        ("ls_provider", "model_provider", "provider"),
        response,
        ("model_provider", "provider", "provider_name"),
    )
    finish_reason = _first_text(
        response,
        ("finish_reason", "stop_reason"),
        additional,
        ("finish_reason", "stop_reason"),
    )
    raw = _langgraph_raw_metadata(
        stream, response, usage_metadata, additional, output_policy
    )
    if all(value is None for value in (usage, model, provider, finish_reason, raw)):
        return None
    return AgentMetadata(
        framework="langgraph",
        usage=usage,
        model=model,
        provider=provider,
        finish_reason=finish_reason,
        raw=raw,
    )._as_runtime_event(agent=agent)


def _message_mapping(message: Any, name: str) -> Mapping[str, Any]:
    """Read a LangChain mapping field without accepting arbitrary objects."""

    value = getattr(message, name, None)
    return value if isinstance(value, Mapping) else {}


def _langgraph_token_usage(
    usage_metadata: Mapping[str, Any], response: Mapping[str, Any]
) -> TokenUsage | None:
    """Prefer standardized usage, then recognized response token-usage shapes."""

    if usage := _token_usage_mapping(usage_metadata):
        return usage
    for key in ("token_usage", "usage"):
        candidate = response.get(key)
        if isinstance(candidate, Mapping) and (
            usage := _token_usage_mapping(candidate)
        ):
            return usage
    return _token_usage_mapping(response)


def _token_usage_mapping(value: Mapping[str, Any]) -> TokenUsage | None:
    """Normalize exact integer counts across common LangChain provider aliases."""

    return _reported_token_usage(
        _first_token_count(
            value,
            (
                "input_tokens",
                "prompt_tokens",
                "input_token_count",
                "prompt_token_count",
            ),
        ),
        _first_token_count(
            value,
            (
                "output_tokens",
                "completion_tokens",
                "output_token_count",
                "completion_token_count",
                "candidates_token_count",
            ),
        ),
        _first_token_count(value, ("total_tokens", "total_token_count")),
    )


def _first_token_count(
    source: Mapping[str, Any], names: Sequence[str]
) -> int | None:
    """Return the first exact non-negative integer among compatible aliases."""

    for name in names:
        value = source.get(name)
        if isinstance(value, int) and not isinstance(value, bool) and value >= 0:
            return value
    return None


def _first_text(
    primary: Mapping[str, Any],
    primary_names: Sequence[str],
    secondary: Mapping[str, Any],
    secondary_names: Sequence[str],
) -> str | None:
    """Select the first non-empty provider-reported text label."""

    for source, names in (
        (primary, primary_names),
        (secondary, secondary_names),
    ):
        for name in names:
            value = source.get(name)
            if isinstance(value, str) and value:
                return value
    return None


def _langgraph_raw_metadata(
    stream: Mapping[str, Any],
    response: Mapping[str, Any],
    usage: Mapping[str, Any],
    additional: Mapping[str, Any],
    output_policy: OutputPolicy,
) -> Mapping[str, Any] | None:
    """Namespace native mappings only under the explicit raw-output policy."""

    if output_policy.agent_metadata is not AgentMetadataMode.RAW:
        return None
    raw = {
        name: json_value(dict(value), unsupported="string")
        for name, value in (
            ("stream_metadata", stream),
            ("response_metadata", response),
            ("usage_metadata", usage),
            ("additional_kwargs", additional),
        )
        if value
    }
    return raw or None


async def _reference_safe_message(
    message: Any,
    *,
    store: AssetStore | None,
    scope: AssetScope,
) -> dict[str, Any]:
    """Reduce a native message to replayable fields with no inline media."""

    native = json_value(message)
    if not isinstance(native, Mapping):
        return {"type": "ai", "content": None}
    content = native.get("content")
    sanitized, lease_ids, was_json = _message_transient_value(content)
    if lease_ids:
        content = (
            json.dumps(sanitized, ensure_ascii=False, separators=(",", ":"))
            if was_json
            else sanitized
        )
    if isinstance(content, list):
        content = await _reference_safe_blocks(
            content, store=store, scope=scope
        )
    elif not isinstance(content, str):
        content = None
    safe = {
        "type": native.get("type", "ai"),
        "content": content,
    }
    for key in ("tool_calls", "tool_call_id", "name"):
        if native.get(key) is not None:
            safe[key] = native[key]
    if _private_graph_input(native):
        # Preserve only Harnest's provenance marker, never arbitrary provider metadata.
        safe["additional_kwargs"] = {"_harnest_graph_input": True}
    return safe


async def _reference_safe_blocks(
    content: Sequence[Any],
    *,
    store: AssetStore | None,
    scope: AssetScope,
) -> list[dict[str, Any]]:
    """Keep portable blocks and stage inline provider output when possible."""

    blocks: list[dict[str, Any]] = []
    for value in content:
        if isinstance(value, str):
            blocks.append({"type": "text", "text": value})
            continue
        if not isinstance(value, Mapping):
            continue
        reference = _safe_reference_block(value)
        if reference is not None:
            from ...stored_media import stored_media_marker, stored_media_reference

            durable = stored_media_reference(value)
            if durable is not None:
                # Later turns need the delivery policy; transcripts leave it out.
                reference.update(stored_media_marker(durable.policy))
            blocks.append(reference)
            continue
        inline = _inline_asset(value)
        if inline is not None and store is not None:
            from ...asset_inspection import inspect_asset

            kind, media_type, payload = inline
            metadata, inspected_type = inspect_asset(payload, media_type)
            record = await store.save(
                scope=scope,
                media_type=inspected_type,
                chunks=_single_asset_chunk(payload),
                metadata=metadata,
            )
            blocks.append(
                {
                    "type": kind,
                    "assetId": record.asset_id,
                    "mediaType": record.media_type,
                    "sizeBytes": record.size_bytes,
                }
            )
            continue
        ordinary = _safe_ordinary_block(value)
        if ordinary is not None:
            blocks.append(ordinary)
    return blocks


async def _single_asset_chunk(payload: bytes) -> AsyncIterator[bytes]:
    """Expose decoded model output through the store's streaming contract."""

    yield payload


def _safe_reference_block(value: Mapping[str, Any]) -> dict[str, Any] | None:
    """Canonicalize one Harnest reference and discard provider-only fields."""

    asset_id = value.get("assetId") or value.get("asset_id")
    if not isinstance(asset_id, str):
        return None
    kind = str(value.get("type") or "asset")
    if kind not in {"asset", "image", "audio", "video", "file"}:
        return None
    result: dict[str, Any] = {"type": kind, "assetId": asset_id}
    aliases = {
        "store": ("store",),
        "mediaType": ("mediaType", "media_type", "mime_type"),
        "sizeBytes": ("sizeBytes", "size_bytes"),
        "width": ("width",),
        "height": ("height",),
        "durationSeconds": ("durationSeconds", "duration_seconds"),
        "frameCount": ("frameCount", "frame_count"),
        "pageCount": ("pageCount", "page_count"),
        "sampleRateHz": ("sampleRateHz", "sample_rate_hz"),
        "channels": ("channels", "channel_count"),
    }
    for target, sources in aliases.items():
        selected = next(
            (
                value.get(source)
                for source in sources
                if value.get(source) is not None
            ),
            None,
        )
        if selected is not None:
            result[target] = selected
    return result


def _inline_asset(value: Mapping[str, Any]) -> tuple[str, str, bytes] | None:
    """Decode supported inline provider media without accepting remote URLs."""

    kind = _inline_asset_kind(value.get("type"))
    if kind is None:
        return None
    encoded, media_type = _inline_asset_encoding(value)
    if not isinstance(encoded, str) or not isinstance(media_type, str):
        return None
    payload = _decoded_base64(encoded)
    return None if payload is None else (kind, media_type, payload)


def _inline_asset_kind(value: Any) -> str | None:
    """Normalize the legacy image-url spelling without accepting other blocks."""

    kind = str(value or "")
    if kind == "image_url":
        return "image"
    return kind if kind in {"image", "audio", "video", "file"} else None


def _inline_asset_encoding(value: Mapping[str, Any]) -> tuple[Any, Any]:
    """Extract encoded bytes and MIME type from supported provider shapes."""

    source = value.get("source")
    encoded = value.get("base64")
    media_type = value.get("mime_type") or value.get("media_type")
    if isinstance(source, Mapping) and source.get("type") == "base64":
        encoded = source.get("data")
        media_type = source.get("media_type") or media_type
    url = _content_url(value)
    if isinstance(url, str) and url.startswith("data:"):
        media_type, encoded = _data_url_parts(url)
    return encoded, media_type


def _decoded_base64(value: str) -> bytes | None:
    """Decode strict base64 while treating malformed provider output as unsafe."""

    try:
        return base64.b64decode(value, validate=True)
    except (binascii.Error, ValueError):
        return None


def _content_url(value: Mapping[str, Any]) -> Any:
    """Read direct and legacy nested URL fields without following them."""

    nested = value.get("image_url")
    if isinstance(nested, Mapping):
        return nested.get("url")
    return value.get("url")


def _data_url_parts(value: str) -> tuple[str | None, str | None]:
    """Split a base64 data URL while rejecting non-base64 payloads."""

    header, separator, encoded = value.partition(",")
    if not separator or not header.endswith(";base64"):
        return None, None
    media_type = header.removeprefix("data:").removesuffix(";base64")
    return media_type or None, encoded


def _safe_ordinary_block(value: Mapping[str, Any]) -> dict[str, Any] | None:
    """Retain portable text/data while dropping opaque provider annotations."""

    kind = value.get("type")
    if kind in {"text", "output_text"} and isinstance(value.get("text"), str):
        return {"type": "text", "text": value["text"]}
    if kind == "data" and "value" in value:
        try:
            json.dumps(value["value"], allow_nan=False)
        except (TypeError, ValueError, OverflowError):
            return None
        return {"type": "data", "value": value["value"]}
    return None


def _langgraph_session_messages(record: SessionRecord) -> list[SessionMessage]:
    """Project stored messages without exposing native inline/provider data."""

    native_messages = record.state.get("messages")
    if not isinstance(native_messages, (list, tuple)):
        return []
    messages: list[SessionMessage] = []
    for index, message in enumerate(native_messages):
        native = json_value(message)
        if not isinstance(native, Mapping) or _private_graph_input(native):
            continue
        role = _langgraph_message_role(native)
        messages.append(
            SessionMessage(
                # Native IDs can encode provider-side references. Public
                # transcript identity is stable within the Harnest session.
                id=f"{record.id}:{index}",
                role=role,
                content=_langgraph_message_content(native, role=role),
                created_at=_langgraph_message_created_at(native),
                metadata={"langgraph": _langgraph_message_metadata(native)},
            )
        )
    return messages


def _private_graph_input(message: Mapping[str, Any]) -> bool:
    """Keep predecessor values available to models without publishing fake user turns."""
    extra = message.get("additional_kwargs")
    return isinstance(extra, Mapping) and extra.get("_harnest_graph_input") is True


def _langgraph_message_role(message: Mapping[str, Any]) -> str:
    """Map LangChain message types onto the portable transcript roles."""

    message_type = message.get("type")
    return {
        "human": "user",
        "ai": "assistant",
        "tool": "tool",
        "system": "system",
    }.get(str(message_type), "assistant")


def _langgraph_message_content(message: Mapping[str, Any], *, role: str) -> Any:
    """Expose text compatibly or ordered portable reference-only blocks."""

    content = message.get("content")
    if isinstance(content, str):
        try:
            parsed = json.loads(content)
        except (TypeError, ValueError):
            return content
        from ...stored_media import sanitize_stored_media
        from ...transient_media import sanitize_transient_media

        safe = sanitize_stored_media(sanitize_transient_media(parsed)[0])
        return json.dumps(safe, ensure_ascii=False, separators=(",", ":"))
    if content is None:
        return content
    if not isinstance(content, list):
        return content
    blocks = _portable_history_blocks(content)
    if _only_text_blocks(blocks):
        return "".join(str(block["text"]) for block in blocks)
    if blocks:
        return blocks
    return None if role != "tool" else []


def _portable_history_blocks(content: Sequence[Any]) -> list[dict[str, Any]]:
    """Drop native annotations and retain portable ordered content blocks."""

    blocks: list[dict[str, Any]] = []
    for value in content:
        if not isinstance(value, Mapping):
            continue
        safe = _safe_reference_block(value) or _safe_ordinary_block(value)
        if safe is not None:
            blocks.append(safe)
    return blocks


def _only_text_blocks(blocks: Sequence[Mapping[str, Any]]) -> bool:
    """Preserve the historical string shape for text-only messages."""

    return bool(blocks) and all(block.get("type") == "text" for block in blocks)


def _langgraph_message_metadata(message: Mapping[str, Any]) -> dict[str, Any]:
    """Keep only low-risk framework identity outside portable message content."""

    metadata = {"type": str(message.get("type") or "ai")}
    if isinstance(message.get("name"), str):
        metadata["name"] = message["name"]
    return metadata


def _langgraph_message_created_at(message: Mapping[str, Any]) -> str | None:
    """Use a native textual timestamp when a message implementation supplies one."""

    for key in ("createdAt", "created_at", "timestamp"):
        value = message.get(key)
        if isinstance(value, str):
            return value
    return None


def _message_tool_events(message: Any) -> list[dict[str, Any]]:
    """Preserve native tool errors even when their result is ordinary text."""

    events = []
    for call in getattr(message, "tool_calls", ()) or ():
        if isinstance(call, Mapping):
            events.append(
                {
                    "type": "tool_call",
                    "id": call.get("id"),
                    "name": call.get("name"),
                    "arguments": json_value(call.get("args", {})),
                }
            )
    if getattr(message, "type", None) == "tool":
        result = json_value(getattr(message, "content", None))
        sanitized, lease_ids, was_json = _message_transient_value(result)
        from ...stored_media import sanitize_stored_media

        sanitized = sanitize_stored_media(sanitized)
        if was_json:
            result = (
                json.dumps(sanitized, ensure_ascii=False, separators=(",", ":"))
            )
        elif lease_ids or sanitized != result:
            result = sanitized
        events.append(
            {
                "type": "tool_result",
                "id": getattr(message, "tool_call_id", None),
                **({"status": "error"} if getattr(message, "status", None) == "error" else {}),
                "name": getattr(message, "name", None),
                "result": result,
            }
        )
    return events


def _tool_events(
    result: Any, *, turn_start: int = 0
) -> list[dict[str, Any]]:
    """Return tool activity from the current turn without replaying session history."""

    if not isinstance(result, Mapping):
        return []
    messages = result.get("messages")
    if not isinstance(messages, (list, tuple)):
        return []
    events = []
    for message in _current_turn_messages(messages, turn_start=turn_start):
        events.extend(_message_tool_events(message))
    return events


def _result_events(
    result: Any,
    text_value: str,
    public_result: Any,
    output_policy: OutputPolicy,
    *,
    turn_start: int,
) -> list[dict[str, Any]]:
    """Project one invocation using the same policy as the streaming boundary."""

    if output_policy.subagent_messages:
        events = _included_message_events(
            result, turn_start=turn_start, output_policy=output_policy
        )
    else:
        events = _turn_activity_events(
            result, turn_start=turn_start, output_policy=output_policy
        )
    if text_value and not _events_end_with_text(events, text_value):
        event = _with_langgraph_agent(
            {"type": "message", "role": "assistant", "text": text_value},
            _last_turn_agent(result, turn_start=turn_start),
        )
        _insert_final_message(events, event)
    if public_result is not None:
        events.append(
            {
                "type": "graph_output",
                "output": public_result,
                "result": public_result,
            }
        )
    return events


def _included_message_events(
    result: Any, *, turn_start: int, output_policy: OutputPolicy
) -> list[dict[str, Any]]:
    """Expose current-turn activity and narration without replaying session history."""

    return _turn_message_events(
        result,
        turn_start=turn_start,
        include_messages=True,
        output_policy=output_policy,
    )


def _turn_activity_events(
    result: Any, *, turn_start: int, output_policy: OutputPolicy
) -> list[dict[str, Any]]:
    """Collect reasoning and tools from only the current non-streaming graph turn."""

    return _turn_message_events(
        result,
        turn_start=turn_start,
        include_messages=False,
        output_policy=output_policy,
    )


def _turn_message_events(
    result: Any,
    *,
    turn_start: int,
    include_messages: bool,
    output_policy: OutputPolicy,
) -> list[dict[str, Any]]:
    """Project public current-turn events and bounded named-agent lifecycles."""

    if not isinstance(result, Mapping):
        return []
    messages = result.get("messages")
    if not isinstance(messages, (list, tuple)):
        return []
    events: list[dict[str, Any]] = []
    active_agents: list[str] = []
    for message in _current_turn_messages(messages, turn_start=turn_start):
        agent = _langgraph_agent(message, {})
        if agent is not None and agent not in active_agents:
            active_agents.append(agent)
            events.append(_langgraph_activity(agent, "started"))
        events.extend(
            _langgraph_message_items(
                message,
                agent,
                include_message=include_messages,
                output_policy=output_policy,
            )
        )
    events.extend(
        _langgraph_activity(agent, "completed") for agent in active_agents
    )
    return events


def _turn_metadata_events(
    result: Any, *, turn_start: int, output_policy: OutputPolicy
) -> list[dict[str, Any]]:
    """Project final-state metadata when a target omits message stream events."""

    if not isinstance(result, Mapping):
        return []
    messages = result.get("messages")
    if not isinstance(messages, (list, tuple)):
        return []
    events: list[dict[str, Any]] = []
    for message in _current_turn_messages(messages, turn_start=turn_start):
        event = _langgraph_metadata_event(
            message,
            {},
            output_policy,
            agent=_langgraph_agent(message, {}),
        )
        if event is not None:
            events.append(event)
    return events


def _langgraph_message_items(
    message: Any,
    agent: str | None,
    *,
    include_message: bool,
    include_tools: bool = True,
    output_policy: OutputPolicy | None = None,
    include_thinking: bool | None = None,
) -> list[dict[str, Any]]:
    """Project public reasoning, optional narration, and tool activity from a message."""

    events: list[dict[str, Any]] = []
    thinking = _message_thinking(message)
    if thinking and _thinking_is_visible(output_policy, include_thinking):
        events.append(
            _with_langgraph_agent({"type": "thinking", "text": thinking}, agent)
        )
    content = _message_text(message) if include_message else ""
    if content:
        events.append(
            _with_langgraph_agent(
                {"type": "message", "role": "assistant", "text": content}, agent
            )
        )
    if _tool_activity_is_visible(output_policy, include_tools):
        events.extend(
            _with_langgraph_agent(event, agent)
            for event in _message_tool_events(message)
        )
    if output_policy is not None:
        metadata = _langgraph_metadata_event(
            message, {}, output_policy, agent=agent
        )
        if metadata is not None:
            events.append(metadata)
    return events


def _tool_activity_is_visible(
    output_policy: OutputPolicy | None, include_tools: bool
) -> bool:
    """Honor internal tool selection without weakening an application policy."""

    return include_tools and (
        output_policy is None or output_policy.includes_event("tool_call")
    )


def _thinking_is_visible(
    output_policy: OutputPolicy | None, override: bool | None
) -> bool:
    """Resolve the internal stream override without weakening the public default."""

    if override is not None:
        return override
    return output_policy is not None and output_policy.includes_event("thinking")


def _current_turn_messages(
    messages: Sequence[Any], *, turn_start: int
) -> Sequence[Any]:
    """Slice native history while tolerating advanced targets that return deltas."""

    if turn_start <= 0 or turn_start > len(messages):
        return messages
    preceding_type = getattr(messages[turn_start - 1], "type", None)
    # Managed LangGraph results retain the authored human message at the turn
    # boundary. Advanced targets may instead return only their output delta.
    return messages[turn_start:] if preceding_type in {"human", "user"} else messages


def _last_turn_agent(result: Any, *, turn_start: int) -> str | None:
    """Find the agent responsible for a non-streaming turn's canonical reply."""

    if not isinstance(result, Mapping):
        return None
    messages = result.get("messages")
    if not isinstance(messages, (list, tuple)):
        return None
    current = _current_turn_messages(messages, turn_start=turn_start)
    return _langgraph_agent(current[-1], {}) if current else None


def _insert_final_message(
    events: list[dict[str, Any]], event: dict[str, Any]
) -> None:
    """Place a canonical reply before its metadata and lifecycle completion."""

    index = len(events)
    while (
        index
        and (
            events[index - 1].get("type") == "agent_metadata"
            or (
                events[index - 1].get("type") == "agent_activity"
                and events[index - 1].get("activity") == "completed"
            )
        )
    ):
        index -= 1
    events.insert(index, event)


def _events_end_with_text(events: Sequence[Mapping[str, Any]], text: str) -> bool:
    """Avoid duplicating a canonical reply already present in included output."""

    for event in reversed(events):
        if event.get("type") == "message":
            return event.get("text") == text
    return False


def _result_text(events: Sequence[Mapping[str, Any]], *, fallback: str) -> str:
    """Build response text only from messages selected for public output."""

    text = "".join(
        str(event.get("text", ""))
        for event in events
        if event.get("type") == "message"
    )
    return text or fallback


def _message_count(graph_input: Any) -> int:
    """Locate the current turn without assuming an advanced adapter shape."""

    if not isinstance(graph_input, Mapping):
        return 0
    messages = graph_input.get("messages")
    return len(messages) if isinstance(messages, (list, tuple)) else 0


def _event_identity(event: Mapping[str, Any]) -> tuple[Any, ...]:
    portable = {key: value for key, value in event.items() if key != "agent"}
    return (
        event.get("type"),
        event.get("id"),
        event.get("name"),
        json.dumps(json_value(portable), sort_keys=True, ensure_ascii=False),
    )


def _stream_item(item: Any) -> tuple[str, Any]:
    if isinstance(item, tuple) and len(item) == 2 and item[0] in {
        "messages",
        "tasks",
        "values",
    }:
        return item[0], item[1]
    # A target may ignore the requested multi-mode stream and yield values only.
    return "values", item


__all__ = ["LangGraphRuntimeDriver"]

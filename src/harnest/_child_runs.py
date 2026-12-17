"""Own private framework runs for nested durable agents and graphs at any depth."""

from __future__ import annotations

import asyncio
from collections.abc import AsyncIterator, Mapping
from contextlib import asynccontextmanager
from dataclasses import replace
import json
from typing import Any
import uuid

from . import context
from ._child_sessions import ChildCheckpoints, ChildSessions
from ._durability_records import DurableRecords
from ._journal import current, lowering_policy
from ._wake import Parked, timer_kind
from ._record_checkpoints import digest
from ._runtime_events import Subscription
from ._tool_call import tool_call_scope
from .durability import durability_tier
from .agent import _AdvancedAgentDefinition
from .agent_principal import active_agent_principal
from .checkpoint import RecordStore, RunScope, get_durable_run_result
from .context_session import invocation_session_context
from .frameworks.base import RuntimeSessions
from .frameworks.registry import get_framework
from .graph import Graph
from .runtime_contract import InvocationRequest, InvocationResult
from .runtime_run_ownership import RunOwnershipRuntimeDriver, RunRecovery
from .runtime_session import StorageRuntimeDriver


def _bind_target(
    app: Any, definition: Any, adapter: Any, checkpoints: RecordStore
) -> tuple[str, dict[str, Any]]:
    """Lower the declared component with its own saver and framework extensions."""
    if isinstance(definition, _AdvancedAgentDefinition):
        from .bundle import _prepare_advanced

        advanced = adapter.validate_advanced(definition, fallback_name="subagent")
        advanced = adapter.attach_advanced_extensions(advanced, app.framework_extensions)
        advanced = _prepare_advanced(advanced, framework=app.framework, provider=checkpoints)
        return advanced.name, dict(
            mode="advanced",
            kind="advanced",
            bridge=definition,
            managed_definition=None,
            target=advanced.target,
            framework_app=advanced.framework_app,
            framework_checkpointer=None,
        )

    saver = adapter.managed_checkpointer(checkpoints)
    extensions = app.framework_extensions
    if definition.journal_models and not app.journal_models:
        from .model_hooks import portable_model_extension

        if portable_model_extension(app.lifecycle_extensions, framework=app.framework) is None:
            extensions = (
                *extensions,
                portable_model_extension((), framework=app.framework, journal=True),
            )
    with lowering_policy(True):
        target = adapter.lower_managed(
            definition, framework_extensions=extensions, checkpointer=saver
        )
        native = adapter.wrap_managed(target, framework_extensions=extensions)
    return definition.name, dict(
        kind="graph" if isinstance(definition, Graph) else "agent",
        managed_definition=definition,
        target=target,
        framework_app=native,
        framework_checkpointer=saver,
    )


class ChildRuns:
    """Index driver ownership by deployed path, independent of the root's run policy."""

    def __init__(self, application: Any) -> None:
        """Borrow a single lifecycle provider across all descendants."""
        self.application = application
        self.drivers: dict[str, RunOwnershipRuntimeDriver] = {}
        self.lifecycle: Any = None
        self.group = "child." + digest(application.name, application.framework)[:48]
        self._recovery: RunRecovery | None = None
        self.records: DurableRecords | None = None
        self._opened: Any = None
        self._lock = asyncio.Lock()

    async def start(self, lifecycle: Any) -> None:
        """Recover pending runtime children even when no parent turn is submitted."""
        if self.lifecycle is not None:
            return
        self.lifecycle = lifecycle
        app = self.application
        if app._child_definitions:
            await self._storage()
            for path, target in app._child_definitions.items():
                await self._add(path, target.lowered)
            self._watch()
        elif self._can_resume():
            records = await self._storage()
            for kind in (self.group, timer_kind(self.group, False)):
                if (await records.list_records(kind, "", limit=1)).records:
                    self._watch()
                    break

    def _can_resume(self) -> bool:
        """Skip startup queries for ephemeral, empty or non-leasing stores."""
        app = self.application
        store = app._configured_durability
        if not app._restart_storage or durability_tier(store) < 2:
            return False
        return getattr(store, "_may_have_records", lambda: True)()

    async def _storage(self) -> DurableRecords:
        """Open a dormant provider once if a runtime child is the first opt-in."""
        async with self._lock:
            if self.records is None:
                app = self.application
                store = app.durability_store
                if store is None and app._restart_storage:
                    store = app._configured_durability
                    if not any(store is item for item in app.storage_registry.owned_resources()):
                        self._opened = store
                        await store.start()
                if store is None:
                    self.records = app._marked_calls(create=True).records
                else:
                    self.records = DurableRecords(store, codec=app.durability_codec)
                    if app.durability_store is None:
                        # A deployment without marked tools may still delete older calls.
                        from ._session_cleanup import link_history

                        link_history(app, self.records)
            return self.records

    def _watch(self) -> None:
        """Share one queue for static and dynamic children across the application."""
        if self._recovery is None:
            self.application._marked_calls(create=True)
            self._recovery = RunRecovery(tuple(self.drivers.values()), children=self)
            self._recovery.start()

    async def _add(self, path: str, definition: Any, config: Any = None) -> None:
        """Register the live driver before any turn can persist a wait."""
        driver = self._driver(path, definition, config)
        try:
            await driver.start()
        except BaseException:
            await driver.close()
            raise
        self.drivers[path] = driver
        if self._recovery:
            self._recovery.owners[driver._application_id] = driver

    async def remove(self, path: str) -> None:
        """Bound live dynamic driver lifetime to the owning SubAgent handle."""
        driver = self.drivers.pop(path, None)
        if driver:
            if self._recovery:
                self._recovery.owners.pop(driver._application_id, None)
            await driver.close()

    @asynccontextmanager
    async def restore(self, data: dict[str, Any]) -> AsyncIterator[RunOwnershipRuntimeDriver]:
        """Rebuild a claimed child under its original private checkpoint identity."""
        from ._child_config import restore
        from ._child_definitions import runtime_parent

        config = data["child"]
        definition = restore(config, self.application._child_bindings)
        driver = self._driver(_runtime_path(config), runtime_parent(definition), config)
        try:
            if driver._application_id != data["application_id"]:
                raise ValueError("Durable SubAgent identity mismatch")
            await driver.start()
            yield driver
        finally:
            await driver.close()

    async def close(self) -> None:
        """Stop recovery before the root releases credentials and shared storage."""
        if self._recovery is not None:
            await self._recovery.close()
            self._recovery = None
        drivers, self.drivers = self.drivers, {}
        self.lifecycle = None
        await asyncio.gather(*(driver.close() for driver in drivers.values()))
        if self._opened is not None:
            await self._opened.close()
            self._opened = None
        self.records = None

    def _driver(self, path: str, definition: Any, config: Any = None) -> RunOwnershipRuntimeDriver:
        """Give each declaration a private saver while pooling recovery by application."""
        app = self.application
        records = self.records
        assert records is not None
        sessions = ChildSessions(records, definition.seconds)
        checkpoints = ChildCheckpoints(records)
        checkpoints._retention = definition.seconds
        checkpoints._timer_scope = self.group
        adapter = get_framework(app.framework)
        name, binding = _bind_target(app, definition, adapter, checkpoints)
        key = digest(app.name, app.framework, path, name, type(definition).__name__)
        child = replace(
            app,
            name="child_" + key[:40],
            **binding,
            _child_definitions={},
            checkpointer=checkpoints,
            session_store=sessions,
            _child_group=self.group,
            _child_config=config,
            _parent_application_id=app.name,
            durability_store=records.store,
            tasks=(),
            crons=(),
            task_store=None,
            cron_store=None,
            extensions=(),
            http_routes=(),
            input_schema=getattr(definition, "input_schema", None),
            output_schema=getattr(definition, "output_schema", None),
            journal_tools=definition.journal_tools,
            journal_models=definition.journal_models,
            retention_seconds=definition.seconds,
            recovery_max_attempts=definition.max_attempts,
            recovery_lease_seconds=definition.lease_seconds,
        )
        backend = adapter.create_runtime_driver(
            child,
            card=None,
            extra_endpoints=None,
            sessions=RuntimeSessions(),
            extension_manager=None,
        )
        # Only the private stores enter this wrapper. The parent owns every
        # shared resource, including the pool borrowed by RecordStore.
        storage = StorageRuntimeDriver(
            backend,
            store=sessions,
            checkpoint_provider=checkpoints,
            output_policy=app.output_policy,
        )
        pipeline = _ChildInvocation(self.lifecycle, storage, name, sessions)
        return RunOwnershipRuntimeDriver(pipeline, child, run_kind=self.group)

    async def invoke(
        self,
        path: str,
        value: Any,
        state: Mapping[str, Any],
        *,
        session_id: str | None = None,
    ) -> InvocationResult:
        """Reuse a completed child on parent replay, or start its independent run."""
        caller = context.current()
        driver = self.drivers[path]
        parent = current()
        # Ordinary callers leave no persisted parent identity or replay counter.
        position = parent.position("child_run", path) if parent else uuid.uuid4().hex
        identity = digest(driver.info.id, caller.user_id, position)
        session = session_id or "sub_" + identity
        request = InvocationRequest(
            value,
            caller.user_id,
            session,
            identity,
            caller.metadata,
            {},
            transport="subagent",
            agent_principal=active_agent_principal(),
        )
        scope = RunScope(driver.info.id, caller.user_id, session, identity)
        store = driver._checkpoints
        if await store.get_run(scope=scope) is None:
            if await driver.get_session(session_id=session, user_id=caller.user_id) is None:
                await driver.create_session(session_id=session, user_id=caller.user_id, state=state)
            try:
                return await driver.invoke(request)
            except Parked:
                # The child owns its timer. The live caller can still receive the
                # result, but a replacement process never needs the parent's stack.
                pass
        return await _join(store, scope)

    async def node(self, path: str, value: Any, state: Mapping[str, Any]) -> Any:
        """Forward only authored state changes and portable output across the child boundary."""
        from .graph import Event

        result = await self.invoke(path, value, state)
        driver = self.drivers[path]
        session = await driver.get_session(
            session_id=result.session_id, user_id=context.current().user_id
        )
        # The framework's public projection strips private messages and checkpoints.
        delta = (
            {k: v for k, v in session.state.items() if k not in state or v != state[k]}
            if session
            else {}
        )
        definition = self.application._child_definitions[path].original
        adapter = get_framework(self.application.framework)
        output, route = adapter.child_output(definition, result)
        return Event(output=output, message=result.text or None, route=route, state_delta=delta)


class ChildHandle:
    """Let a runtime SubAgent own a conversation while the application owns recovery."""

    def __init__(self, runs: ChildRuns, path: str, *, private: bool = False) -> None:
        """Use a stable conversation on replay, even across multiple subagent turns."""
        self.runs = runs
        self.path = path
        self.private = private
        # RuntimeDriver is structurally checked without dynamic attribute lookup.
        driver = runs.drivers[path]
        self.info = driver.info
        self.create_session = driver.create_session
        self.get_session = driver.get_session
        self.list_sessions = driver.list_sessions
        self.get_session_messages = driver.get_session_messages
        self.update_session = driver.update_session
        self.delete_session = driver.delete_session
        self.stream = driver.stream
        parent = current()
        self._replay_session = (
            "sub_" + digest(parent.position("conversation", path)) if parent else None
        )

    async def invoke(self, request: InvocationRequest) -> InvocationResult:
        """Address this turn independently from the caller and other conversations."""
        return await self.runs.invoke(self.path, request.input, {}, session_id=request.session_id)

    async def close(self) -> None:
        """Release a dynamic driver while leaving static declarations available."""
        if self.private:
            await self.runs.remove(self.path)


def _runtime_path(config: dict[str, Any]) -> str:
    """Make a changed configuration unable to claim another agent's checkpoint."""
    return "/runtime/" + digest(json.dumps(config, sort_keys=True, separators=(",", ":")))


async def open_child(host: Any, definition: Any) -> ChildHandle:
    """Save the resolved declaration on the turn's lease and any parked timer."""
    from ._child_config import snapshot
    from ._child_definitions import runtime_parent

    app = host._application
    for path, target in app._child_definitions.items():
        if target.original is definition:
            return ChildHandle(host.children, path)
    if app._restart_storage and durability_tier(app._configured_durability) < 2:
        from ._subagent import SubAgentError

        raise SubAgentError("SubAgent recovery requires a tier 2 durability store")
    config = snapshot(definition, app._child_bindings) if app._restart_storage else None
    parent = current()
    key = parent.position("subagent", definition.name) if parent else uuid.uuid4().hex
    if config is not None:
        config["key"] = key
    path = _runtime_path(config) if config is not None else "/inline/" + key
    runs = host.children
    if runs is None:
        runs = ChildRuns(app)
        object.__setattr__(app, "_child_runs", runs)
        runs.lifecycle = host.lifecycle
    await runs._storage()
    await runs._add(path, runtime_parent(definition), config)
    runs._watch()
    return ChildHandle(runs, path, private=True)


async def _join(store: RecordStore, scope: RunScope) -> InvocationResult:
    """Wait for the original owner instead of resubmitting an interrupted child."""
    # Subscribe before reading to avoid racing the final commit. The bounded
    # recheck also covers recovery by another replica sharing the same store.
    with Subscription(store._records_api.store, ("child", scope.run_id)) as changes:
        while True:
            run = await store.get_run(scope=scope)
            if run is None or run.status in {"failed", "cancelled"}:
                raise RuntimeError("durable child did not complete")
            if run.status == "completed":
                result = await get_durable_run_result(store, scope=scope)
                if result is None:
                    raise RuntimeError("durable child result unavailable")
                return InvocationResult(
                    result.text, (), result.result, scope.session_id, result.metadata
                )
            await changes.wait()


class _ChildInvocation:
    """Bind a live caller's authority or rebuild it from the saved request on recovery."""

    def __init__(self, lifecycle: Any, driver: Any, name: str, sessions: ChildSessions) -> None:
        self.lifecycle = lifecycle
        self.driver = driver
        self.name = name
        self.sessions = sessions

    def __getattr__(self, name: str) -> Any:
        """Delegate the session and lifecycle contract to the private driver."""
        return getattr(self.driver, name)

    async def invoke(self, request: InvocationRequest) -> InvocationResult:
        """Isolate native call IDs, private session writes and nested agent identity."""
        async with self._scope(request):
            with tool_call_scope(None), context.activate_agent_scope(self.name):
                return await self.driver.invoke(request)

    @asynccontextmanager
    async def _scope(self, request: InvocationRequest) -> AsyncIterator[None]:
        """Recovery workers have no caller and must acquire fresh resources and grants."""
        caller = context.optional_active_context()
        if caller is None:
            async with self.lifecycle.framework_invocation_context(
                request, session_store=self.sessions
            ):
                yield
            return
        # Runtime SubAgent.run already derived this session's identity.
        child = (
            caller
            if caller.session_id == request.session_id
            else context.derive_agent_context(caller, agent_name=self.name)
        )
        child = replace(child, session_id=request.session_id, invocation_id=request.invocation_id)
        with context.activate_context(child):
            async with invocation_session_context(
                self.sessions,
                framework=child.framework,
                user_id=request.user_id,
                session_id=request.session_id,
                invocation_id=request.invocation_id,
            ):
                yield

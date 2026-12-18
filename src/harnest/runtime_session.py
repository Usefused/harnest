"""Runtime ownership for lifecycle-created storage resources."""

from __future__ import annotations

from ._exception_notes import merge_cleanup_failure as _merge_cleanup_failure

import asyncio
from contextlib import contextmanager
import contextvars
from contextvars import ContextVar
import time
from typing import TYPE_CHECKING, Any, AsyncIterator, Callable, Iterator, Mapping, Sequence

from .logging import get_logger
from .output import OutputPolicy
from .runtime_contract import (
    AgentInfo,
    InvocationRequest,
    InvocationResult,
    RuntimeDriver,
    RuntimeEvent,
    SessionMessage,
    SessionRecord,
)
from .session import (
    SessionStore,
    _forward_create_session,
    _forward_list_sessions,
    _forward_update_session,
)
from .storage_registry import StorageRegistry, _unique_by_identity as _unique_resources

if TYPE_CHECKING:
    from .checkpoint import HarnestStore, RunScope


_AUDIT = get_logger("session.reaper")
_SESSION_REAP_LIMIT = 500
_DURABLE_COMPLETION_OWNER: ContextVar[str | None] = ContextVar(
    "harnest_durable_completion_owner", default=None
)


class StorageRuntimeDriver(RuntimeDriver):
    """Start and close session/checkpoint resources around a runtime driver."""

    def __init__(
        self,
        driver: RuntimeDriver,
        store: SessionStore | None = None,
        checkpoint_provider: Any | None = None,
        asset_store: Any | None = None,
        *asset_stores: Any,
        storage_registry: StorageRegistry | None = None,
        output_policy: OutputPolicy | None = None,
    ) -> None:
        """Deduplicate shared resources so each is started and closed once."""

        self._driver = driver
        legacy = (store, checkpoint_provider, asset_store, *asset_stores)
        if storage_registry is not None and any(item is not None for item in legacy):
            raise ValueError("storage_registry cannot be combined with legacy resources")
        self._registry = storage_registry
        self._resources = (
            storage_registry.owned_resources()
            if storage_registry is not None
            else _unique_resources(*legacy)
        )
        self._checkpoint_store = _harnest_checkpoint_store(
            store, checkpoint_provider, storage_registry
        )
        self._session_store = (
            storage_registry.sessions if storage_registry is not None else store
        )
        self._output_policy = output_policy or OutputPolicy()
        if not isinstance(self._output_policy, OutputPolicy):
            raise TypeError("output_policy must be OutputPolicy")
        self._start_lock = asyncio.Lock()
        self._started = False
        self._start_failed = False
        self._closed = False
        self._entered_resources: list[Any] = []
        self._reaper: asyncio.Task[None] | None = None
        self._expiry_listener: Callable[[], None] | None = None

    @property
    def info(self) -> AgentInfo:
        return self._driver.info

    async def _start(self) -> None:
        """Start shared storage once before either session or invocation traffic."""

        self._require_startable()
        async with self._start_lock:
            self._require_startable()
            if self._started:
                return
            try:
                for resource in self._resources:
                    # A start hook may acquire a connection before it raises.
                    # Enter ownership before awaiting so partial initialization
                    # receives exactly one matching close attempt.
                    self._entered_resources.append(resource)
                    await self._start_resource(resource)
            except BaseException as failure:
                self._start_failed = True
                resources = self._take_entered_resources()
                cleanup = await _close_resources(resources)
                _merge_cleanup_failure(
                    failure, cleanup, label="storage startup"
                )
                raise
            self._started = True

    async def _start_resource(self, resource: Any) -> None:
        """Only open record storage when the same provider owns an execution role."""
        from ._durability_delegate import DurabilityDelegate, start_sessions_only

        registry = self._registry
        if (
            registry is not None and resource is registry.sessions
            and resource is not registry.checkpoints and resource is not registry.durability
            and isinstance(resource, DurabilityDelegate)
        ):
            await start_sessions_only(resource)
        else:
            await resource.start()

    def _require_startable(self) -> None:
        """Reject reuse after close or a transactionally unwound startup."""

        if self._closed:
            raise RuntimeError("storage runtime is closed")
        if self._start_failed:
            raise RuntimeError("storage runtime failed to start")

    def _take_entered_resources(self) -> tuple[Any, ...]:
        """Transfer cleanup ownership so no resource can be closed twice."""

        resources = tuple(self._entered_resources)
        self._entered_resources.clear()
        return resources

    async def start_owned_resources(self) -> None:
        """Let an outer lifecycle wrapper establish storage before its hooks run."""

        await self._start()

    async def start(self) -> None:
        """Start storage first, launch any session reaper, then enter wrapped runtime stages."""

        await self._start()
        self._ensure_reaper()
        starter = getattr(self._driver, "start", None)
        if callable(starter):
            await starter()

    def _ensure_reaper(self, *, force: bool = False) -> None:
        """Launch one isolated background reaper task when expiring sessions require cleanup."""

        # Avoid starting a reaper after close or duplicating an already running task.
        if self._closed or self._reaper is not None:
            return
        store = self._session_store
        # Only stores declaring reap_expired participate in background expiration cleanup.
        if store is None or not callable(getattr(store, "reap_expired", None)):
            return
        # Defer spawning a task for local stores until an expiring session or default TTL exists.
        if not force and not _store_needs_eager_reaper(store):
            self._attach_expiry_listener(store)
            return
        # Run in an empty Context so no caller credentials or request ContextVars leak.
        self._reaper = asyncio.create_task(
            _reap_sessions_forever(store),
            context=contextvars.Context(),
        )

    def _attach_expiry_listener(self, store: Any) -> None:
        """Subscribe once to local expiry scheduling so the reaper starts on first TTL write."""

        register = getattr(store, "_add_expiry_listener", None)
        if not callable(register) or self._expiry_listener is not None:
            return

        def _on_expiry() -> None:
            """Start the background reaper lazily once an expiring local session is created."""
            self._ensure_reaper(force=True)

        self._expiry_listener = _on_expiry
        register(_on_expiry)

    def _detach_expiry_listener(self) -> None:
        """Remove any registered local expiry callback during driver shutdown."""

        listener, self._expiry_listener = self._expiry_listener, None
        unregister = getattr(self._session_store, "_remove_expiry_listener", None)
        if listener is not None and callable(unregister):
            unregister(listener)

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
        """Start storage and reaper before forwarding session creation."""

        await self.start()
        return await _forward_create_session(
            self._driver,
            session_id=session_id,
            user_id=user_id,
            state=state,
            ttl_seconds=ttl_seconds,
            hidden=hidden,
            server_state=server_state,
        )

    async def create_session_with_plugins(
        self,
        *,
        session_id: str,
        user_id: str,
        state: Mapping[str, Any],
        plugins: Sequence[Mapping[str, Any]],
        ttl_seconds: float | None = None,
        hidden: bool = False,
        server_state: Mapping[str, Any] | None = None,
    ) -> SessionRecord:
        """Start storage and reaper before forwarding immutable session plugins."""

        await self._start()
        self._ensure_reaper()
        from .dynamic_agent_plugins import forward_session_plugins

        return await forward_session_plugins(
            self._driver,
            session_id=session_id,
            user_id=user_id,
            state=state,
            plugins=plugins,
            ttl_seconds=ttl_seconds,
            hidden=hidden,
            server_state=server_state,
        )

    async def get_session(
        self, *, session_id: str, user_id: str
    ) -> SessionRecord | None:
        await self.start()
        return await self._driver.get_session(
            session_id=session_id, user_id=user_id
        )

    async def list_sessions(
        self,
        *,
        user_id: str,
        after: str | None = None,
        limit: int | None = None,
        include_hidden: bool = False,
    ) -> Sequence[SessionRecord]:
        """Start storage before forwarding optional session keyset and visibility bounds."""

        await self.start()
        return await _forward_list_sessions(
            self._driver,
            user_id=user_id,
            after=after,
            limit=limit,
            include_hidden=include_hidden,
        )

    async def get_session_messages(
        self, *, session_id: str, user_id: str
    ) -> Sequence[SessionMessage] | None:
        """Start storage before delegating transcript retrieval."""

        await self.start()
        return await self._driver.get_session_messages(
            session_id=session_id, user_id=user_id
        )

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
        """Start storage before forwarding session state, server state, and policy updates."""

        await self.start()
        return await _forward_update_session(
            self._driver,
            session_id=session_id,
            user_id=user_id,
            state_delta=state_delta,
            server_state_delta=server_state_delta,
            ttl_seconds=ttl_seconds,
            hidden=hidden,
        )

    async def delete_session(self, *, session_id: str, user_id: str) -> bool:
        await self.start()
        return await self._driver.delete_session(
            session_id=session_id, user_id=user_id
        )

    async def invoke(self, request: InvocationRequest) -> InvocationResult:
        await self.start()
        if self._checkpoint_store is None:
            return await self._driver.invoke(request)
        try:
            with _defer_durable_completion(request.invocation_id):
                result = await self._driver.invoke(request)
            await self._complete_run(request, result)
            return result
        except BaseException:
            await self._fail_run(request)
            raise

    async def stream(
        self, request: InvocationRequest
    ) -> AsyncIterator[RuntimeEvent]:
        await self.start()
        if self._checkpoint_store is None:
            async for event in self._driver.stream(request):
                yield event
            return
        events: list[RuntimeEvent] = []
        iterator = self._driver.stream(request).__aiter__()
        try:
            while True:
                try:
                    event = await _next_owned(iterator, request.invocation_id)
                except StopAsyncIteration:
                    break
                events.append(event)
                yield event
            await self._complete_run(
                request, _stream_invocation_result(request, events)
            )
        except BaseException:
            await self._fail_run(request)
            raise
        finally:
            await _close_owned(iterator, request.invocation_id)

    async def _complete_run(
        self, request: InvocationRequest, result: InvocationResult
    ) -> None:
        """Persist public completion data before publishing terminal run state."""

        from .checkpoint import DurableRunResult, put_durable_run_result

        store = self._checkpoint_store
        if store is None:
            return
        scope = self._run_scope(request, result.session_id)
        current = await store.get_run(scope=scope)
        if current is None or current.status != "running":
            return
        durable = DurableRunResult.capture(
            result.text,
            result.events,
            result.result,
            result.metadata,
            persist_raw=self._output_policy.persist_raw_agent_metadata,
        )
        await put_durable_run_result(store, scope=scope, result=durable)
        await store.transition(
            scope=scope, expected_status="running", status="completed"
        )

    async def _fail_run(self, request: InvocationRequest) -> None:
        """Release a still-running durable run after outer finalization fails."""

        # Recovery owns retry accounting and decides when failure is terminal.
        store = self._checkpoint_store
        if store is None:
            return
        from ._run_recovery import recovery_id

        if recovery_id(request) is not None:
            return
        scope = self._run_scope(request, request.session_id)
        current = await store.get_run(scope=scope)
        if current is not None and current.status == "running":
            await store.transition(
                scope=scope, expected_status="running", status="failed"
            )

    def _run_scope(self, request: InvocationRequest, session_id: str) -> RunScope:
        """Use stable application and caller ownership for the result checkpoint."""

        from .checkpoint import RunScope

        return RunScope(
            self.info.id,
            request.user_id,
            session_id,
            request.invocation_id,
        )

    async def close(self) -> None:
        """Stop the background reaper, close framework work, then unwind owned storage."""

        async with self._start_lock:
            if self._closed:
                return
            self._closed = True
            self._detach_expiry_listener()
            reaper, self._reaper = self._reaper, None
            resources = self._take_entered_resources()
        # Cancel and drain the reaper before closing underlying storage connections.
        if reaper is not None:
            reaper.cancel()
            await asyncio.gather(reaper, return_exceptions=True)
        failure: BaseException | None = None
        try:
            await self._driver.close()
        except BaseException as exc:
            failure = exc
        cleanup = await _close_resources(resources)
        failure = _merge_cleanup_failure(
            failure, cleanup, label="storage"
        )
        if failure is not None:
            raise failure


def _store_needs_eager_reaper(store: Any) -> bool:
    """Return True when a store must start reaping immediately on startup."""

    next_expiry = getattr(store, "next_expiry_at", None)
    # Shared stores sweep eagerly because other replicas can write expiring rows.
    if not callable(next_expiry):
        return True
    # Local stores only need an eager task when a default TTL or expiring session already exists.
    return getattr(store, "_default_ttl_seconds", None) is not None or next_expiry() is not None


async def _reap_sessions_forever(store: Any) -> None:
    """Reap expired sessions via wakeup events for local stores or bounded sweeps for shared stores."""

    next_expiry = getattr(store, "next_expiry_at", None)
    expiry_event = getattr(store, "_expiry_event", None)
    clock = getattr(store, "_clock", time.time)
    interval = float(getattr(store, "_reap_interval_seconds", 60.0))
    while True:
        # Local in-memory stores expose exact deadlines and an event to avoid polling.
        if callable(next_expiry) and isinstance(expiry_event, asyncio.Event):
            await _reap_local_step(store, next_expiry, expiry_event, clock, interval)
            continue
        # Shared backends sleep between bounded sweeps because other replicas write expiries.
        await asyncio.sleep(interval)
        await _reap_session_batch(store)


async def _reap_local_step(
    store: Any,
    next_expiry: Any,
    expiry_event: asyncio.Event,
    clock: Any,
    interval: float,
) -> None:
    """Wait until the next local expiry deadline or reap expired entries when due."""

    expiry_event.clear()
    deadline = next_expiry()
    # Park indefinitely when no inactive sessions have pending expiries.
    if deadline is None:
        await expiry_event.wait()
        return
    delay = deadline - clock()
    # Sleep until the earliest deadline or until a newly created session moves it earlier.
    if delay > 0:
        try:
            await asyncio.wait_for(expiry_event.wait(), timeout=delay)
        except asyncio.TimeoutError:
            pass
        return
    reaped = await _reap_session_batch(store)
    # Back off briefly if an expired entry could not be reclaimed on this attempt.
    if reaped == 0:
        await asyncio.sleep(min(0.05, interval))


async def _reap_session_batch(store: Any) -> int:
    """Run bounded reaper sweeps while isolating transient backend errors."""

    total = 0
    try:
        while True:
            reaped = int(await store.reap_expired(limit=_SESSION_REAP_LIMIT))
            total += reaped
            # Yield back to normal traffic once fewer than a full batch expired.
            if reaped < _SESSION_REAP_LIMIT:
                return total
            await asyncio.sleep(0)
    except asyncio.CancelledError:
        raise
    except Exception as error:
        # Log only the error type so no tenant or session data leaks into telemetry.
        _AUDIT.warning(
            "session.reap",
            outcome="failed",
            error_type=type(error).__name__,
        )
        return total


async def _close_resources(resources: Sequence[Any]) -> BaseException | None:
    """Close entered resources in reverse order and attempt every cleanup."""

    failure: BaseException | None = None
    for resource in reversed(resources):
        try:
            await resource.close()
        except BaseException as error:
            failure = _merge_cleanup_failure(
                failure, error, label="storage"
            )
    return failure


def durable_completion_deferred(invocation_id: str) -> bool:
    """Report whether the outer storage wrapper owns this run's completion."""

    return _DURABLE_COMPLETION_OWNER.get() == invocation_id


@contextmanager
def _defer_durable_completion(invocation_id: str) -> Iterator[None]:
    """Delegate only one invocation's terminal transition to the outer wrapper."""

    token = _DURABLE_COMPLETION_OWNER.set(invocation_id)
    try:
        yield
    finally:
        _DURABLE_COMPLETION_OWNER.reset(token)


async def _next_owned(iterator: Any, invocation_id: str) -> RuntimeEvent:
    """Advance a backend only while its matching durable owner is active."""

    with _defer_durable_completion(invocation_id):
        return await iterator.__anext__()


async def _close_owned(iterator: Any, invocation_id: str) -> None:
    """Close a backend iterator under the same invocation-scoped ownership."""

    close = getattr(iterator, "aclose", None)
    if callable(close):
        with _defer_durable_completion(invocation_id):
            await close()


def _stream_invocation_result(
    request: InvocationRequest, events: Sequence[RuntimeEvent]
) -> InvocationResult:
    """Rebuild the public stream result for durable completion persistence."""

    text = "".join(
        str(event.get("text", ""))
        for event in events
        if event.get("type") == "message"
    )
    result = next(
        (
            _output_event_value(event)
            for event in reversed(events)
            if event.get("type") in {"graph_output", "output"}
        ),
        None,
    )
    return InvocationResult(
        text=text,
        events=tuple(events),
        result=result,
        session_id=request.session_id,
        metadata=dict(request.metadata),
    )


def _output_event_value(event: Mapping[str, Any]) -> Any:
    """Read the final structured value from either portable output event."""

    if "result" in event:
        return event["result"]
    if event.get("type") == "graph_output":
        return event.get("output")
    return event.get("value")


def _harnest_checkpoint_store(
    session_store: Any,
    checkpoint_provider: Any,
    registry: StorageRegistry | None,
) -> HarnestStore | None:
    """Select only a portable store that can own invocation-result checkpoints."""

    candidates = (
        registry.checkpoints if registry is not None else None,
        checkpoint_provider,
        session_store,
    )
    # Skip importing checkpoint protocols when no storage candidates exist.
    if not any(item is not None for item in candidates):
        return None
    from .checkpoint import HarnestStore

    return next(
        (item for item in candidates if isinstance(item, HarnestStore)), None
    )


__all__ = ["StorageRuntimeDriver"]

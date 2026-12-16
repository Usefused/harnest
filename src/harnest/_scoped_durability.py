"""Run standalone durable tools against the selected record store and follow live waits."""

from __future__ import annotations

import asyncio
from collections.abc import Callable, Mapping
from contextvars import Context, ContextVar
import logging
import time
from typing import Any
import uuid

from . import _wake
from ._durability_records import DurableRecords
from ._durability_types import Record
from ._journal import Execution, execution, expire_prefix, prefix, retain_results, tool_result
from ._json import json_value
from ._record_checkpoints import digest
from ._runtime_events import EXPIRY_TOPIC, Subscription
from ._session_cleanup import link_history, session_prefix, tool_kinds
from .session import InMemorySessionStore
from .checkpoint import HarnestStore
from .durability import DurabilityStore
from ._tool_call import tool_call_scope
from .durable import (
    ResumeArtifact,
    current_framework_durable_call,
    framework_durable_call,
)
from .runtime_run_ownership import _Lease, purge_forever


_REPLAY: ContextVar[tuple[Execution, str] | None] = ContextVar("marked_replay", default=None)
_LOG = logging.getLogger(__name__)


def _native_artifact(name: str) -> ResumeArtifact | None:
    """Do not reuse the enclosing tool's native call ID for an inner Python call."""
    native = current_framework_durable_call()
    return native.artifact if native and native.artifact.tool_name == name else None


def marked_tools(root: Any) -> dict[tuple[str, str], Any]:
    """Resolve only compiler-known, marked callables when replaying saved inputs."""
    from .agent_tree import walk_agent_tree
    from .durable import is_durable_tool

    return {
        (getattr(node, "name", ""), tool.__name__): tool
        for node in walk_agent_tree(root)
        for tool in getattr(node, "tools", ()) or ()
        if is_durable_tool(tool)
    }


class ScopedDurability:
    """Share one journal and lease protocol across all tool storage providers."""

    def __init__(self, application: Any, store: DurabilityStore) -> None:
        """Index deployable tools by agent and name, never by a persisted import path."""
        self.name = application.name
        self.retention_seconds = application.retention_seconds
        self.records = DurableRecords(store, codec=application.durability_codec)
        self._followers: set[asyncio.Task[None]] = set()
        root = application.managed_definition
        self.tools = marked_tools(root if root is not None else application.target)
        self.kind, self.timer_kind = tool_kinds(self.name)
        sessions = getattr(application, "session_store", None)
        combined = isinstance(store, HarnestStore) and store is sessions
        linked = link_history(application, self.records)
        self._index_tools = combined or linked
        self._index_app = self.name if linked else None
        # Memory-only conversations may disappear on restart without explicit deletion.
        self._requires_session = combined or (linked and not isinstance(sessions, InMemorySessionStore))
        if combined:
            # A plain root has no checkpoint adapter to bind the deletion codec.
            store._checkpoint_gateway = self.records
        self._seconds = application.recovery_lease_seconds
        self._retries = application.recovery_max_attempts
        self._closing = False
        self._worker: asyncio.Task[None] | None = None
        self._cleanup: asyncio.Task[None] | None = None
        self._attempts: set[asyncio.Task[None]] = set()

    def start(self, driver: Any = None) -> None:
        """Expire all marked work but scan for interrupted tools only with a deployment."""
        if self._cleanup is None:
            self._closing = False
            self._cleanup = asyncio.create_task(self._expire(), context=Context())
        if driver is not None and self.tools and self._worker is None:
            self._worker = asyncio.create_task(self._recover(driver), context=Context())

    async def _expire(self) -> None:
        """Clean up marked records independently of whole-run recovery."""
        source = self.records.expiry_source
        with Subscription(source, EXPIRY_TOPIC) as changes:
            await purge_forever(self.records, time.time, source, changes)

    async def owns_response(self, user: str, session: str, identity: str) -> bool:
        """Check the authenticated owner before exposing retained steps."""
        key = prefix(self.name, user, session, identity)
        for kind in (self.kind, "tool", "step"):
            if (await self.records.list_records(kind, key, limit=1)).records:
                return True
        return False

    async def signal(
        self, user: str, run: str, name: str, value: Any, session: str | None = None
    ) -> bool:
        """Persist the answer before acknowledging either a task or tool signal."""
        row = await _wake.deliver(self.records, self.name, user, run, name, value, session=session)
        return row is not None

    async def wait(
        self, active: Execution, key: str, kind: str, name: str, seconds: float | None
    ) -> Any:
        """Keep a live caller attached while storing a restart-safe absolute deadline."""
        with Subscription(self.records.store, ("timer", self.timer_kind)) as changes:
            await _wake._prepare(active, key, kind, name, seconds, None, "", None)
            self.announce(kind)
            while True:
                row = await self.records.get_record(self.timer_kind, key)
                if row is None:
                    raise RuntimeError("marked tool wait disappeared")
                deadline = row.value["deadline"]
                remaining = deadline - time.time() if deadline is not None else 1.0
                if "payload" in row.value or remaining <= 0:
                    break
                await changes.wait(min(remaining, 1.0))
        await _wake.record_answer(self.records, row)
        await _wake.consume(self.records, row)
        result = await self.records.get_record("wait_result", key)
        return _wake._result(result.value, "")

    async def tool(
        self,
        function: Any,
        operation: Callable[[], Any],
        args: tuple[Any, ...],
        kwargs: dict[str, Any],
    ) -> Any:
        """Save only the marked tool's inputs and stable execution authority."""
        from .runtime_task import _capture_agent_permissions, _capture_invocation

        replay = _REPLAY.get()
        if replay is not None:
            # Nested calls must acquire their own identities and leases.
            _REPLAY.set(None)
            return await self._execute(*replay, function, operation)
        snapshot = _capture_invocation()
        if snapshot is None:
            raise RuntimeError("durable tools require a managed invocation")
        name = function.__name__
        artifact = _native_artifact(name)
        call = artifact.tool_call_id if artifact else uuid.uuid4().hex
        active = self._execution(snapshot, name, call)
        if artifact is None or (snapshot["agent_name"], name) not in self.tools:
            # A runtime-only SubAgent has no deployed callable to resolve after restart.
            return await self._runtime_tool(active, call, function, operation)
        grants = _capture_agent_permissions()
        data = {
            "snapshot": dict(snapshot),
            "artifact": artifact.public_dict(),
            "permissions": None if grants is None else sorted(grants),
            "args": json_value(args),
            "kwargs": json_value(kwargs),
            "attempt": 0,
        }
        await self._index(active)
        lease = _Lease(self.records, active.prefix, self._seconds, time.time, kind=self.kind)
        await lease.acquire(data)
        try:
            return await self._execute(active, call, function, operation)
        except asyncio.CancelledError:
            # A user cancellation is terminal. Only runtime teardown should hand
            # a live call to a new owner.
            if self._closing:
                await lease.abandon(data)
            else:
                await self._discard(active.prefix, active.user, active.session)
            raise
        except Exception:
            await self._discard(active.prefix, active.user, active.session)
            raise
        finally:
            await lease.release()

    async def _runtime_tool(
        self, active: Execution, call: str, function: Any, operation: Callable[[], Any]
    ) -> Any:
        """Journal runtime-only tools without recording a lease no deployment can resume."""
        from .runtime_continuation import _ACTIVE_WAIT_RUN

        run = _ACTIVE_WAIT_RUN.get()
        if run and (run.user_id, run.call_id) == (active.user, active.identity):
            # The public caller owns step inspection and signal delivery.
            active.session = run.session_id
        await self._index(active)
        try:
            return await self._execute(active, call, function, operation)
        except BaseException:
            await self._discard(active.prefix, active.user, active.session)
            raise

    async def _index(self, active: Execution) -> None:
        """Publish the cleanup path before any lease, wait or step can survive a crash."""
        if self._index_tools:
            await self.records.put_record(
                "session_tool", session_prefix(active.user, active.session, self._index_app) + active.prefix,
                {"app": self.name}, if_absent=True,
            )

    async def _retain(self, key: str, user: str, session: str) -> None:
        """Keep deletion possible for exactly as long as the completed call's results."""
        deadline = time.time() + self.retention_seconds
        await retain_results(self.records, key, deadline)
        if self._index_tools:
            await expire_prefix(self.records, "session_tool", session_prefix(user, session, self._index_app) + key, deadline)

    async def _discard_recovery(self, row: Record) -> None:
        """Retire an exhausted call even if its callable can no longer be resolved."""
        scope = row.value["snapshot"] if self._index_tools else {}
        await self._discard(row.key, scope.get("user_id", ""), scope.get("session_id", ""))

    async def _discard(self, key: str, user: str, session: str) -> None:
        """Close signal aliases and bound the lifetime of partial step results."""
        await _wake.discard_timers(self.records, self.timer_kind, key)
        await self._retain(key, user, session)

    def _execution(self, scope: Mapping[str, Any], name: str, call: str) -> Execution:
        """Partition retention by call so a finished sibling cannot expire a live wait."""
        return Execution(
            self,
            self.records,
            scope["user_id"],
            scope["session_id"],
            scope["invocation_id"],
            scoped=self,
            partition=digest(name, call) + "/",
        )

    async def _execute(
        self, active: Execution, call: str, function: Any, operation: Callable[[], Any]
    ) -> Any:
        """Rebind the same native call ID and deterministic step positions on every attempt."""
        with execution(active), tool_call_scope(call):
            result = await tool_result(function, operation)
        await self._retain(active.prefix, active.user, active.session)
        return result

    async def _recover(self, driver: Any) -> None:
        """Claim only this application's interrupted marked calls in bounded batches."""
        while True:
            try:
                if len(self._attempts) < 32:
                    rows = await self.records.claim_due_records(
                        self.kind,
                        now=time.time(),
                        lease_seconds=self._seconds,
                        limit=32 - len(self._attempts),
                    )
                    for row in rows:
                        attempt = asyncio.create_task(self._resume(driver, row))
                        self._attempts.add(attempt)
                        attempt.add_done_callback(self._attempts.discard)
            except Exception as error:
                _LOG.warning("Marked tool recovery scan failed (%s)", type(error).__name__)
            await asyncio.sleep(1)

    async def _resume(self, driver: Any, row: Record) -> None:
        """Keep the call claimable after a failed recovery until its budget is spent."""
        data = dict(row.value, attempt=row.value["attempt"] + 1)
        lease = _Lease(self.records, row.key, self._seconds, time.time, kind=self.kind)
        try:
            await lease.acquire(data, version=row.version)
            if data["attempt"] <= self._retries:
                await self._attempt(driver, row, data["attempt"], lease.token)
            else:
                await self._discard_recovery(row)
        except asyncio.CancelledError:
            await lease.abandon(row.value)
            raise
        except Exception as error:
            # Stop renewing without deleting the failed attempt. Its lease
            # deadline supplies a bounded retry delay across replicas.
            await lease.stop()
            _LOG.warning("Marked tool recovery failed (%s)", type(error).__name__)
        else:
            await lease.release()

    async def _attempt(self, driver: Any, row: Record, attempt: int, token: str) -> None:
        """Discard partial results and waits only after the last failed attempt."""
        try:
            await self._invoke(driver, row, token)
        except Exception as error:
            if attempt < self._retries:
                raise
            await self._discard_recovery(row)
            _LOG.warning("Marked tool recovery exhausted (%s)", type(error).__name__)

    async def _invoke(self, driver: Any, row: Record, owner: str) -> None:
        """Restore the caller's grants and lifecycle resources from the current deployment."""
        from .agent_principal import AgentRuntimePrincipal
        from .context import activate_agent_scope
        from .runtime_contract import InvocationRequest
        from .runtime_task import _validated_agent_permissions, _validated_snapshot

        data = row.value
        scope = _validated_snapshot(data["snapshot"])
        artifact = ResumeArtifact.from_mapping(data["artifact"])
        target = self.tools[scope["agent_name"], artifact.tool_name]
        grants = _validated_agent_permissions(data["permissions"])
        request = InvocationRequest(
            "",
            scope["user_id"],
            scope["session_id"],
            scope["invocation_id"],
            scope["metadata"],
            {},
            agent_principal=AgentRuntimePrincipal(grants) if grants is not None else None,
        )
        active = self._execution(scope, artifact.tool_name, artifact.tool_call_id)
        if active.prefix != row.key or artifact.framework != driver.info.framework:
            raise ValueError("marked tool identity changed")
        # A missing persistent session cannot lend authority to a recovered call.
        store = driver._session_store
        if (
            store is not None
            and await store.get(user_id=request.user_id, session_id=request.session_id) is None
        ):
            if self._requires_session:
                await self._discard_recovery(row)
                return
            store = None
        async with driver.framework_invocation_context(request, session_store=store):
            # Deletion may have won the lock after this worker claimed the call.
            # Recreating the same public session ID must not revive the old owner.
            current = await self.records.get_record(self.kind, row.key)
            if current is None or current.lease_token != owner:
                return
            with (
                activate_agent_scope(scope["agent_name"]),
                framework_durable_call(artifact),
            ):
                token = _REPLAY.set((active, artifact.tool_call_id))
                try:
                    await target(*data["args"], **data["kwargs"])
                finally:
                    _REPLAY.reset(token)

    def announce(self, capability: str) -> None:
        """Return an in-progress receipt while a local tool awaits its answer."""
        from .runtime_continuation import _ACTIVE_WAIT_RUN

        run = _ACTIVE_WAIT_RUN.get()
        # In-process drivers without polling await the actual result under
        # their existing request timeout and cancellation scopes.
        if run is not None and run._allow_local_pending:
            run.notifications.put_nowait(("external_continuation", LocalPending(self, capability)))

    async def close(self) -> None:
        """Release recoverable work before the registry closes the configured store."""
        self._closing = True
        workers = [worker for worker in (self._worker, self._cleanup) if worker is not None]
        self._worker = self._cleanup = None
        workers.extend(self._attempts)
        workers.extend(self._followers)
        for worker in workers:
            worker.cancel()
        await asyncio.gather(*workers, return_exceptions=True)


class LocalPending:
    """A live tool wait that can finish without replaying unrelated graph nodes."""

    def __init__(self, owner: ScopedDurability, capability: str) -> None:
        """Expose the same opaque receipt format used by native continuations."""
        from .external_continuation import PendingExternalContinuation

        self.owner = owner
        self.pending = PendingExternalContinuation("local_" + uuid.uuid4().hex, capability)

    def public(self) -> dict[str, str]:
        """Omit the application and live waiter from the wire representation."""
        return self.pending.public()

    def follow(self, run: Any, statuses: Any) -> None:
        """Track only a suspended call after its initial receipt has been published."""
        worker = asyncio.create_task(self._follow(run, statuses), context=Context())
        self.owner._followers.add(worker)
        worker.add_done_callback(self.owner._followers.discard, context=Context())

    async def _follow(self, run: Any, statuses: Any) -> None:
        """Publish the next visible boundary without racing the original consumer."""
        from .runtime_continuation import (
            completed_payload,
            json_client_requires_action,
            json_requires_action,
        )

        scope = dict(response_id=run.call_id, session_id=run.session_id)
        try:
            while True:
                kind, value = await run.notifications.get()
                if kind not in {"event", "external_continuation"}:
                    break
            if kind == "result":
                payload = completed_payload(
                    **scope,
                    sequence=0,
                    events=value.events,
                    text=value.text,
                    metadata=value.metadata,
                    result=value.result,
                )
            elif kind in {"approval", "client_tool"}:
                render = json_requires_action if kind == "approval" else json_client_requires_action
                payload = render(value, **scope)
            else:
                payload = {"status": "failed", "output": [], "outputText": "", "metadata": {}}
            if statuses is not None:
                try:
                    await statuses.publish(
                        **scope, user_id=run.user_id, payload=payload, require_existing=True
                    )
                except KeyError:
                    # A deleted session has no consumer for late notifications.
                    return
        except asyncio.CancelledError:
            if run.task is not None:
                run.task.cancel()
                await asyncio.gather(run.task, return_exceptions=True)
            raise

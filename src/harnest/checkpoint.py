"""Portable checkpoint ownership and in-progress execution storage."""

from __future__ import annotations

import asyncio
from collections.abc import AsyncIterator, Callable, Collection, Mapping, Sequence
from dataclasses import dataclass, field, replace
from datetime import datetime, timezone
import json
import time
from typing import Any, ClassVar, Literal, Protocol, runtime_checkable

from .frameworks.base import FrameworkName
from ._json import json_value
from .logging import get_logger
from .output import (
    AgentMetadata,
    TokenUsage,
    _agent_metadata_from_runtime_event,
)
from .session import InMemorySessionStore, SessionStore
from ._durability_records import DurableRecords
from ._record_waits import RecordWaits
from ._durability_delegate import DurabilityDelegate
from .durability_store_memory import MemoryDurabilityStore

RunStatus = Literal["running", "waiting", "completed", "failed", "cancelled"]
# "harnest" for Harnest-owned stores, otherwise the owning framework's name.
CheckpointOwner = str

_TERMINAL = frozenset({"completed", "failed", "cancelled"})
_AUDIT = get_logger("checkpoint.audit")
_DURABLE_RUN_RESULT_SCHEMA = "harnest.invocation-result/v1"
_DURABLE_RUN_RESULT_NAMESPACE = "harnest.invocation-result"
_DURABLE_RUN_RESULT_CHECKPOINT_ID = "final"
_MAX_DURABLE_RUN_RESULT_BYTES = 4 * 1024 * 1024


class CheckpointError(RuntimeError):
    """Base error for checkpoint persistence and ownership."""


class CheckpointConflictError(CheckpointError):
    """A compare-and-swap or run exclusivity condition failed."""


class A2ATaskConflictError(CheckpointError):
    """An A2A task mutation conflicts with its durable ownership."""


class A2ATaskCursorError(CheckpointError):
    """An A2A list cursor does not identify a task in the selected scope."""


@dataclass(frozen=True, slots=True)
class A2ATaskRecord:
    """Transport-neutral durable snapshot of one protobuf A2A task."""

    application_id: str
    user_id: str
    task_id: str
    context_id: str
    status: int
    payload: bytes
    status_timestamp: str | None = None
    created_at: str = field(default_factory=lambda: _timestamp())
    updated_at: str = field(default_factory=lambda: _timestamp())

    def __post_init__(self) -> None:
        """Reject malformed index projections before storing opaque payloads."""

        _require_fields(
            self.application_id, self.user_id, self.task_id, self.context_id
        )
        if type(self.status) is not int or self.status < 0:
            raise ValueError("A2A task status must be a non-negative integer")
        if not isinstance(self.payload, bytes):
            raise TypeError("A2A task payload must be bytes")
        _parse_optional_timestamp(self.status_timestamp)
        _parse_optional_timestamp(self.created_at)
        _parse_optional_timestamp(self.updated_at)


@dataclass(frozen=True, slots=True)
class A2ATaskPage:
    """One bounded durable task page plus its pre-pagination total."""

    records: tuple[A2ATaskRecord, ...]
    total_size: int

    def __post_init__(self) -> None:
        """Keep page accounting explicit at every storage boundary."""

        if type(self.total_size) is not int or self.total_size < 0:
            raise ValueError("A2A task total_size must be non-negative")


@runtime_checkable
class A2ATaskPersistence(Protocol):
    """Optional indexed A2A persistence implemented by built-in stores."""

    async def put_a2a_task(self, record: A2ATaskRecord) -> A2ATaskRecord:
        """Create or update one owner-scoped A2A task snapshot."""

        ...

    async def get_a2a_task(
        self, *, application_id: str, user_id: str, task_id: str
    ) -> A2ATaskRecord | None:
        """Read one A2A task through its complete ownership key."""

        ...

    async def list_a2a_tasks(
        self,
        *,
        application_id: str,
        user_id: str,
        context_id: str | None = None,
        status: int | None = None,
        status_timestamp_after: str | None = None,
        cursor_task_id: str | None = None,
        limit: int = 51,
    ) -> A2ATaskPage:
        """Return a filtered, cursor-based page of owner-scoped A2A tasks."""

        ...

    async def delete_a2a_task(
        self, *, application_id: str, user_id: str, task_id: str
    ) -> bool:
        """Delete one owner-scoped A2A task and report whether it existed."""

        ...


@dataclass(frozen=True, slots=True)
class PendingAction:
    """Portable description of a durable wait without customer payloads."""

    type: Literal["human_approval", "client_tool", "external_continuation"]
    action_id: str
    capability: str


@dataclass(frozen=True, slots=True)
class DurableRunResult:
    """Versioned, bounded public result retained beside a completed run."""

    text: str
    result: Any
    metadata: Mapping[str, Any]
    output: tuple[Mapping[str, Any], ...] = ()
    agent_metadata: tuple[Mapping[str, Any], ...] = ()
    usage: TokenUsage | None = None

    def __post_init__(self) -> None:
        """Normalize JSON values and reject inconsistent aggregate usage."""

        _validate_durable_run_result_types(self)
        metadata = json_value(self.metadata)
        output = tuple(_normalize_public_output_item(item) for item in self.output)
        events = tuple(
            _normalize_agent_metadata_event(item) for item in self.agent_metadata
        )
        _validate_durable_metadata(events, output, self.usage)
        object.__setattr__(self, "result", json_value(self.result))
        object.__setattr__(self, "metadata", metadata)
        object.__setattr__(self, "output", output)
        object.__setattr__(self, "agent_metadata", events)
        _encode_durable_run_result(self.as_dict())

    @classmethod
    def capture(
        cls,
        text: str,
        events: Sequence[Mapping[str, Any]],
        result: Any,
        metadata: Mapping[str, Any],
        *,
        persist_raw: bool = False,
    ) -> DurableRunResult:
        """Capture normalized per-call metadata with an explicit raw-data policy."""

        if not isinstance(persist_raw, bool):
            raise TypeError("persist_raw must be a boolean")
        output = _capture_public_output(events, persist_raw=persist_raw)
        captured = tuple(
            item for item in output if item.get("type") == "agent_metadata"
        )
        return cls(
            text=text,
            result=result,
            metadata=metadata,
            output=output,
            agent_metadata=captured,
            usage=_aggregate_durable_usage(captured),
        )

    def completed_payload(
        self, response_id: str, session_id: str
    ) -> dict[str, Any]:
        """Return the stable non-streaming JSON body for a completed response."""

        _require_fields(response_id, session_id)
        payload: dict[str, Any] = {
            "id": response_id,
            "sessionId": session_id,
            "status": "completed",
            "outputText": self.text,
            "output": [dict(item) for item in self.output],
            "metadata": dict(self.metadata),
        }
        if self.usage is not None:
            payload["usage"] = self.usage.as_dict()
        if self.result is not None:
            payload["result"] = self.result
        return payload

    def as_dict(self) -> dict[str, Any]:
        """Return the stable JSON document stored by every checkpoint backend."""

        return {
            "schema_id": _DURABLE_RUN_RESULT_SCHEMA,
            "text": self.text,
            "result": self.result,
            "metadata": dict(self.metadata),
            "output": [dict(item) for item in self.output],
            "agent_metadata": [dict(event) for event in self.agent_metadata],
            "usage": None if self.usage is None else self.usage.as_dict(),
        }

    @classmethod
    def from_dict(cls, value: Mapping[str, Any]) -> DurableRunResult:
        """Decode one strictly versioned durable result document."""

        if not isinstance(value, Mapping):
            raise TypeError("durable run result must be a mapping")
        expected = {
            "schema_id",
            "text",
            "result",
            "metadata",
            "output",
            "agent_metadata",
            "usage",
        }
        if set(value) != expected:
            raise ValueError("durable run result fields do not match its schema")
        if value.get("schema_id") != _DURABLE_RUN_RESULT_SCHEMA:
            raise ValueError("unsupported durable run result schema")
        events = value.get("agent_metadata")
        if not isinstance(events, list):
            raise TypeError("durable run result agent_metadata must be a list")
        output = value.get("output")
        if not isinstance(output, list):
            raise TypeError("durable run result output must be a list")
        usage_value = value.get("usage")
        usage = None if usage_value is None else TokenUsage.from_dict(usage_value)
        return cls(
            text=value.get("text"),
            result=value.get("result"),
            metadata=value.get("metadata"),
            output=tuple(output),
            agent_metadata=tuple(events),
            usage=usage,
        )


@dataclass(frozen=True, slots=True)
class RunRecord:
    """One framework execution associated with a committed public session."""

    application_id: str
    user_id: str
    session_id: str
    run_id: str
    framework: FrameworkName
    status: RunStatus = "running"
    revision: int = 0
    pending_action: PendingAction | None = None
    created_at: str = field(default_factory=lambda: _timestamp())
    updated_at: str = field(default_factory=lambda: _timestamp())

    @property
    def scope(self) -> RunScope:
        """Return the complete ownership key required for later operations."""

        return RunScope(
            self.application_id, self.user_id, self.session_id, self.run_id
        )


@dataclass(frozen=True, slots=True)
class RunScope:
    """Complete ownership key required at the store boundary for one run."""

    application_id: str
    user_id: str
    session_id: str
    run_id: str

    def __post_init__(self) -> None:
        _require_fields(
            self.application_id, self.user_id, self.session_id, self.run_id
        )


@dataclass(frozen=True, slots=True)
class CheckpointWrite:
    """Opaque framework write attached to a checkpoint task."""

    task_id: str
    channel: str
    type_name: str
    payload: bytes
    task_path: str = ""


@dataclass(frozen=True, slots=True)
class CheckpointRecord:
    """Opaque framework checkpoint with portable lineage and CAS revision."""

    run_id: str
    checkpoint_id: str
    namespace: str
    framework: FrameworkName
    type_name: str
    payload: bytes
    metadata_type: str
    metadata: bytes
    versions_type: str
    versions: bytes
    parent_checkpoint_id: str | None = None
    revision: int = 0
    created_at: str = field(default_factory=lambda: _timestamp())


@runtime_checkable
class CheckpointStore(Protocol):
    """Storage contract for resumable, in-progress framework execution."""

    async def start(self) -> None:
        """Initialize resources required by the checkpoint store."""

        ...

    async def begin_run(
        self,
        *,
        application_id: str,
        user_id: str,
        session_id: str,
        run_id: str,
        framework: FrameworkName,
    ) -> RunRecord:
        """Create or recover the active checkpoint run for a session."""

        ...

    async def get_run(self, *, scope: RunScope) -> RunRecord | None:
        """Read a checkpoint run through its complete ownership scope."""

        ...

    async def get_checkpoint(
        self,
        *,
        scope: RunScope,
        checkpoint_id: str | None = None,
        namespace: str = "",
    ) -> CheckpointRecord | None:
        """Read an exact or latest checkpoint within an owned run."""

        ...

    def list_checkpoints(
        self,
        *,
        scope: RunScope,
        namespace: str | None = None,
        before: str | None = None,
        limit: int = 20,
    ) -> AsyncIterator[CheckpointRecord]:
        """Stream a bounded checkpoint history for an owned run."""

        ...

    async def put(
        self,
        checkpoint: CheckpointRecord,
        *,
        scope: RunScope,
        expected_revision: int | None,
    ) -> CheckpointRecord:
        """Persist a checkpoint when its expected revision still matches."""

        ...

    async def put_writes(
        self,
        *,
        scope: RunScope,
        checkpoint_id: str,
        writes: Sequence[CheckpointWrite],
    ) -> None:
        """Persist pending task writes for one checkpoint."""

        ...

    async def get_writes(
        self, *, scope: RunScope, checkpoint_id: str
    ) -> Sequence[CheckpointWrite]:
        """Read pending writes for one owned checkpoint."""

        ...

    async def get_writes_batch(
        self, *, scope: RunScope, checkpoint_ids: Sequence[str]
    ) -> Mapping[str, Sequence[CheckpointWrite]]:
        """Read pending writes for several owned checkpoints in one call."""

        ...

    async def transition(
        self,
        *,
        scope: RunScope,
        expected_status: RunStatus,
        status: RunStatus,
        pending_action: PendingAction | None = None,
    ) -> RunRecord:
        """Apply one compare-and-swap run-state transition."""

        ...

    async def delete_run(self, *, scope: RunScope) -> None:
        """Delete an owned run and all of its checkpoint state."""

        ...

    async def close(self) -> None:
        """Release resources owned by the checkpoint store."""

        ...


async def put_durable_run_result(
    store: CheckpointStore,
    *,
    scope: RunScope,
    result: DurableRunResult,
) -> DurableRunResult:
    """Write the reserved final-result checkpoint while its run is active."""

    if not isinstance(result, DurableRunResult):
        raise TypeError("result must be DurableRunResult")
    run = await store.get_run(scope=scope)
    if run is None:
        raise KeyError("checkpoint run not found")
    checkpoint = CheckpointRecord(
        run_id=scope.run_id,
        checkpoint_id=_DURABLE_RUN_RESULT_CHECKPOINT_ID,
        namespace=_DURABLE_RUN_RESULT_NAMESPACE,
        framework=run.framework,
        type_name="json",
        payload=_durable_run_result_bytes(result),
        metadata_type="json",
        metadata=json.dumps(
            {"schema_id": _DURABLE_RUN_RESULT_SCHEMA}, separators=(",", ":")
        ).encode("utf-8"),
        versions_type="json",
        versions=b"{}",
    )
    await store.put(checkpoint, scope=scope, expected_revision=None)
    return result


async def get_durable_run_result(
    store: CheckpointStore, *, scope: RunScope
) -> DurableRunResult | None:
    """Read a final result while treating pre-feature runs as having no result."""

    checkpoint = await store.get_checkpoint(
        scope=scope,
        checkpoint_id=_DURABLE_RUN_RESULT_CHECKPOINT_ID,
        namespace=_DURABLE_RUN_RESULT_NAMESPACE,
    )
    if checkpoint is None:
        return None
    if checkpoint.type_name != "json":
        raise ValueError("durable run result checkpoint must contain JSON")
    return _durable_run_result_from_bytes(checkpoint.payload)


class CheckpointAuthority:
    """Typed lifecycle value identifying one checkpoint authority."""

    owner: CheckpointOwner
    framework: str | None
    schema_id: str


class FrameworkStorage(CheckpointAuthority):
    """Framework-native persistence declared through lifecycle storage factories.

    Framework adapters provide the concrete wrappers, for example
    ``harnest.frameworks.adk.ADKStore`` or
    ``harnest.frameworks.langgraph.LangGraphStore``. Native storage is valid
    only in advanced mode, where the framework owns its own persistence.
    """

    owns_sessions: ClassVar[bool] = False
    """Whether this one object is both the session and checkpoint authority."""


def is_session_authority(value: Any) -> bool:
    """Accept the portable session protocol or native storage that owns sessions."""

    return isinstance(value, SessionStore) or (
        isinstance(value, FrameworkStorage) and value.owns_sessions
    )


class HarnestStore(CheckpointAuthority, RecordWaits):
    """Base for framework-neutral stores owned by the Harnest runtime."""

    owner: CheckpointOwner = "harnest"
    framework = None
    schema_id = "harnest-checkpoint/v1"

    def framework_checkpointer(self) -> Any:
        """Adapt this store for an advanced target using Harnest's selected framework."""

        from .frameworks.base import UnsupportedFrameworkFeature
        from .frameworks.context import current_framework

        adapter = current_framework()
        checkpointer = adapter.managed_checkpointer(self)
        if checkpointer is None:
            raise UnsupportedFrameworkFeature(
                f"{adapter.metadata.display_name} does not accept a graph checkpointer; "
                "declare this store through lifecycle storage factories instead"
            )
        return checkpointer


class RecordStore(HarnestStore):
    """Adapt a registry-owned tier-two store to portable framework storage."""

    def __init__(self, records: DurableRecords) -> None:
        """Borrow the gateway without starting or closing the backing pool."""

        records.require_tier(2, "checkpointing")
        self._checkpoint_gateway = records

    async def start(self) -> None:
        """Lifecycle ownership belongs to the registry."""

    async def close(self) -> None:
        """Leave the shared provider open for other registry users."""


@dataclass(slots=True)
class _MemoryState:
    a2a_tasks: dict[tuple[str, str, str], A2ATaskRecord] = field(
        default_factory=dict
    )


class MemoryStore(HarnestStore, InMemorySessionStore, DurabilityDelegate):
    """Process-local session, checkpoint, continuation and durable-record store with atomic CAS."""

    def __init__(
        self,
        *,
        default_ttl_seconds: float | None = None,
        reap_interval_seconds: float | None = None,
        protected_state_keys: Collection[str] = (),
        protected_state_prefixes: Collection[str] = (),
        clock: Callable[[], float] = time.time,
    ) -> None:
        """Keep session and checkpoint state behind one process-local lock."""

        InMemorySessionStore.__init__(
            self,
            default_ttl_seconds=default_ttl_seconds,
            reap_interval_seconds=reap_interval_seconds,
            protected_state_keys=protected_state_keys,
            protected_state_prefixes=protected_state_prefixes,
            clock=clock,
        )
        self._state = _MemoryState()
        self._lock = asyncio.Lock()
        self._closed = False
        self._durability_records = None

    def _durable(self) -> MemoryDurabilityStore:
        """Allocate record state only if this session store also serves durability."""
        if self._durability_records is None:
            self._durability_records = MemoryDurabilityStore()
        return self._durability_records

    async def start(self) -> None:
        """Reject reopening because closed development state is intentionally lost."""

        if self._closed:
            raise RuntimeError("checkpoint store is closed")
        await InMemorySessionStore.start(self)

    async def _purge_session(self, user_id: str, session_id: str) -> None:
        """Remove the execution history and context tasks for one local session."""
        from ._session_cleanup import purge_history

        if self._durability_records is not None:
            await purge_history(self, user_id, session_id)
        async with self._lock:
            keys = [key for key, task in self._state.a2a_tasks.items()
                    if task.user_id == user_id and task.context_id == session_id]
            for key in keys:
                del self._state.a2a_tasks[key]
        if keys:
            _audit_a2a_task("deleted", "committed", "memory")

    async def put_a2a_task(self, record: A2ATaskRecord) -> A2ATaskRecord:
        """Upsert one owner-scoped snapshot without allowing context reassignment."""

        key = _a2a_task_key(record)
        try:
            async with self._lock:
                current = self._state.a2a_tasks.get(key)
                if current is not None and current.context_id != record.context_id:
                    raise A2ATaskConflictError(
                        "A2A task context cannot change after creation"
                    )
                stored = replace(
                    record,
                    created_at=(
                        record.created_at if current is None else current.created_at
                    ),
                    updated_at=_timestamp(),
                )
                self._state.a2a_tasks[key] = stored
        except Exception:
            _audit_a2a_task("saved", "failed", "memory")
            raise
        _audit_a2a_task("saved", "committed", "memory")
        return stored

    async def get_a2a_task(
        self, *, application_id: str, user_id: str, task_id: str
    ) -> A2ATaskRecord | None:
        """Read one snapshot only through its complete ownership key."""

        _require_fields(application_id, user_id, task_id)
        async with self._lock:
            return self._state.a2a_tasks.get(
                (application_id, user_id, task_id)
            )

    async def list_a2a_tasks(
        self,
        *,
        application_id: str,
        user_id: str,
        context_id: str | None = None,
        status: int | None = None,
        status_timestamp_after: str | None = None,
        cursor_task_id: str | None = None,
        limit: int = 51,
    ) -> A2ATaskPage:
        """Return a stable inclusive-cursor page for the process-local backend."""

        _require_a2a_list_options(
            application_id,
            user_id,
            context_id,
            status,
            status_timestamp_after,
            cursor_task_id,
            limit,
        )
        async with self._lock:
            records = tuple(self._state.a2a_tasks.values())
        selected = _select_a2a_tasks(
            records,
            application_id=application_id,
            user_id=user_id,
            context_id=context_id,
            status=status,
            status_timestamp_after=status_timestamp_after,
        )
        start = _a2a_cursor_offset(selected, cursor_task_id)
        return A2ATaskPage(selected[start : start + limit], len(selected))

    async def delete_a2a_task(
        self, *, application_id: str, user_id: str, task_id: str
    ) -> bool:
        """Delete exactly one owner-scoped A2A snapshot."""

        _require_fields(application_id, user_id, task_id)
        try:
            async with self._lock:
                removed = self._state.a2a_tasks.pop(
                    (application_id, user_id, task_id), None
                )
        except Exception:
            _audit_a2a_task("deleted", "failed", "memory")
            raise
        if removed is not None:
            _audit_a2a_task("deleted", "committed", "memory")
        return removed is not None

    async def close(self) -> None:
        """Close both session and checkpoint sides of the shared store."""

        await InMemorySessionStore.close(self)
        self._closed = True


def checkpoint_metadata(authority: CheckpointAuthority | None) -> dict[str, str]:
    """Return immutable, non-secret ownership metadata for an artifact."""

    if authority is None:
        # Distinguish intentional opt-out from incomplete artifact metadata.
        return {"owner": "none", "framework": "none", "schema": "none"}
    return {
        "owner": authority.owner,
        "framework": authority.framework or "portable",
        "schema": authority.schema_id,
    }


async def _optional_async_call(value: Any, name: str) -> None:
    """Invoke an optional lifecycle method without requiring an async-only API."""

    function = getattr(value, name, None)
    if not callable(function):
        return
    result = function()
    if hasattr(result, "__await__"):
        await result


def _validate_same_run(
    record: RunRecord,
    application_id: str,
    user_id: str,
    session_id: str,
    framework: FrameworkName,
) -> RunRecord:
    """Keep idempotent run creation scoped to the original execution."""

    expected = (application_id, user_id, session_id, framework)
    actual = (*_run_key(record), record.framework)
    if actual != expected:
        raise CheckpointConflictError("run_id belongs to another execution")
    return record


def _require_running(record: RunRecord | None) -> None:
    """Block checkpoint writes after an invocation reaches terminal state."""

    if record is None:
        raise KeyError("checkpoint run not found")
    if record.status not in {"running", "waiting"}:
        raise CheckpointConflictError("checkpoint run is already terminal")


def _owned_run(record: RunRecord | None, scope: RunScope) -> RunRecord | None:
    """Return a run only when every ownership component matches."""

    if record is None or record.scope != scope:
        return None
    return record


def _valid_continuation_claim(
    record: Any, run: RunRecord, continuation_id: str, expected_revision: int
) -> bool:
    """Require the outcome and waiting run to name the same resumable boundary."""

    pending_id = getattr(run.pending_action, "action_id", None)
    return (
        record.status in {"completed", "failed"}
        and record.ready
        and record.revision == expected_revision
        and run.status == "waiting"
        and pending_id == continuation_id
    )


def _valid_continuation_cancel(
    record: Any,
    run: RunRecord | None,
    provider: str,
    continuation_id: str,
    expected_revision: int,
) -> bool:
    """Require a pending provider wait and its run to name one cancellation."""

    if record is None or run is None:
        return False
    pending_id = getattr(run.pending_action, "action_id", None)
    return (
        record.scope == run.scope
        and record.provider == provider
        and record.status == "pending"
        and record.revision == expected_revision
        and run.status == "waiting"
        and pending_id == continuation_id
    )


def _require_owned_run(record: RunRecord | None, scope: RunScope) -> RunRecord:
    """Reject missing and foreign runs with the same non-disclosing error."""

    owned = _owned_run(record, scope)
    if owned is None:
        raise KeyError("checkpoint run not found")
    return owned


def _require_checkpoint_scope(
    checkpoint: CheckpointRecord, scope: RunScope
) -> None:
    if checkpoint.run_id != scope.run_id:
        raise ValueError("checkpoint run_id does not match ownership scope")


def _validate_transition(
    current: RunStatus, target: RunStatus, pending: PendingAction | None
) -> None:
    """Enforce the portable run-state machine before any backend mutation."""

    allowed = {
        "running": {"waiting", "completed", "failed", "cancelled"},
        "waiting": {"running", "failed", "cancelled"},
    }
    if target not in allowed.get(current, set()):
        raise CheckpointConflictError(f"invalid run transition {current} -> {target}")
    if (target == "waiting") != (pending is not None):
        raise ValueError("pending_action is required only for waiting runs")


def _run_key(record: RunRecord) -> tuple[str, str, str]:
    """Use public execution identity as the single-active-run boundary."""

    return record.application_id, record.user_id, record.session_id


def _require_fields(*values: str) -> None:
    if any(not isinstance(value, str) or not value.strip() for value in values):
        raise ValueError("checkpoint run identifiers must be non-empty strings")


def _require_a2a_list_options(
    application_id: str,
    user_id: str,
    context_id: str | None,
    status: int | None,
    status_timestamp_after: str | None,
    cursor_task_id: str | None,
    limit: int,
) -> None:
    """Validate indexed list options consistently across every backend."""

    _require_fields(application_id, user_id)
    for value in (context_id, cursor_task_id):
        if value is not None:
            _require_fields(value)
    if status is not None and (type(status) is not int or status < 0):
        raise ValueError("A2A task status filter must be non-negative")
    _parse_optional_timestamp(status_timestamp_after)
    if type(limit) is not int or limit < 1:
        raise ValueError("A2A task list limit must be positive")


def _select_a2a_tasks(
    records: Sequence[A2ATaskRecord],
    *,
    application_id: str,
    user_id: str,
    context_id: str | None,
    status: int | None,
    status_timestamp_after: str | None,
) -> tuple[A2ATaskRecord, ...]:
    """Apply the reference filtering and stable A2A ordering in memory."""

    after = _parse_optional_timestamp(status_timestamp_after)
    selected = (
        record
        for record in records
        if _matches_a2a_task(
            record,
            application_id=application_id,
            user_id=user_id,
            context_id=context_id,
            status=status,
            after=after,
        )
    )
    return tuple(sorted(selected, key=_a2a_sort_key, reverse=True))


def _matches_a2a_task(
    record: A2ATaskRecord,
    *,
    application_id: str,
    user_id: str,
    context_id: str | None,
    status: int | None,
    after: datetime | None,
) -> bool:
    """Keep optional task predicates separate from ordering and pagination."""

    if record.application_id != application_id or record.user_id != user_id:
        return False
    if context_id is not None and record.context_id != context_id:
        return False
    if status is not None and record.status != status:
        return False
    timestamp = _parse_optional_timestamp(record.status_timestamp)
    return after is None or (timestamp is not None and timestamp >= after)


def _a2a_sort_key(record: A2ATaskRecord) -> tuple[bool, datetime, str]:
    """Sort missing status timestamps last and use task ID as the stable tie."""

    timestamp = _parse_optional_timestamp(record.status_timestamp)
    return (
        timestamp is not None,
        timestamp or datetime.min.replace(tzinfo=timezone.utc),
        record.task_id,
    )


def _a2a_cursor_offset(
    records: Sequence[A2ATaskRecord], cursor_task_id: str | None
) -> int:
    """Resolve the SDK's inclusive lookahead cursor within the selected set."""

    if cursor_task_id is None:
        return 0
    for index, record in enumerate(records):
        if record.task_id == cursor_task_id:
            return index
    raise A2ATaskCursorError("A2A task cursor is not valid for this list")


def _validate_durable_run_result_types(value: DurableRunResult) -> None:
    """Keep direct construction as strict as decoded durable documents."""

    if not isinstance(value.text, str):
        raise TypeError("durable run result text must be a string")
    if not isinstance(value.metadata, Mapping):
        raise TypeError("durable run result metadata must be a mapping")
    if not isinstance(value.output, tuple):
        raise TypeError("durable run result output must be a tuple")
    if not isinstance(value.agent_metadata, tuple):
        raise TypeError("durable run result agent_metadata must be a tuple")
    if value.usage is not None and not isinstance(value.usage, TokenUsage):
        raise TypeError("durable run result usage must be TokenUsage")


def _validate_durable_metadata(
    events: tuple[Mapping[str, Any], ...],
    output: tuple[Mapping[str, Any], ...],
    usage: TokenUsage | None,
) -> None:
    """Reject drift between duplicated per-call and aggregate projections."""

    projected = tuple(
        item for item in output if item.get("type") == "agent_metadata"
    )
    if events != projected:
        raise ValueError(
            "durable agent metadata must match metadata entries in output"
        )
    if usage != _aggregate_durable_usage(events):
        raise ValueError("durable run result usage must match its metadata events")


def _captured_runtime_event(
    event: Mapping[str, Any], *, persist_raw: bool
) -> dict[str, Any]:
    """Canonicalize metadata before public projection and preserve other events."""

    if event.get("type") != "agent_metadata":
        return dict(event)
    model = _agent_metadata_from_runtime_event(event)
    if not persist_raw and model.raw is not None:
        model = replace(model, raw=None)
    return model._as_runtime_event(agent=_agent_metadata_agent(event))


def _capture_public_output(
    events: Sequence[Mapping[str, Any]], *, persist_raw: bool
) -> tuple[dict[str, Any], ...]:
    """Create the stable output projection after applying the raw-data policy."""

    if not isinstance(events, Sequence) or isinstance(events, (str, bytes)):
        raise TypeError("durable run result events must be a sequence")
    captured: list[dict[str, Any]] = []
    for event in events:
        if not isinstance(event, Mapping):
            raise TypeError("durable run result events must be mappings")
        captured.append(_captured_runtime_event(event, persist_raw=persist_raw))
    # The transport projector is imported lazily to avoid a module cycle: it
    # imports checkpoint contracts for continuation state.
    from .runtime_continuation import public_output

    return tuple(public_output(captured))


def _normalize_public_output_item(item: Mapping[str, Any]) -> dict[str, Any]:
    """Require stored output entries to remain typed JSON objects."""

    if not isinstance(item, Mapping):
        raise TypeError("durable run result output items must be mappings")
    normalized = json_value(item)
    item_type = normalized.get("type")
    if not isinstance(item_type, str) or not item_type:
        raise ValueError("durable run result output items require a type")
    if item_type == "agent_metadata":
        return _normalize_agent_metadata_event(normalized)
    return normalized


def _normalize_agent_metadata_event(event: Mapping[str, Any]) -> dict[str, Any]:
    """Validate a stored per-call event and discard unrecognized fields."""

    if not isinstance(event, Mapping):
        raise TypeError("durable agent metadata events must be mappings")
    if event.get("type") != "agent_metadata":
        raise ValueError("durable agent metadata events must use agent_metadata type")
    allowed = {
        "type",
        "agent",
        "framework",
        "usage",
        "model",
        "provider",
        "finishReason",
        "raw",
    }
    if not set(event) <= allowed:
        raise ValueError("durable agent metadata event has unknown fields")
    framework = event.get("framework")
    if not isinstance(framework, str) or not framework:
        raise ValueError("durable agent metadata framework must be non-empty")
    usage_value = event.get("usage")
    raw = event.get("raw")
    model = AgentMetadata(
        framework=framework,
        usage=None if usage_value is None else TokenUsage.from_dict(usage_value),
        model=_optional_durable_text(event.get("model"), "model"),
        provider=_optional_durable_text(event.get("provider"), "provider"),
        finish_reason=_optional_durable_text(
            event.get("finishReason"), "finishReason"
        ),
        raw=None if raw is None else _durable_raw_metadata(raw),
    )
    return _public_agent_metadata_event(model, agent=_agent_metadata_agent(event))


def _public_agent_metadata_event(
    model: AgentMetadata, *, agent: str | None
) -> dict[str, Any]:
    """Store only the stable public projection of one model call."""

    event = {"type": "agent_metadata", **model.as_dict()}
    if agent is not None:
        event["agent"] = agent
    return event


def _optional_durable_text(value: Any, field_name: str) -> str | None:
    """Reject malformed stored labels instead of silently dropping corruption."""

    if value is None:
        return None
    if not isinstance(value, str) or not value:
        raise ValueError(f"durable agent metadata {field_name} must be non-empty")
    return value


def _durable_raw_metadata(value: Any) -> Mapping[str, Any]:
    """Require raw provider metadata to remain a JSON object."""

    if not isinstance(value, Mapping):
        raise TypeError("raw agent metadata must be a mapping")
    normalized = json_value(value)
    return normalized


def _aggregate_durable_usage(
    events: Sequence[Mapping[str, Any]],
) -> TokenUsage | None:
    """Sum public per-call usage while retaining the stored aggregate contract."""

    values = [
        TokenUsage.from_dict(usage)
        for event in events
        if isinstance((usage := event.get("usage")), Mapping)
    ]
    if not values:
        return None
    return TokenUsage(
        input_tokens=sum(value.input_tokens for value in values),
        output_tokens=sum(value.output_tokens for value in values),
        total_tokens=sum(value.total_tokens for value in values),
    )


def _agent_metadata_agent(event: Mapping[str, Any]) -> str | None:
    """Preserve an optional non-empty agent label on a per-call event."""

    agent = event.get("agent")
    if agent is None:
        return None
    if not isinstance(agent, str) or not agent:
        raise ValueError("durable agent metadata agent must be non-empty")
    return agent


def _durable_run_result_bytes(result: DurableRunResult) -> bytes:
    """Encode one deterministic result document after enforcing its byte cap."""

    return _encode_durable_run_result(result.as_dict())


def _encode_durable_run_result(value: Mapping[str, Any]) -> bytes:
    """Encode one JSON object and enforce the shared durable-result byte cap."""

    encoded = json.dumps(
        value,
        ensure_ascii=False,
        separators=(",", ":"),
        sort_keys=True,
    ).encode("utf-8")
    if len(encoded) > _MAX_DURABLE_RUN_RESULT_BYTES:
        raise ValueError(
            "durable run result exceeds "
            f"{_MAX_DURABLE_RUN_RESULT_BYTES} encoded bytes"
        )
    return encoded


def _durable_run_result_from_bytes(payload: bytes) -> DurableRunResult:
    """Reject oversized, malformed, or non-object checkpoint documents."""

    if not isinstance(payload, bytes):
        raise TypeError("durable run result payload must be bytes")
    if len(payload) > _MAX_DURABLE_RUN_RESULT_BYTES:
        raise ValueError(
            "durable run result exceeds "
            f"{_MAX_DURABLE_RUN_RESULT_BYTES} encoded bytes"
        )
    try:
        value = json.loads(payload.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise ValueError("durable run result checkpoint is not valid JSON") from exc
    if not isinstance(value, Mapping):
        raise TypeError("durable run result checkpoint must contain an object")
    return DurableRunResult.from_dict(value)


def _a2a_task_key(record: A2ATaskRecord) -> tuple[str, str, str]:
    """Return the complete task identity, including its compiled application."""

    return record.application_id, record.user_id, record.task_id


def _parse_optional_timestamp(value: str | None) -> datetime | None:
    """Parse one UTC timestamp without accepting ambiguous naive values."""

    if value is None:
        return None
    if not isinstance(value, str) or not value.strip():
        raise ValueError("A2A task timestamp must be a non-empty ISO timestamp")
    try:
        parsed = datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError as exc:
        raise ValueError("A2A task timestamp must be valid ISO-8601") from exc
    if parsed.tzinfo is None:
        raise ValueError("A2A task timestamp must include a timezone")
    return parsed.astimezone(timezone.utc)


def _audit_a2a_task(operation: str, outcome: str, backend: str) -> None:
    """Audit durable task mutations without logging owner IDs or protobuf data."""

    _AUDIT.info(
        f"a2a.task_{operation}",
        operation=f"a2a.task_{operation}",
        trigger="agent",
        outcome=outcome,
        backend=backend,
    )


def _audit(record: RunRecord, operation: str, outcome: str) -> None:
    """Emit mutation identity while excluding checkpoint and customer payloads."""

    # Framework payloads can contain prompts, tool arguments, and credentials.
    # The audit boundary records only stable execution identity and state.
    _AUDIT.info(
        f"checkpoint.{operation}",
        operation=operation,
        trigger="agent",
        outcome=outcome,
        framework=record.framework,
        application_id=record.application_id,
    )


def _timestamp() -> str:
    return datetime.now(timezone.utc).isoformat()


__all__ = [
    "A2ATaskConflictError",
    "A2ATaskCursorError",
    "A2ATaskPage",
    "A2ATaskPersistence",
    "A2ATaskRecord",
    "CheckpointConflictError",
    "CheckpointError",
    "CheckpointAuthority",
    "CheckpointRecord",
    "CheckpointStore",
    "CheckpointWrite",
    "HarnestStore",
    "FrameworkStorage",
    "MemoryStore",
    "PendingAction",
    "RunRecord",
    "RunScope",
    "RunStatus",
    "checkpoint_metadata",
]

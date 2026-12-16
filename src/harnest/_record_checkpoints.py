"""Run ownership, checkpoint history and pending writes over tier-two records."""

from __future__ import annotations

import base64
from collections.abc import AsyncIterator, Mapping, Sequence
from contextvars import ContextVar
from dataclasses import asdict, replace
import hashlib
import json
import time
from typing import Any, TYPE_CHECKING
import uuid

from ._durability_records import DurableRecords
from ._durability_types import Record
from .frameworks.base import FrameworkName

if TYPE_CHECKING:
    from . import checkpoint as cp


# Native saver tasks inherit the attempt that started them. A later takeover
# changes the run document, fencing late writes even after a network partition.
OWNER: ContextVar[tuple[str, str] | None] = ContextVar("checkpoint_owner", default=None)


def _owner(run_id: str) -> str | None:
    """Do not propagate an attempt token into a nested invocation."""

    current = OWNER.get()
    return current[1] if current and current[0] == run_id else None


def digest(*parts: str) -> str:
    """Use a framed identity so arbitrary application IDs cannot alias."""

    return hashlib.sha256(json.dumps(parts, separators=(",", ":")).encode()).hexdigest()


def session_key(scope: cp.RunScope) -> str:
    """One CAS slot enforces exclusivity across all replicas for this session."""

    return digest(scope.application_id, scope.user_id, scope.session_id)


def archive_key(scope: cp.RunScope) -> str:
    """Address a terminal run after its session has moved to another turn."""

    return session_key(scope) + "/" + digest(scope.run_id)


def run_of(row: Record) -> cp.RunRecord:
    """Reconstruct the portable status without exposing continuation payloads."""

    from . import checkpoint as cp

    data = dict(row.value["run"])
    action = data.pop("pending_action")
    return cp.RunRecord(**data, pending_action=cp.PendingAction(**action) if action else None)


def _encode(value: cp.CheckpointRecord | cp.CheckpointWrite) -> dict[str, Any]:
    """Keep opaque framework bytes out of the JSON contract."""

    return {
        k: base64.b64encode(v).decode("ascii") if isinstance(v, bytes) else v
        for k, v in asdict(value).items()
    }


def _decode(value: Mapping[str, Any]) -> dict[str, Any]:
    """Reject damaged binary fields before invoking framework deserializers."""

    return {
        k: base64.b64decode(v, validate=True) if k in {"payload", "versions", "metadata"} else v
        for k, v in value.items()
    }


def _changed(
    run: cp.RunRecord, status: cp.RunStatus, pending: cp.PendingAction | None = None
) -> cp.RunRecord:
    """Advance the public revision only when the run changes state."""

    from . import checkpoint as cp

    return replace(
        run,
        status=status,
        pending_action=pending,
        revision=run.revision + 1,
        updated_at=cp._timestamp(),
    )


class RecordCheckpoints:
    """Publish immutable checkpoint blobs by CAS on the owning run's index.

    The current run lives at the session key. Before a new run replaces a
    terminal one, archive the immutable terminal index. A crash between the
    two writes leaves the same run readable at either key.
    """

    _checkpoint_gateway: DurableRecords | None = None
    _checkpoint_ttl: int | None = None
    _retention: int | None = None
    _timer_scope: str | None = None
    _session_applications: frozenset[str] = frozenset()

    @property
    def _records_api(self) -> DurableRecords:
        """Combined stores are their own provider unless bound to a codec."""

        if self._checkpoint_gateway is None:
            self._checkpoint_gateway = DurableRecords(self)
        return self._checkpoint_gateway

    async def begin_run(
        self,
        *,
        application_id: str,
        user_id: str,
        session_id: str,
        run_id: str,
        framework: FrameworkName,
    ) -> cp.RunRecord:
        """Reserve the single session slot, preserving completed invocation IDs."""

        from . import checkpoint as cp

        run = cp.RunRecord(application_id, user_id, session_id, run_id, framework)
        key = session_key(run.scope)
        while True:
            current = await self._records_api.get_record("run_state", key)
            if current is None and isinstance(self, cp.SessionStore):
                # The session ID alone cannot be reversed into a checkpoint key.
                from ._session_cleanup import index_application

                await index_application(self, application_id, user_id, session_id)
            previous = await self._previous(current, run)
            if previous is not None:
                return previous
            value = {
                "run": asdict(run),
                "prefix": archive_key(run.scope) + "/" + uuid.uuid4().hex + "/",
                "history": {},
                "writes": {},
                "waits": {},
                "next": 0,
                "owner": _owner(run_id),
            }
            if await self._records_api.put_record(
                "run_state",
                key,
                value,
                # One deadline keeps the index, payloads and provider aliases
                # together even when a terminal run moves to the archive.
                expires_at=time.time() + self._checkpoint_ttl if self._checkpoint_ttl else None,
                if_absent=current is None,
                expected_version=current.version if current else None,
            ):
                cp._audit(run, "run_started", "committed")
                return run

    async def _previous(self, current: Record | None, run: cp.RunRecord) -> cp.RunRecord | None:
        """Return idempotent retries and archive a terminal predecessor before reuse."""

        from . import checkpoint as cp

        existing = await self._lookup(run.scope, current)
        if existing:
            return cp._validate_same_run(run_of(existing), *cp._run_key(run), run.framework)
        if current is None:
            return None
        previous = run_of(current)
        if previous.status not in cp._TERMINAL:
            raise cp.CheckpointConflictError("session already has an active checkpoint run")
        await self._records_api.put_record(
            "run_archive",
            archive_key(previous.scope),
            current.value,
            expires_at=current.expires_at,
            if_absent=True,
        )
        return None

    async def _lookup(self, scope: cp.RunScope, current: Record | None) -> Record | None:
        """Read the active slot first to avoid a gap during archival."""

        if current and run_of(current).scope == scope:
            return current
        return await self._records_api.get_record("run_archive", archive_key(scope))

    async def _row(self, scope: cp.RunScope) -> Record | None:
        """Read only records within the full ownership scope."""

        return await self._lookup(
            scope, await self._records_api.get_record("run_state", session_key(scope))
        )

    async def _required(self, scope: cp.RunScope) -> Record:
        """Hide the distinction between a missing and a foreign run."""

        row = await self._row(scope)
        if row is None:
            raise KeyError("checkpoint run not found")
        return row

    async def take_over(self, scope: cp.RunScope, token: str) -> bool:
        """Fence the previous execution before reading the resumed checkpoint."""

        row = await self._row(scope)
        if row is None or run_of(row).status != "running":
            return False
        return await self._commit(row, owner=token)

    async def _commit(self, row: Record, **fields: Any) -> bool:
        """Publish a complete state change only against the revision just read."""

        from . import checkpoint as cp

        owner = _owner(row.value["run"]["run_id"])
        if owner is not None and owner != row.value["owner"]:
            raise cp.CheckpointConflictError("run ownership changed")
        if row.kind != "run_state":
            raise cp.CheckpointConflictError("checkpoint run is already terminal")
        return (
            await self._records_api.put_record(
                row.kind,
                row.key,
                {**row.value, **fields},
                expires_at=self._expiry(row, fields),
                expected_version=row.version,
            )
            is not None
        )

    def _expiry(self, row: Record, fields: dict[str, Any]) -> float | None:
        """A running or suspended run must not age out before completion."""
        if self._retention and fields.get("run", {}).get("status") in {
            "completed",
            "cancelled",
            "failed",
        }:
            return time.time() + self._retention
        return row.expires_at

    async def _retain(self, row: Record, run: cp.RunRecord) -> None:
        """Apply the configured retention period to the whole generation."""
        if not self._retention or run.status not in {"completed", "cancelled", "failed"}:
            return
        from ._journal import expire_prefix, prefix, retain_results

        deadline = time.time() + self._retention
        await expire_prefix(self._records_api, "checkpoint", row.value["prefix"], deadline)
        key = prefix(run.application_id, run.user_id, run.session_id, run.run_id)
        if run.status in {"cancelled", "failed"}:
            from ._wake import discard_waits

            await discard_waits(self._records_api, self._timer_scope or run.application_id, key, task=False)
        await retain_results(self._records_api, key, deadline)

    async def get_run(self, *, scope: cp.RunScope) -> cp.RunRecord | None:
        """Read the portable status for an exact session and invocation."""

        row = await self._row(scope)
        return run_of(row) if row else None

    async def transition(
        self,
        *,
        scope: cp.RunScope,
        expected_status: cp.RunStatus,
        status: cp.RunStatus,
        pending_action: cp.PendingAction | None = None,
    ) -> cp.RunRecord:
        """Check the state machine and retry only concurrent unrelated writes."""

        from . import checkpoint as cp

        cp._validate_transition(expected_status, status, pending_action)
        while True:
            row = await self._required(scope)
            run = run_of(row)
            if run.status != expected_status:
                raise cp.CheckpointConflictError("checkpoint run status changed")
            updated = _changed(run, status, pending_action)
            if await self._commit(row, run=asdict(updated)):
                cp._audit(updated, f"run_{status}", "committed")
                await self._retain(row, updated)
                return updated

    async def put(
        self, checkpoint: cp.CheckpointRecord, *, scope: cp.RunScope, expected_revision: int | None
    ) -> cp.CheckpointRecord:
        """Stage bytes separately so the 4 MiB cap applies per checkpoint."""

        from . import checkpoint as cp

        cp._require_checkpoint_scope(checkpoint, scope)
        while True:
            row = await self._required(scope)
            run = run_of(row)
            cp._require_running(run)
            history = row.value["history"]
            entries = history.setdefault(checkpoint.namespace, {})
            current = entries.get(checkpoint.checkpoint_id)
            if (current["revision"] if current else None) != expected_revision:
                raise cp.CheckpointConflictError("checkpoint revision changed")
            revision = row.value["next"]
            stored = replace(checkpoint, revision=revision)
            key = (
                row.value["prefix"]
                + digest(checkpoint.namespace)
                + f"/{10**19 - revision:020d}/"
                + uuid.uuid4().hex
            )
            entries[checkpoint.checkpoint_id] = {"revision": revision, "key": key}
            if await self._publish(row, key, _encode(stored), history=history, next=revision + 1):
                cp._audit(run, "checkpoint_saved", "committed")
                return stored

    async def _publish(self, row: Record, key: str, value: Any, **fields: Any) -> bool:
        """Losing CAS writers may discard only their own unpublished blobs."""

        await self._records_api.put_record(
            "checkpoint", key, value, expires_at=row.expires_at, if_absent=True
        )
        if await self._commit(row, **fields):
            return True
        await self._records_api.delete_record("checkpoint", key)
        return False

    async def get_checkpoint(
        self, *, scope: cp.RunScope, checkpoint_id: str | None = None, namespace: str = ""
    ) -> cp.CheckpointRecord | None:
        """Read a single committed entry even during concurrent publication."""

        from . import checkpoint as cp

        row = await self._row(scope)
        if row is None:
            return None
        entries = row.value["history"].get(namespace, {})
        if checkpoint_id is None:
            entry = max(entries.values(), key=lambda item: item["revision"], default=None)
        else:
            entry = entries.get(checkpoint_id)
        if entry is None:
            return None
        blob = await self._records_api.get_record("checkpoint", entry["key"])
        if blob is None:
            raise cp.CheckpointError("missing checkpoint payload")
        return cp.CheckpointRecord(**_decode(blob.value))

    async def list_checkpoints(
        self,
        *,
        scope: cp.RunScope,
        namespace: str | None = None,
        before: str | None = None,
        limit: int = 20,
    ) -> AsyncIterator[cp.CheckpointRecord]:
        """Fetch the selected history page together without per-item queries."""

        from . import checkpoint as cp

        if limit < 1:
            raise ValueError("checkpoint list limit must be positive")
        row = await self._row(scope)
        if row is None:
            return
        history = row.value["history"]
        groups = history.values() if namespace is None else [history.get(namespace, {})]
        entries = (
            entry
            for items in groups
            for identity, entry in items.items()
            if before is None or identity < before
        )
        page = sorted(entries, key=lambda item: item["revision"], reverse=True)[:limit]
        keys = [entry["key"] for entry in page]
        blobs = await self._records_api.read_many("checkpoint", keys)
        for key in keys:
            yield cp.CheckpointRecord(**_decode(blobs[key].value))

    async def put_writes(
        self, *, scope: cp.RunScope, checkpoint_id: str, writes: Sequence[cp.CheckpointWrite]
    ) -> None:
        """Merge parallel branches without repeating an existing task/channel pair."""

        from . import checkpoint as cp

        while True:
            row = await self._required(scope)
            run = run_of(row)
            cp._require_running(run)
            index = row.value["writes"]
            entries = index.setdefault(checkpoint_id, {})
            key = row.value["prefix"] + "writes/" + uuid.uuid4().hex
            batch = []
            for item in writes:
                identity = digest(item.task_id, item.channel)
                if identity not in entries:
                    entries[identity] = key
                    batch.append(_encode(item))
            if not batch or await self._publish(row, key, batch, writes=index):
                cp._audit(run, "writes_saved", "committed")
                return

    async def get_writes(
        self, *, scope: cp.RunScope, checkpoint_id: str
    ) -> Sequence[cp.CheckpointWrite]:
        """Read all published branches for one checkpoint."""

        return (await self.get_writes_batch(scope=scope, checkpoint_ids=[checkpoint_id])).get(
            checkpoint_id, ()
        )

    async def get_writes_batch(
        self, *, scope: cp.RunScope, checkpoint_ids: Sequence[str]
    ) -> Mapping[str, Sequence[cp.CheckpointWrite]]:
        """Read the requested checkpoint branches as one bounded set."""

        from . import checkpoint as cp

        row = await self._row(scope)
        if row is None:
            return {}
        groups = {
            identity: tuple(dict.fromkeys(row.value["writes"].get(identity, {}).values()))
            for identity in checkpoint_ids
        }
        blobs = await self._records_api.read_many(
            "checkpoint", [key for keys in groups.values() for key in keys]
        )
        return {
            identity: tuple(
                cp.CheckpointWrite(**_decode(item)) for key in keys for item in blobs[key].value
            )
            for identity, keys in groups.items()
        }

    async def delete_run(self, *, scope: cp.RunScope) -> None:
        """Unpublish the owned generation before reclaiming its private blobs."""

        from . import checkpoint as cp

        row = await self._row(scope)
        if row is None:
            return
        if not await self._records_api.delete_record(
            row.kind, row.key, expected_version=row.version
        ):
            raise cp.CheckpointConflictError("checkpoint run changed during deletion")
        from ._record_waits import remove_indexes

        for wait in row.value["waits"].values():
            await remove_indexes(self._records_api, wait)
        while True:
            page = await self._records_api.list_records(
                "checkpoint", row.value["prefix"], limit=100
            )
            for blob in page.records:
                await self._records_api.delete_record(blob.kind, blob.key)
            if page.next_cursor is None:
                break
        cp._audit(run_of(row), "run_deleted", "committed")

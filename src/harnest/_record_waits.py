"""Provider continuation indexes and atomic run/wait transitions on durability records."""

from __future__ import annotations

from collections.abc import Sequence
from dataclasses import asdict, replace
from typing import Any, TYPE_CHECKING

from ._durability_records import DurableRecords
from ._durability_types import Record
from ._record_checkpoints import RecordCheckpoints, _changed, digest, run_of, session_key

if TYPE_CHECKING:
    from . import checkpoint as cp
    from . import continuation as c


def _prefix(application: str, provider: str) -> str:
    """Keep provider discovery scoped while preserving continuation ID ordering."""

    return digest(application, provider) + "/"


def _pack(record: c.ContinuationRecord, external_id: str) -> dict[str, Any]:
    """Preserve the private grants and versioned resume artifact in the encrypted value."""

    data = asdict(record)
    data["resume"] = record.resume.public_dict() if record.resume else None
    data["principal_grants"] = (
        record.principal_grants.private_dict() if record.principal_grants else None
    )
    return {"record": data, "external_id": external_id}


def _unpack(value: dict[str, Any]) -> c.ProviderPendingContinuation:
    """Reconstitute typed private fields and reject malformed grant snapshots."""

    from . import continuation as c

    data = dict(value["record"])
    if data["failure"] is not None:
        data["failure"] = c.ContinuationFailure(**data["failure"])
    if data["resume"] is not None:
        data["resume"] = c.ResumeArtifact.from_mapping(data["resume"])
    if data["principal_grants"] is not None:
        data["principal_grants"] = c.PrincipalGrantSnapshot.from_mapping(data["principal_grants"])
    return c.ProviderPendingContinuation(c.ContinuationRecord(**data), value["external_id"])


def _pending_key(record: c.ContinuationRecord) -> str:
    """Use the opaque continuation ID as a provider-scoped keyset cursor."""

    return _prefix(record.application_id, record.provider) + record.continuation_id


async def remove_indexes(records: DurableRecords, wait: dict[str, Any]) -> None:
    """Release only aliases that still identify the deleted wait."""

    item = _unpack(wait)
    record = item.record
    key = digest(record.application_id, record.provider, item.external_id)
    await records.delete_record("wait", _pending_key(record))
    alias = await records.get_record("wait_external", key)
    if alias and alias.value["id"] == record.continuation_id:
        await records.delete_record(alias.kind, key, expected_version=alias.version)


class RecordWaits(RecordCheckpoints):
    """Keep the run and its wait in one CAS document. Indexes are hints only."""

    async def suspend_continuation(
        self, *, record: c.ContinuationRecord, external_id: str
    ) -> c.ContinuationRecord:
        """Reserve provider identity before publishing the atomic waiting transition."""

        from . import continuation as c

        row = await self._row(record.scope)
        if row is None or run_of(row).status != "running":
            raise c.ContinuationConflictError("continuation run is not running")
        key = digest(record.application_id, record.provider, external_id)
        index = {"scope": asdict(record.scope), "id": record.continuation_id}
        alias = await self._records_api.put_record(
            "wait_external", key, index, expires_at=row.expires_at, if_absent=True
        )
        if alias is None:
            raise c.ContinuationConflictError("continuation already exists")
        pending = await self._records_api.put_record(
            "wait", _pending_key(record), index, expires_at=row.expires_at, if_absent=True
        )
        if pending is not None and await self._suspend(row, record, external_id):
            c.audit_continuation("suspended", "committed", "durability")
            return record
        # A losing claimant must not delete the winner's mapping.
        await self._records_api.delete_record(alias.kind, alias.key, expected_version=alias.version)
        if pending is not None:
            await self._records_api.delete_record(
                pending.kind, pending.key, expected_version=pending.version
            )
        raise c.ContinuationConflictError("continuation state changed")

    async def _suspend(self, row: Record, record: c.ContinuationRecord, external_id: str) -> bool:
        """Retry publication when a native checkpoint races the suspension."""

        while row and run_of(row).status == "running":
            waits = row.value["waits"]
            if record.continuation_id in waits:
                return False
            waits[record.continuation_id] = _pack(record, external_id)
            updated = _changed(run_of(row), "waiting", record.pending_action)
            if await self._commit(row, waits=waits, run=asdict(updated)):
                return True
            row = await self._row(record.scope)
        return False

    async def get_continuation(
        self, *, scope: cp.RunScope, continuation_id: str
    ) -> c.ContinuationRecord | None:
        """Read the authoritative wait within its complete invocation scope."""

        row = await self._row(scope)
        wait = row.value["waits"].get(continuation_id) if row else None
        return _unpack(wait).record if wait else None

    async def get_provider_continuation(
        self, *, scope: cp.RunScope, provider: str, continuation_id: str
    ) -> c.ProviderPendingContinuation | None:
        """Expose private external IDs only to the provider that registered them."""

        row = await self._row(scope)
        wait = row.value["waits"].get(continuation_id) if row else None
        return _unpack(wait) if wait and wait["record"]["provider"] == provider else None

    async def get_continuation_by_external_id(
        self, *, application_id: str, provider: str, external_id: str
    ) -> c.ProviderPendingContinuation | None:
        """Resolve a scoped provider alias through the committed run."""

        from . import checkpoint as cp

        alias = await self._records_api.get_record(
            "wait_external", digest(application_id, provider, external_id)
        )
        if alias is None:
            return None
        item = await self.get_provider_continuation(
            scope=cp.RunScope(**alias.value["scope"]),
            provider=provider,
            continuation_id=alias.value["id"],
        )
        return item if item and item.external_id == external_id else None

    async def list_pending_continuations(
        self, *, application_id: str, provider: str, after: str | None = None, limit: int = 100
    ) -> Sequence[c.ProviderPendingContinuation]:
        """Batch-validate a provider page against active run state before reconciliation."""

        from . import checkpoint as cp
        from . import continuation as c

        c._require_page(after, limit)
        prefix = _prefix(application_id, provider)
        cursor = prefix + after if after else None
        result = []
        while len(result) < limit:
            page = await self._records_api.list_records(
                "wait", prefix, limit=limit - len(result), cursor=cursor
            )
            keys = [session_key(cp.RunScope(**item.value["scope"])) for item in page.records]
            rows = await self._records_api.read_many("run_state", keys)
            for item, key in zip(page.records, keys):
                row = rows.get(key)
                wait = row.value["waits"].get(item.value["id"]) if row else None
                if wait and wait["record"]["status"] == "pending":
                    result.append(_unpack(wait))
            cursor = page.next_cursor
            if cursor is None:
                break
        return tuple(result)

    async def resolve_continuation(
        self,
        *,
        scope: cp.RunScope,
        provider: str,
        external_id: str,
        schema_id: str,
        result: Any = None,
        failure: c.ContinuationFailure | None = None,
    ) -> c.ContinuationRecord:
        """Complete only a pending wait matching both provider and result schema."""

        from . import continuation as c

        result, failure = c._validated_resolution(result, failure)
        item = await self.get_continuation_by_external_id(
            application_id=scope.application_id, provider=provider, external_id=external_id
        )
        if item is None or item.record.scope != scope or item.record.schema_id != schema_id:
            raise c.ContinuationConflictError("continuation state changed")
        return await self._mutate(
            scope,
            provider,
            item.record.continuation_id,
            item.record.revision,
            "resolved",
            result=result,
            failure=failure,
            status="failed" if failure else "completed",
        )

    async def cancel_continuation(
        self,
        *,
        scope: cp.RunScope,
        provider: str,
        continuation_id: str,
        expected_revision: int,
        failure: c.ContinuationFailure,
    ) -> c.ContinuationRecord:
        """Cancel the exact pending wait together with its run."""

        from . import continuation as c

        if not isinstance(failure, c.ContinuationFailure):
            raise TypeError("continuation cancellation failure is invalid")
        return await self._mutate(
            scope,
            provider,
            continuation_id,
            expected_revision,
            "cancelled",
            status="failed",
            failure=failure,
        )

    async def claim_continuation(
        self, *, scope: cp.RunScope, provider: str, continuation_id: str, expected_revision: int
    ) -> c.ContinuationRecord:
        """Resume the owning run exactly once for an armed outcome."""

        return await self._mutate(
            scope, provider, continuation_id, expected_revision, "claimed", status="claimed"
        )

    async def arm_continuation(
        self, *, scope: cp.RunScope, provider: str, continuation_id: str, expected_revision: int
    ) -> c.ContinuationRecord:
        """Make an outcome claimable only after native suspension succeeds."""

        return await self._mutate(
            scope, provider, continuation_id, expected_revision, "armed", ready=True
        )

    async def _mutate(
        self,
        scope: cp.RunScope,
        provider: str,
        identity: str,
        revision: int,
        action: str,
        **fields: Any,
    ) -> c.ContinuationRecord:
        """Commit the provider and run changes together before removing pending indexes."""

        from . import checkpoint as cp
        from . import continuation as c

        while True:
            row = await self._row(scope)
            wait = row.value["waits"].get(identity) if row else None
            if not wait:
                raise c.ContinuationConflictError("continuation state changed")
            item = _unpack(wait)
            run = _transition(run_of(row), item.record, provider, revision, action)
            updated = replace(
                item.record, revision=revision + 1, updated_at=cp._timestamp(), **fields
            )
            waits = row.value["waits"]
            waits[identity] = _pack(updated, item.external_id)
            if await self._commit(row, run=asdict(run), waits=waits):
                c.audit_continuation(action, "committed", "durability")
                if updated.status != "pending":
                    await self._records_api.delete_record("wait", _pending_key(updated))
                return updated


def _transition(
    run: cp.RunRecord, wait: c.ContinuationRecord, provider: str, revision: int, action: str
) -> cp.RunRecord:
    """Enforce revision fencing and the wait state machine independently of I/O."""

    from . import checkpoint as cp
    from . import continuation as c

    if (wait.provider, wait.revision) != (provider, revision):
        raise c.ContinuationConflictError("continuation state changed")
    identity = wait.continuation_id
    if action == "claimed" and cp._valid_continuation_claim(wait, run, identity, revision):
        return _changed(run, "running")
    if action == "cancelled" and cp._valid_continuation_cancel(
        wait, run, provider, identity, revision
    ):
        return _changed(run, "cancelled")
    if action == "armed" and _can_arm(wait):
        return run
    if action == "resolved" and wait.status == "pending":
        return run
    raise c.ContinuationConflictError("continuation state changed")


def _can_arm(wait: c.ContinuationRecord) -> bool:
    """An early provider result may arrive before native suspension completes."""

    return not wait.ready and wait.status != "claimed"

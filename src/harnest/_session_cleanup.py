"""Reclaim the execution records owned by a deleted session across session and durability providers."""

from __future__ import annotations

from collections.abc import AsyncIterator
from typing import Any

from ._durability_records import DurableRecords
from ._durability_types import Record
from ._journal import RESULT_KINDS, prefix
from ._record_checkpoints import digest, run_of
from ._wake import discard_timers, discard_waits
from .checkpoint import CheckpointConflictError, RecordStore, RunScope
from .session import _SessionActivity
from .runtime_event_log import EVENT_KIND
from .runtime_run_ownership import RUN_KIND, run_key_for


def link_history(application: Any, records: DurableRecords) -> bool:
    """Lend the active, codec-aware gateway to a separate built-in session authority."""
    sessions = getattr(application, "session_store", None)
    if not isinstance(sessions, _SessionActivity) or sessions is records.store:
        return False
    # The runtime registry retains lifecycle ownership of both pools.
    sessions._linked_history[application.name] = records
    return True


async def index_application(store: Any, app: str, user: str, session: str) -> None:
    """Remember the application across restarts without enumerating other tenants."""
    key = digest(user, session) + "/" + digest(app)
    await store._records_api.put_record("session_app", key, {"app": app}, if_absent=True)


async def _rows(records: DurableRecords, kind: str, key: str) -> AsyncIterator[Record]:
    """Use keyset pages so deleting a page never skips the next one."""
    cursor = None
    while True:
        page = await records.list_records(kind, key, limit=100, cursor=cursor)
        for row in page.records:
            yield row
        cursor = page.next_cursor
        if cursor is None:
            return


async def _remove(records: DurableRecords, row: Record) -> None:
    """Do not report successful deletion over a concurrent writer."""
    if not await records.delete_record(row.kind, row.key, expected_version=row.version):
        if await records.get_record(row.kind, row.key) is not None:
            raise CheckpointConflictError("session changed during deletion")


def tool_kinds(app: str) -> tuple[str, str]:
    """Keep standalone queue names stable across workers and session deletion."""
    suffix = digest(app)[:48]
    return "marked_tool." + suffix, "tool_wait." + suffix


def session_prefix(user: str, session: str, app: str | None = None) -> str:
    """Preserve combined keys and isolate independent apps sharing a durability backend."""
    return (digest(user, session) if app is None else digest(app, user, session)) + "/"


async def _purge_journal(records: DurableRecords, key: str) -> None:
    """Remove all replayable results in one run or standalone call partition."""
    for kind in RESULT_KINDS:
        async for row in _rows(records, kind, key):
            await _remove(records, row)


async def _purge_tools(records: DurableRecords, base: str) -> None:
    """Fence recovery before removing timers, aliases and retained steps under the lock."""
    async for entry in _rows(records, "session_tool", base):
        key = entry.key[len(base):]
        kind, timer = tool_kinds(entry.value["app"])
        # A worker may claim or renew while waiting for this session lock. Revoke
        # every version of this exact call, including a claim made during deletion.
        await records.delete_record(kind, key)
        await discard_timers(records, timer, key)
        await _purge_journal(records, key)
        # Leave the index discoverable until every dependent deletion succeeds.
        await _remove(records, entry)


async def _purge_run(store: Any, scope: RunScope) -> None:
    """Keep the checkpoint discoverable for retries until its sibling data is gone."""
    records = store._records_api
    args = scope.application_id, scope.user_id, scope.session_id, scope.run_id
    key = run_key_for(*args)
    owner = await records.get_record(RUN_KIND, key)
    if owner is not None:
        await _remove(records, owner)
    journal = prefix(*args)
    await discard_waits(records, scope.application_id, journal, task=False)
    await _purge_journal(records, journal)
    async for row in _rows(records, EVENT_KIND, key + "/"):
        await _remove(records, row)
    await store.delete_run(scope=scope)


async def _purge_tasks(store: Any, app: str, user: str, session: str) -> None:
    """Use Redis's context and status indexes to remove every task membership."""
    while True:
        page = await store.list_a2a_tasks(
            application_id=app, user_id=user, context_id=session, limit=100
        )
        if not page.records:
            return
        for task in page.records:
            await store.delete_a2a_task(application_id=app, user_id=user, task_id=task.task_id)


async def _purge_owners(store: Any, user: str, session: str, base: str) -> None:
    """Release crashed owners that never reached the checkpoint boundary."""
    records = store._records_api
    async for entry in _rows(records, "session_lease", base):
        scope = RunScope(entry.value["app"], user, session, entry.value["run"])
        await _purge_run(store, scope)
        await _remove(records, entry)


async def _purge_application(store: Any, app: str, user: str, session: str) -> None:
    """Clear the current run, prior turns and unpublished snapshots for one application."""
    records = store._records_api
    key = digest(app, user, session)
    current = await records.get_record("run_state", key)
    if current is not None:
        await _purge_run(store, RunScope(app, user, session, run_of(current).run_id))
    async for archived in _rows(records, "run_archive", key + "/"):
        await _purge_run(store, RunScope(app, user, session, run_of(archived).run_id))
    # An interrupted write can leave a blob outside the published generation.
    async for blob in _rows(records, "checkpoint", key + "/"):
        await _remove(records, blob)


async def purge_linked_history(records: DurableRecords, app: str, user: str, session: str) -> None:
    """Use the independent pool without redirecting the session store's own checkpoints."""
    base = session_prefix(user, session, app)
    await _purge_tools(records, base)
    store = RecordStore(records)
    await _purge_owners(store, user, session, base)
    await _purge_application(store, app, user, session)


async def purge_history(store: Any, user: str, session: str, *, tasks: bool = False) -> None:
    """Purge current and archived turns under the session's execution lock."""
    records = store._records_api
    base = session_prefix(user, session)
    await _purge_tools(records, base)
    await _purge_owners(store, user, session, base)
    indexes = {
        row.value["app"]: row
        async for row in _rows(records, "session_app", digest(user, session) + "/")
    }
    for app in store._session_applications.union(indexes):
        await _purge_application(store, app, user, session)
        if tasks:
            await _purge_tasks(store, app, user, session)
        if app in indexes:
            await _remove(records, indexes[app])

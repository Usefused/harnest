"""Route mixed task and schedule collections without probing storage for local IDs."""

from __future__ import annotations

from collections.abc import Sequence
from typing import Any, TYPE_CHECKING

from ._cron_storage import CronRecord
from ._local_work import LocalWork
from ._record_work import RecordWork
from ._task_storage import TaskRecord
from .task_inspection import cron_page, task_page


if TYPE_CHECKING:
    from .task import CompiledTask


class MixedWork:
    """Keep separate admission, scheduling and notification paths for each queue."""

    def __init__(self, work: RecordWork, tasks: Sequence[CompiledTask], retention: int) -> None:
        """Keep replay and leases exclusive to the marked queue."""
        self.durable = work
        local = {t.name: t for t in tasks if not t.definition.durable}
        self.local = LocalWork(tuple(local.values()), retention)
        self.targets = {
            self.local: local,
            self.durable: {t.name: t for t in tasks if t.definition.durable},
        }

    def identity(self, name: str, key: str) -> str:
        """Give local handles a disjoint prefix so reads never consult the provider."""
        return "local_" + key if name in self.targets[self.local] else key

    def queue(self, identity: str) -> LocalWork | RecordWork:
        """Dispatch even after restart when the original local job no longer exists."""
        return self.local if identity.startswith("local_") else self.durable

    async def start(self) -> None:
        """The registry owns the underlying durability provider."""
        await self.local.start()
        await self.durable.start()

    async def close(self) -> None:
        """Release queue state without closing the borrowed durability provider."""
        await self.local.close()
        await self.durable.close()

    async def get_task(self, **query: Any) -> TaskRecord | None:
        """Read only from the job's owner."""
        return await self.queue(query["job_id"]).get_task(**query)

    async def cancel_task(self, **query: Any) -> bool:
        """Revoke only the selected job."""
        return await self.queue(query["job_id"]).cancel_task(**query)

    async def list_task_metadata(self, **query: Any) -> dict[str, Any]:
        """Merge bounded owner pages using the existing exclusive cursor."""
        left = await self.local.list_task_metadata(**query)
        right = await self.durable.list_task_metadata(**query)
        limit = query.get("limit", 100)
        items = sorted(left["items"] + right["items"], key=lambda item: item["job_id"])
        page = task_page(items[:limit], limit)
        page["indexing"] = right["indexing"]
        return page

    async def create_cron(self, record: CronRecord) -> CronRecord:
        """Keep the schedule and its occurrences in the same queue."""
        return await self.queue(record.schedule_id).create_cron(record)

    async def get_cron(self, **query: Any) -> CronRecord | None:
        """Read a schedule without consulting the other queue."""
        return await self.queue(query["schedule_id"]).get_cron(**query)

    async def list_crons(self, **query: Any) -> tuple[CronRecord, ...]:
        """Page across both sets of schedules in stable identity order."""
        left = await self.local.list_crons(**query)
        right = await self.durable.list_crons(**query)
        return tuple(
            sorted(left + right, key=lambda r: r.schedule_id)[: query.get("limit", 100)]
        )

    async def list_cron_metadata(self, **query: Any) -> dict[str, Any]:
        """Preserve metadata-only inspection across both schedule owners."""
        left = await self.local.list_cron_metadata(**query)
        right = await self.durable.list_cron_metadata(**query)
        limit = query.get("limit", 100)
        items = sorted(
            left["items"] + right["items"], key=lambda item: item["schedule_id"]
        )
        return cron_page(items[:limit], limit)

    async def update_cron(self, record: CronRecord, **query: Any) -> CronRecord:
        """Fence concurrent edits in the original queue."""
        return await self.queue(record.schedule_id).update_cron(record, **query)

    async def delete_cron(self, **query: Any) -> bool:
        """Remove the schedule from its original queue."""
        return await self.queue(query["schedule_id"]).delete_cron(**query)


def work_id(store: Any, name: str, key: str) -> str:
    """Preserve existing handles for single-provider and persisted collections."""
    return store.identity(name, key) if isinstance(store, MixedWork) else key

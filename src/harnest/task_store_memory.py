"""Memory task and cron compatibility factory backed by shared durability records."""

from __future__ import annotations

from ._durability_records import DurableRecords
from ._record_work import RecordWork
from .durability_store_memory import MemoryDurabilityStore


class MemoryTaskStore(MemoryDurabilityStore, RecordWork):
    """Share one provider between record operations and the worker facade."""

    def __init__(self) -> None:
        """Keep the original provider constructor and a single lifecycle owner."""
        MemoryDurabilityStore.__init__(self)
        RecordWork.__init__(self, DurableRecords(self))


__all__ = ["MemoryTaskStore"]

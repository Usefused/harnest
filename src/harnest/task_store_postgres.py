"""Postgres task and cron compatibility factory backed by shared durability records."""

from __future__ import annotations

from typing import Any

from ._durability_records import DurableRecords
from ._record_work import RecordWork
from .store_postgres import PostgresStore


class PostgresTaskStore(PostgresStore, RecordWork):
    """Share one provider between record operations and the worker facade."""

    def __init__(
        self,
        dsn: str,
        *,
        pool_options: dict[str, Any] | None = None,
        lease_pool_options: dict[str, Any] | None = None,
        setup_schema: bool = True,
        **kwargs: Any,
    ) -> None:
        """Keep the original provider constructor and a single lifecycle owner."""
        PostgresStore.__init__(
            self,
            dsn,
            pool_options=pool_options,
            lease_pool_options=lease_pool_options,
            setup_schema=setup_schema,
            **kwargs,
        )
        RecordWork.__init__(self, DurableRecords(self))


__all__ = ["PostgresTaskStore"]

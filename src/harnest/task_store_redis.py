"""Redis task and cron compatibility factory backed by shared durability records."""

from __future__ import annotations

from typing import Any, Mapping

from ._durability_records import DurableRecords
from ._record_work import RecordWork
from .store_redis import RedisStore


class RedisTaskStore(RedisStore, RecordWork):
    """Share one provider between record operations and the worker facade."""

    def __init__(
        self,
        url: str,
        *,
        prefix: str = "harnest",
        session_ttl_seconds: int | None = None,
        checkpoint_ttl_seconds: int = 604_800,
        lease_seconds: int = 60,
        lease_wait_seconds: float = 30,
        client_options: Mapping[str, Any] | None = None,
        _client: Any = None,
    ) -> None:
        """Share the client and key prefix between sessions and leased work."""
        RedisStore.__init__(
            self, url, prefix=prefix, session_ttl_seconds=session_ttl_seconds,
            checkpoint_ttl_seconds=checkpoint_ttl_seconds, lease_seconds=lease_seconds,
            lease_wait_seconds=lease_wait_seconds, client_options=client_options, _client=_client,
        )
        RecordWork.__init__(self, DurableRecords(self))


__all__ = ["RedisTaskStore"]

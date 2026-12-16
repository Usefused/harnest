"""Lets the built-in session/checkpoint stores also serve as durability stores."""

from __future__ import annotations

from contextvars import ContextVar
from typing import Any

from ._durability_types import Page, Record


from ._claim_controls import ControlledClaims


_SESSION_ONLY: ContextVar[object | None] = ContextVar("session_only_store", default=None)


async def start_sessions_only(store: Any) -> None:
    """Preserve custom start hooks while skipping built-in record schema setup."""
    token = _SESSION_ONLY.set(store)
    try:
        await store.start()
    finally:
        _SESSION_ONLY.reset(token)


class DurabilityDelegate(ControlledClaims):
    """Forward the durability methods to a record store sharing the host's connection.

    Hosts set ``_durability_records`` and start or close it with their own
    pool or client, so one configured object serves sessions, checkpoints and
    durable records. The ``_record`` method names never collide with the
    session and checkpoint ``get`` and ``put`` APIs.
    """

    _durability_records: Any

    def _sessions_only(self) -> bool:
        """Standalone start still opens both roles for direct store consumers."""
        return _SESSION_ONLY.get() is self

    @property
    def _expiry_source(self) -> object:
        """Share expiry notifications with writes made directly to the record store."""
        return self._durable()

    def _durable(self) -> Any:
        """Return the record store, which hosts create when they start."""

        records = getattr(self, "_durability_records", None)
        if records is None:
            raise RuntimeError(f"{type(self).__name__}.start() must be called before durable records are used")
        return records

    async def get_record(self, kind: str, key: str) -> Record | None:
        """Read one durable record."""

        return await self._durable().get_record(kind, key)

    async def _read_records(self, kind: str, keys: list[str]) -> list[Record | None]:
        """Preserve the built-in provider's batched query path."""

        store = self._durable()
        read = getattr(store, "_read_records", None)
        if read is not None:
            return await read(kind, keys)
        return [await store.get_record(kind, key) for key in keys]

    async def put_record(self, kind: str, key: str, value: Any, **options: Any) -> Record | None:
        """Write one durable record."""

        return await self._durable().put_record(kind, key, value, **options)

    async def delete_record(self, kind: str, key: str, *, expected_version: int | None = None) -> bool:
        """Delete one durable record."""

        return await self._durable().delete_record(
            kind, key, expected_version=expected_version
        )

    async def list_records(self, kind: str, prefix: str, *, limit: int, cursor: str | None = None) -> Page:
        """List durable records by key prefix."""

        return await self._durable().list_records(kind, prefix, limit=limit, cursor=cursor)

    async def claim_due_records(
        self, kind: str, *, now: float, lease_seconds: float, limit: int
    ) -> tuple[Record, ...]:
        """Lease due durable records."""

        return await self._durable().claim_due_records(
            kind, now=now, lease_seconds=lease_seconds, limit=limit
        )

    async def renew_record_lease(
        self, kind: str, key: str, *, lease_token: str, now: float, lease_seconds: float
    ) -> Record | None:
        """Extend one durable record's lease."""

        return await self._durable().renew_record_lease(
            kind, key, lease_token=lease_token, now=now, lease_seconds=lease_seconds
        )

    async def purge_expired_records(self, *, now: float, limit: int) -> int:
        """Delete expired durable records."""

        return await self._durable().purge_expired_records(now=now, limit=limit)


__all__ = ["DurabilityDelegate"]

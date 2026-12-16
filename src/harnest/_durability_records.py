"""Harnest's single gateway to a durability store: codec, tier checks and audit signals."""

from __future__ import annotations

from collections.abc import Awaitable, Callable
from dataclasses import replace
from typing import Any, TypeVar

from ._durability_types import DurabilityCodecError, DurabilityTierError, Page, Record
from ._runtime_events import EXPIRY_TOPIC, publish
from .durability import (
    DurabilityCodec, DurabilityStore, LeasedDurabilityStore, durability_tier,
)
from .logging import get_logger


_T = TypeVar("_T")
_AUDIT = get_logger("durability.audit")


class DurableRecords:
    """Wrap one store so every Harnest feature reads and writes records the same way.

    Values pass through the optional codec before ``put_record`` and after every read,
    so stores never see plaintext when a codec is configured. Mutations emit an
    audit signal after they commit, carrying only the operation, kind, outcome
    and backend class, never keys or values.
    """

    def __init__(self, store: DurabilityStore, *, codec: DurabilityCodec | None = None) -> None:
        """Bind a provider of any supported tier and an optional value codec."""

        if durability_tier(store) < 1:
            raise TypeError("durability store must implement DurabilityStore")
        if codec is not None and not isinstance(codec, DurabilityCodec):
            raise TypeError("durability codec must implement DurabilityCodec")
        self._store = store
        self._codec = codec
        self._backend = type(store).__name__

    @property
    def store(self) -> DurabilityStore:
        """Return the wrapped store for lifecycle ownership."""

        return self._store

    @property
    def expiry_source(self) -> object:
        """Scope retention to the underlying store, shared across all record kinds."""
        return getattr(self._store, "_expiry_source", self._store)

    @property
    def tier(self) -> int:
        """Return the highest tier the wrapped store implements."""

        return durability_tier(self._store)

    def require_tier(self, tier: int, feature: str) -> None:
        """Fail with a named feature when the store cannot support it."""

        if self.tier < tier:
            raise DurabilityTierError(
                f"{feature} needs a tier {tier} durability store; "
                f"{self._backend} implements tier {self.tier}"
            )

    async def get_record(self, kind: str, key: str) -> Record | None:
        """Read and decode one live record."""

        return await self._decoded(await self._store.get_record(kind, key))

    async def read_many(self, kind: str, keys: list[str]) -> dict[str, Record]:
        """Batch selected records on database backends without extending the public contract."""

        result = {}
        read = getattr(self._store, "_read_records", None)
        for offset in range(0, len(keys), 500):
            batch = keys[offset:offset + 500]
            if read is not None:
                rows = await read(kind, batch)
            else:
                rows = [await self._store.get_record(kind, key) for key in batch]
            for row in rows:
                decoded = await self._decoded(row)
                if decoded is not None:
                    result[decoded.key] = decoded
        return result

    async def put_record(self, kind: str, key: str, value: Any, **options: Any) -> Record | None:
        """Notify cleanup only after committing an expiring record and return its original value."""

        stored = await self._encode(kind, key, value)
        written = await self._audited(
            "durability.put", kind, lambda: self._store.put_record(kind, key, stored, **options)
        )
        if written is None:
            return None
        if written.expires_at is not None:
            source = self.expiry_source
            # Stores that track their earliest deadline publish directly on change.
            if getattr(source, "_expiry_delay", None) is None:
                publish(source, EXPIRY_TOPIC, due_at=written.expires_at)
        return replace(written, value=value)

    async def delete_record(self, kind: str, key: str, *, expected_version: int | None = None) -> bool:
        """Delete one record through a tier 2 store."""

        store = self._leased("delete")
        removed = await self._audited(
            "durability.delete", kind,
            lambda: store.delete_record(kind, key, expected_version=expected_version),
        )
        return bool(removed)

    async def list_records(self, kind: str, prefix: str, *, limit: int, cursor: str | None = None) -> Page:
        """List and decode one page of records."""

        page = await self._leased("list").list_records(kind, prefix, limit=limit, cursor=cursor)
        records = [await self._decoded(record) for record in page.records]
        return Page(tuple(record for record in records if record is not None), page.next_cursor)

    async def claim_due_records(
        self, kind: str, *, now: float, lease_seconds: float, limit: int
    ) -> tuple[Record, ...]:
        """Claim and decode due records."""

        store = self._leased("claim_due")
        claimed = await self._audited(
            "durability.claim", kind,
            lambda: store.claim_due_records(kind, now=now, lease_seconds=lease_seconds, limit=limit),
        )
        records = [await self._decoded(record) for record in claimed]
        return tuple(record for record in records if record is not None)

    async def controlled(self,kind: str,controls: Any,**options: Any) -> tuple[Record,...]:
        """Apply the same audit and decode boundary to controlled worker claims."""
        self.require_tier(3,"task controls")
        store: Any=self._store
        claimed=await self._audited("durability.claim",kind,
            lambda:store.claim_due_records_controlled(kind,controls=controls,**options))
        rows=[await self._decoded(record) for record in claimed]
        return tuple(row for row in rows if row is not None)

    async def renew_record_lease(
        self, kind: str, key: str, *, lease_token: str, now: float, lease_seconds: float
    ) -> Record | None:
        """Renew one lease and decode the record."""

        store = self._leased("renew")
        renewed = await store.renew_record_lease(
            kind, key, lease_token=lease_token, now=now, lease_seconds=lease_seconds
        )
        return await self._decoded(renewed)

    async def purge_expired_records(self, *, now: float, limit: int) -> int:
        """Remove a bounded batch of expired records."""

        store = self._leased("purge_expired")
        removed = await self._audited(
            "durability.purge", "all", lambda: store.purge_expired_records(now=now, limit=limit)
        )
        return int(removed)

    def _leased(self, operation: str) -> LeasedDurabilityStore:
        """Return the store as tier 2 or explain which operation needed it."""

        self.require_tier(2, f"durability {operation}")
        return self._store  # type: ignore[return-value]

    async def _encode(self, kind: str, key: str, value: Any) -> Any:
        """Apply the codec; failures carry no payload or exception text."""

        if self._codec is None:
            return value
        try:
            return await self._codec.encode(kind, key, value)
        except Exception:
            raise DurabilityCodecError("durability codec failed to encode a record") from None

    async def _decoded(self, record: Record | None) -> Record | None:
        """Reverse the codec on one record read from the store."""

        if record is None or self._codec is None:
            return record
        try:
            value = await self._codec.decode(record.kind, record.key, record.value)
        except Exception:
            raise DurabilityCodecError("durability codec failed to decode a record") from None
        return replace(record, value=value)

    async def _audited(self, operation: str, kind: str, call: Callable[[], Awaitable[_T]]) -> _T:
        """Audit mutations and failures while keeping empty claims and purges quiet."""

        try:
            result = await call()
        except Exception:
            _audit(operation, kind, "failed", self._backend)
            raise
        # Empty batches change no records. Failed conditional writes still signal conflicts.
        if operation in ("durability.claim", "durability.purge") and not result:
            return result
        outcome = "conflict" if result is None or result is False else "committed"
        _audit(operation, kind, outcome, self._backend)
        return result


def _audit(operation: str, kind: str, outcome: str, backend: str) -> None:
    """Record low-cardinality facts only: never keys, values or exception text."""

    # Queue partitions are deliberately high cardinality and private.
    label = "task" if kind.startswith("task.") else kind
    _AUDIT.info(operation, operation=operation, kind=label, outcome=outcome, backend=backend, trigger="agent")


__all__ = ["DurableRecords"]

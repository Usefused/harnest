"""Portable durability storage: JSON records that Harnest builds durable execution on.

A durability store only saves and reads JSON records atomically. Harnest owns
everything else: which records exist, their keys, replay, recovery, leases and
encryption. Stores declare one of three tiers by the methods they implement:

* ``DurabilityStore`` (tier 1): ``get_record`` and conditional ``put_record``. Enough for
  recording tool and model results.
* ``LeasedDurabilityStore`` (tier 2): adds listing, deletion, atomic claims of
  due records, lease renewal and expiry purging. Needed for crash recovery,
  waits, tasks and cron.
* ``ControlledDurabilityStore`` (tier 3) adds admission control across workers
  for shared concurrency keys, rate limits and priority queues.

Every successful write, claim or renewal increments a record's version, so a
caller holding an older version or lease can never overwrite newer work.
Records whose ``expires_at`` has passed are invisible to reads, lists and
claims, and may be replaced by ``put_record(if_absent=True)``.

Method names carry a ``_record`` suffix so one object can also implement
Harnest's session and checkpoint contracts, whose ``get`` and ``put`` mean
something else.
"""

from __future__ import annotations

from typing import Any, Protocol, runtime_checkable

from ._claim_controls import ClaimControls
from ._durability_types import (
    DurabilityCodecError,
    DurabilityError,
    DurabilityTierError,
    Page,
    Record,
)
from .durability_store_memory import MemoryDurabilityStore
from .durability_store_postgres import PostgresDurabilityStore
from .durability_store_redis import RedisDurabilityStore
from .durability_store_sqlite import SQLiteDurabilityStore


@runtime_checkable
class DurabilityStore(Protocol):
    """Tier 1: atomic conditional JSON writes and reads."""

    async def start(self) -> None:
        """Open resources and create the store's schema if needed."""
        ...

    async def close(self) -> None:
        """Release resources owned by this store."""
        ...

    async def get_record(self, kind: str, key: str) -> Record | None:
        """Return the live record, or None when missing or expired."""
        ...

    async def put_record(
        self,
        kind: str,
        key: str,
        value: Any,
        *,
        if_absent: bool = False,
        expected_version: int | None = None,
        due_at: float | None = None,
        expires_at: float | None = None,
        lease_token: str | None = None,
        lease_expires_at: float | None = None,
    ) -> Record | None:
        """Write the complete record state atomically.

        ``if_absent`` writes only when no live record exists.
        ``expected_version`` writes only when the stored version matches.
        Returns the written record, or None when the condition failed. The
        lease fields replace the stored lease; omitting them clears it.
        """
        ...


@runtime_checkable
class LeasedDurabilityStore(DurabilityStore, Protocol):
    """Tier 2: adds listing, deletion, due-record claims and leases."""

    async def delete_record(
        self, kind: str, key: str, *, expected_version: int | None = None
    ) -> bool:
        """Delete a live record, optionally only at one version."""
        ...

    async def list_records(
        self, kind: str, prefix: str, *, limit: int, cursor: str | None = None
    ) -> Page:
        """Return live records whose key starts with prefix, in key order."""
        ...

    async def claim_due_records(
        self, kind: str, *, now: float, lease_seconds: float, limit: int
    ) -> tuple[Record, ...]:
        """Atomically lease due, unleased (or lease-expired) records.

        Earliest ``due_at`` first. Each claim issues a fresh lease token and
        increments the version. Records with no ``due_at`` are never claimed.
        """
        ...

    async def renew_record_lease(
        self, kind: str, key: str, *, lease_token: str, now: float, lease_seconds: float
    ) -> Record | None:
        """Extend a matching, unexpired lease; stale owners receive None."""
        ...

    async def purge_expired_records(self, *, now: float, limit: int) -> int:
        """Delete up to limit records whose retention has passed."""
        ...


@runtime_checkable
class ControlledDurabilityStore(LeasedDurabilityStore, Protocol):
    """Tier 3 admits work under shared concurrency and rolling rate limits."""

    async def claim_due_records_controlled(
        self, kind: str, *, now: float, lease_seconds: float, limit: int, controls: ClaimControls
    ) -> tuple[Record, ...]:
        """Reserve capacity in the same scope as the leased jobs."""
        ...

    async def update_claim_permit(
        self,
        kind: str,
        *,
        controls: ClaimControls,
        lease_token: str,
        now: float,
        expires_at: float | None,
    ) -> bool:
        """Extend or release the matching concurrency permit."""
        ...


@runtime_checkable
class DurabilityCodec(Protocol):
    """Encrypts or otherwise transforms record values before they are stored.

    Only values pass through the codec. Keys, due times and leases stay readable
    because the store must query them; Harnest keys contain identifiers only.
    The encoded result must itself be JSON. Include a version tag in it so keys
    can be rotated.
    """

    async def encode(self, kind: str, key: str, value: Any) -> Any:
        """Return the JSON value to store."""
        ...

    async def decode(self, kind: str, key: str, value: Any) -> Any:
        """Return the original value from a stored one."""
        ...


def durability_tier(store: object) -> int:
    """Return 3, 2, 1, or 0 for the highest tier the object implements."""

    if isinstance(store, ControlledDurabilityStore):
        return 3
    if isinstance(store, LeasedDurabilityStore):
        return 2
    return 1 if isinstance(store, DurabilityStore) else 0


__all__ = [
    "ClaimControls",
    "ControlledDurabilityStore",
    "DurabilityCodec",
    "DurabilityCodecError",
    "DurabilityError",
    "DurabilityStore",
    "DurabilityTierError",
    "LeasedDurabilityStore",
    "MemoryDurabilityStore",
    "Page",
    "PostgresDurabilityStore",
    "Record",
    "RedisDurabilityStore",
    "SQLiteDurabilityStore",
    "durability_tier",
]

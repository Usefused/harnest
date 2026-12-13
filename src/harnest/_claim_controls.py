"""Distributed admission for prioritized task lanes using versioned, expiring permits."""

from __future__ import annotations

from dataclasses import dataclass
import hashlib
import math
from typing import Any
import uuid

from ._durability_types import Record
from ._durability_validation import require_limit, require_positive, require_time, require_kind


@dataclass(frozen=True, slots=True)
class ClaimControls:
    """A shared concurrency group, rolling rate window and queue priority."""

    concurrency_key: str | None = None
    concurrency_limit: int = 1
    rate_limit: int | None = None
    period_seconds: float = 1
    priority: int = 0

    def __post_init__(self) -> None:
        """Reject ambiguous or unbounded scheduler options at declaration time."""
        if self.concurrency_key is not None:
            if not isinstance(self.concurrency_key, str) or not self.concurrency_key.strip():
                raise ValueError("concurrency_key must be nonempty text")
        elif self.concurrency_limit != 1:
            raise ValueError("concurrency_limit requires concurrency_key")
        require_limit(self.concurrency_limit)
        if self.rate_limit is not None:
            require_limit(self.rate_limit)
        if (
            type(self.period_seconds) not in (int, float)
            or not math.isfinite(self.period_seconds)
            or self.period_seconds <= 0
        ):
            raise ValueError("rate limit period must be positive")
        if type(self.priority) is not int:
            raise TypeError("priority must be an integer")

    @property
    def required(self) -> bool:
        """Keep ordinary tasks available on every tier-two provider."""
        return bool(self.concurrency_key or self.rate_limit or self.priority)


def _group(kind: str, controls: ClaimControls) -> str:
    """Use only opaque control identities in the scheduler metadata."""
    return hashlib.sha256((controls.concurrency_key or kind).encode()).hexdigest()


def _capacity(state: dict[str, Any], controls: ClaimControls, limit: int) -> int:
    """Bound reservations by both available slots and rolling rate permits."""
    if controls.concurrency_key:
        limit = min(limit, controls.concurrency_limit - len(state["leases"]))
    if controls.rate_limit:
        limit = min(limit, controls.rate_limit - len(state["starts"]))
    return max(0, limit)


def _live(row: Record | None, now: float) -> dict[str, Any]:
    """Reclaim abandoned reservations without relying on the worker to close."""
    values = row.value if row else {"leases": {}, "starts": {}}
    return {
        name: {key: end for key, end in entries.items() if end > now}
        for name, entries in values.items()
    }


async def _commit(store: Any, key: str, row: Record | None, state: dict[str, Any]) -> bool:
    """Serialize the cross-replica permit decision with a single conditional write."""
    return (
        await store.put_record(
            "permits",
            key,
            state,
            if_absent=row is None,
            expected_version=row.version if row else None,
        )
        is not None
    )


async def _reserve(
    store: Any, key: str, controls: ClaimControls, limit: int, now: float, seconds: float
) -> list[str]:
    """Reserve before claiming jobs so no two replicas can issue the last permit."""
    while True:
        row = await store.get_record("permits", key)
        state = _live(row, now)
        count = _capacity(state, controls, limit)
        if not count:
            return []
        tickets = [uuid.uuid4().hex for _ in range(count)]
        for ticket in tickets:
            state["leases"][ticket] = now + seconds
            if controls.rate_limit:
                state["starts"][ticket] = now + controls.period_seconds
        if await _commit(store, key, row, state):
            return tickets


async def _assign(store: Any, key: str, tickets: list[str], jobs: tuple[Record, ...]) -> bool:
    """Bind reservations to actual lease tokens and undo unused capacity."""
    while row := await store.get_record("permits", key):
        state = row.value
        if any(t not in state["leases"] for t in tickets):
            return False
        for index, ticket in enumerate(tickets):
            expiry = state["leases"].pop(ticket)
            if index < len(jobs):
                state["leases"][jobs[index].lease_token] = expiry
            else:
                state["starts"].pop(ticket, None)
        if await _commit(store, key, row, state):
            return True
    return False


class ControlledClaims:
    """Tier-three built-in implementation shared by all atomic record backends."""

    async def claim_due_records_controlled(
        self, kind: str, *, now: float, lease_seconds: float, limit: int, controls: ClaimControls
    ) -> tuple[Record, ...]:
        """Return only leased jobs backed by a successful permit reservation."""
        require_kind(kind)
        require_limit(limit)
        require_time(now, "now")
        require_positive(lease_seconds, "lease_seconds")
        if not controls.concurrency_key and not controls.rate_limit:
            return await self.claim_due_records(
                kind, now=now, lease_seconds=lease_seconds, limit=limit
            )
        key = _group(kind, controls)
        tickets = await _reserve(self, key, controls, limit, now, lease_seconds)
        if not tickets:
            return ()
        jobs = await self.claim_due_records(
            kind, now=now, lease_seconds=lease_seconds, limit=len(tickets)
        )
        return jobs if await _assign(self, key, tickets, jobs) else ()

    async def update_claim_permit(
        self,
        kind: str,
        *,
        controls: ClaimControls,
        lease_token: str,
        now: float,
        expires_at: float | None,
    ) -> bool:
        """Renew a live permit or release concurrency while retaining the rate charge."""
        if not controls.concurrency_key and not controls.rate_limit:
            return True
        key = _group(kind, controls)
        while row := await self.get_record("permits", key):
            state = _live(row, now)
            if lease_token not in state["leases"]:
                return False
            if expires_at is None:
                del state["leases"][lease_token]
            else:
                state["leases"][lease_token] = expires_at
            if await _commit(self, key, row, state):
                return True
        return False

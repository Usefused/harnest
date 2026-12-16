"""In-process durability store for tests and local development; nothing survives restart."""

from __future__ import annotations

import asyncio
from collections.abc import Callable
from dataclasses import replace
import itertools
import time
from typing import Any
import uuid

from ._durability_types import Page, Record
from ._runtime_events import EXPIRY_TOPIC, publish
from ._durability_validation import (
    decode_json,
    encode_json,
    require_key,
    require_kind,
    require_limit,
    require_list_options,
    require_positive,
    require_put_options,
    require_time,
    require_version,
)


from ._claim_controls import ControlledClaims


class MemoryDurabilityStore(ControlledClaims):
    """Implement both durability tiers in one process behind a single lock.

    Values are stored as JSON text and decoded on every read, so callers never
    share mutable state with the store and non-JSON values fail at write time
    exactly as they would in a database-backed store.
    """

    def __init__(self, *, clock: Callable[[], float] = time.time) -> None:
        """Start with no pending expirations and use the supplied clock for live reads."""

        self._clock = clock
        self._lock = asyncio.Lock()
        self._rows: dict[str, dict[str, Record]] = {}
        self._next_expiry = float("inf")

    async def start(self) -> None:
        """Satisfy lifecycle ownership without opening external resources."""

    async def close(self) -> None:
        """Release nothing; data lives only as long as this instance."""

    async def get_record(self, kind: str, key: str) -> Record | None:
        """Return a detached copy of the live record."""

        require_kind(kind)
        require_key(key)
        async with self._lock:
            return _public(self._live(kind, key, self._clock()))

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
        """Commit the record and its earliest possible cleanup time under the same lock."""

        require_kind(kind)
        require_key(key)
        require_put_options(
            if_absent=if_absent, expected_version=expected_version, due_at=due_at,
            expires_at=expires_at, lease_token=lease_token, lease_expires_at=lease_expires_at,
        )
        text = encode_json(value)
        async with self._lock:
            current = self._live(kind, key, self._clock())
            if not _condition_holds(current, if_absent, expected_version):
                return None
            stored = self._rows.get(kind, {}).get(key)
            row = Record(
                kind, key, text, _next_version(stored), due_at=due_at,
                lease_token=lease_token, lease_expires_at=lease_expires_at, expires_at=expires_at,
            )
            self._rows.setdefault(kind, {})[key] = row
            # Replacing or deleting the earliest record can only cause one early scan.
            earlier = False
            if expires_at is not None and expires_at < self._next_expiry:
                self._next_expiry = expires_at
                earlier = True
        if earlier:
            publish(self, EXPIRY_TOPIC)
        return _public(row)

    async def delete_record(self, kind: str, key: str, *, expected_version: int | None = None) -> bool:
        """Delete the live record when the optional version matches."""

        require_kind(kind)
        require_key(key)
        require_version(expected_version)
        async with self._lock:
            current = self._live(kind, key, self._clock())
            if current is None or not _version_matches(current, expected_version):
                return False
            del self._rows[kind][key]
            return True

    async def list_records(self, kind: str, prefix: str, *, limit: int, cursor: str | None = None) -> Page:
        """Return live records with the prefix in key order after the cursor."""

        require_list_options(kind, prefix, limit, cursor)
        async with self._lock:
            now = self._clock()
            keys = sorted(
                key for key, row in self._rows.get(kind, {}).items()
                if key.startswith(prefix) and (cursor is None or key > cursor) and _alive(row, now)
            )
            selected = keys[:limit]
            rows = tuple(_public(self._rows[kind][key]) for key in selected)
        next_cursor = selected[-1] if len(keys) > limit else None
        return Page(tuple(row for row in rows if row is not None), next_cursor)

    async def claim_due_records(
        self, kind: str, *, now: float, lease_seconds: float, limit: int
    ) -> tuple[Record, ...]:
        """Lease the earliest due, unowned records inside one critical section."""

        require_kind(kind)
        moment = require_time(now, "now")
        seconds = require_positive(lease_seconds, "lease_seconds")
        require_limit(limit)
        assert moment is not None
        async with self._lock:
            due = sorted(
                (row for row in self._rows.get(kind, {}).values() if _claimable(row, moment)),
                key=lambda row: (row.due_at, row.key),
            )
            claimed = [self._lease(row, moment + seconds) for row in itertools.islice(due, limit)]
        return tuple(row for row in map(_public, claimed) if row is not None)

    async def renew_record_lease(
        self, kind: str, key: str, *, lease_token: str, now: float, lease_seconds: float
    ) -> Record | None:
        """Extend the lease only for its current, unexpired owner."""

        require_kind(kind)
        require_key(key)
        require_key(lease_token, name="lease_token")
        moment = require_time(now, "now")
        seconds = require_positive(lease_seconds, "lease_seconds")
        assert moment is not None
        async with self._lock:
            current = self._live(kind, key, moment)
            if not _owns_lease(current, lease_token, moment):
                return None
            assert current is not None
            row = replace(current, version=current.version + 1, lease_expires_at=moment + seconds)
            self._rows[kind][key] = row
            return _public(row)

    def _expiry_delay(self, now: float) -> float | None:
        """Sleep indefinitely without deadlines. Earlier commits wake the subscriber."""
        deadline = self._next_expiry
        return None if deadline == float("inf") else max(0.0, deadline - now)

    async def purge_expired_records(self, *, now: float, limit: int) -> int:
        """Skip idle scans and track the earliest expiry remaining after a bounded purge."""

        moment = require_time(now, "now")
        require_limit(limit)
        assert moment is not None
        async with self._lock:
            if moment < self._next_expiry:
                return 0
            expired: list[tuple[str, str]] = []
            next_expiry = float("inf")
            for kind, rows in self._rows.items():
                for key, row in rows.items():
                    if row.expires_at is None:
                        continue
                    if row.expires_at <= moment and len(expired) < limit:
                        expired.append((kind, key))
                    else:
                        # Include overdue rows beyond the batch limit so the next sweep runs.
                        next_expiry = min(next_expiry, row.expires_at)
            for kind, key in expired:
                del self._rows[kind][key]
            self._next_expiry = next_expiry
        return len(expired)

    def _live(self, kind: str, key: str, now: float) -> Record | None:
        """Return the stored row only while its retention has not passed."""

        row = self._rows.get(kind, {}).get(key)
        return row if row is not None and _alive(row, now) else None

    def _lease(self, row: Record, expires_at: float) -> Record:
        """Issue a fresh owner token; called with the lock held."""

        leased = replace(
            row, version=row.version + 1, lease_token=uuid.uuid4().hex, lease_expires_at=expires_at
        )
        self._rows[row.kind][row.key] = leased
        return leased


def _alive(row: Record, now: float) -> bool:
    """Expired records are treated as deleted even before they are purged."""

    return row.expires_at is None or row.expires_at > now


def _claimable(row: Record, now: float) -> bool:
    """Due, retained, and not held by an unexpired lease."""

    if row.due_at is None or row.due_at > now or not _alive(row, now):
        return False
    return row.lease_expires_at is None or row.lease_expires_at <= now


def _owns_lease(row: Record | None, token: str, now: float) -> bool:
    """A lease counts only for the exact token and only until it expires."""

    if row is None or row.lease_token != token or row.lease_expires_at is None:
        return False
    return row.lease_expires_at > now


def _condition_holds(current: Record | None, if_absent: bool, expected_version: int | None) -> bool:
    """Evaluate put's optional condition against the live record."""

    if if_absent:
        return current is None
    if expected_version is not None:
        return current is not None and current.version == expected_version
    return True


def _version_matches(row: Record, expected_version: int | None) -> bool:
    """An omitted version matches any live record."""

    return expected_version is None or row.version == expected_version


def _next_version(stored: Record | None) -> int:
    """Continue from a physically present row, even an expired one, so old versions never match again."""

    return 1 if stored is None else stored.version + 1


def _public(row: Record | None) -> Record | None:
    """Decode the stored JSON text into a fresh value for the caller."""

    return None if row is None else replace(row, value=decode_json(row.value))


__all__ = ["MemoryDurabilityStore"]

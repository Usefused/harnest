"""Record, page and error types shared by the durability contract and its stores."""

from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any


class DurabilityError(RuntimeError):
    """Base error for durability storage and record handling."""


class DurabilityCodecError(DurabilityError):
    """A payload codec failed; the message never contains payload content."""


class DurabilityTierError(DurabilityError):
    """The configured store does not implement the tier a feature needs."""


@dataclass(frozen=True, slots=True)
class Record:
    """One stored JSON record and the metadata Harnest schedules it by.

    ``due_at`` marks when a record becomes claimable, ``lease_token`` and
    ``lease_expires_at`` identify the current owner, and ``expires_at`` is when
    retention removes it. Times are UTC epoch seconds.
    """

    kind: str
    key: str
    value: Any = field(repr=False)
    version: int
    due_at: float | None = None
    lease_token: str | None = field(default=None, repr=False)
    lease_expires_at: float | None = None
    expires_at: float | None = None


@dataclass(frozen=True, slots=True)
class Page:
    """One bounded list result; pass ``next_cursor`` back to continue."""

    records: tuple[Record, ...]
    next_cursor: str | None = None

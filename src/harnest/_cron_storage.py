"""Cron record layout and stable schedule fingerprints."""

from __future__ import annotations

from dataclasses import dataclass, field
import hashlib
import json
from typing import Any, Mapping

from ._task_storage import plain_json


class CronStoreConflictError(RuntimeError):
    """A schedule definition, terminal state or expected revision conflicts."""


@dataclass(frozen=True, slots=True)
class CronRecord:
    """Private user-owned schedule with a durable next-occurrence cursor."""

    schedule_id: str
    application_id: str
    user_id: str
    key: str
    expression: str
    task_name: str
    arguments: Mapping[str, Any] = field(repr=False)
    next_run_at: float
    status: str = "active"
    revision: int = 0
    timezone: str = "UTC"
    created_at: float = 0.0
    updated_at: float = 0.0
    max_runs: int | None = None
    max_consecutive_failures: int | None = None
    run_count: int = 0
    consecutive_failures: int = 0


def cron_fingerprint(record: CronRecord, *, legacy: bool = False) -> str:
    """Compare authored definitions, including optional limits for new schedules."""

    definition = {"expression": record.expression, "task_name": record.task_name,
                  "arguments": record.arguments, "timezone": record.timezone}
    if not legacy:
        definition.update(max_runs=record.max_runs,
                          max_consecutive_failures=record.max_consecutive_failures)
    encoded = json.dumps(
        plain_json(definition),
        sort_keys=True, separators=(",", ":"), allow_nan=False,
    )
    return hashlib.sha256(encoded.encode("utf-8")).hexdigest()


__all__ = ["CronRecord", "CronStoreConflictError"]

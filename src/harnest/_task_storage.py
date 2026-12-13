"""Task record layout and stable submission fingerprints."""

from __future__ import annotations

from dataclasses import dataclass, field
import hashlib
import json
from typing import Any, Mapping


class TaskStoreConflictError(RuntimeError):
    """A stable job identity or idempotency key has a different definition."""


@dataclass(frozen=True, slots=True)
class TaskRecord:
    """Private persisted job, including reconstructable invocation capabilities.

    Epoch timestamps are UTC seconds. Attempts count claims, starting at one;
    ``max_retries`` permits that many attempts after the first. Providers retain
    an immutable enqueue fingerprint after clearing terminal private payloads.
    """

    job_id: str
    application_id: str
    user_id: str
    task_name: str
    queue: str
    arguments: Mapping[str, Any] = field(repr=False)
    invocation: Mapping[str, Any] | None = field(default=None, repr=False)
    agent_permissions: tuple[str, ...] | None = field(default=None, repr=False)
    trigger: str = "agent"
    status: str = "pending"
    scheduled_at: float = 0.0
    max_retries: int = 3
    attempt: int = 0
    lease_token: str | None = field(default=None, repr=False)
    lease_expires_at: float | None = None
    result: Any = field(default=None, repr=False)
    failure_code: str | None = None
    idempotency_key: str | None = field(default=None, repr=False)
    created_at: float = 0.0
    updated_at: float = 0.0
    cron_schedule_id: str | None = None


def task_fingerprint(record: TaskRecord) -> str:
    """Keep enqueue equivalence stable across retries and terminal scrubbing."""

    value = {
        "task_name": record.task_name,
        "queue": record.queue,
        "arguments": dict(record.arguments),
        "agent_permissions": record.agent_permissions,
        "max_retries": record.max_retries,
    }
    encoded = json.dumps(plain_json(value), sort_keys=True, separators=(",", ":"), allow_nan=False)
    return hashlib.sha256(encoded.encode("utf-8")).hexdigest()


def plain_json(value: Any) -> Any:
    """Normalize immutable runtime containers before a provider serializes JSON."""

    if isinstance(value, Mapping):
        return {key: plain_json(item) for key, item in value.items()}
    if isinstance(value, (list, tuple)):
        return [plain_json(item) for item in value]
    return value


__all__ = ["TaskRecord", "TaskStoreConflictError"]

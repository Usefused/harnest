"""Public, evidence-free result contracts for evaluation packages and exporters."""

from __future__ import annotations

from typing import Annotated, Literal, Protocol

from pydantic import BaseModel, ConfigDict, Field

_Code = Annotated[str, Field(pattern=r"^[A-Za-z0-9][A-Za-z0-9_.~-]{0,255}$")]
_Status = Literal[
    "passed", "failed", "not_evaluated", "informational", "scored", "unscored",
    "error", "timeout", "budget", "missing_evidence",
]
_STRICT = ConfigDict(frozen=True, strict=True, extra="forbid", allow_inf_nan=False, hide_input_in_errors=True)


class EvalMetricOutcome(BaseModel):
    """Optional structured metric from an offline runner, on its native scale."""

    model_config = _STRICT
    metric: _Code
    status: _Status
    score: float | None = None
    threshold: float | None = None
    version: _Code | None = None
    suite_id: _Code | None = None
    case_id: _Code | None = None
    turn: int | None = Field(default=None, ge=1)


class ExportEvent(BaseModel):
    """One immutable delivery with a stable retry ID and completion time in epoch ms."""

    model_config = _STRICT
    schema_version: Literal[1] = 1
    event_id: _Code
    source: Literal["online", "offline"]
    kind: Literal["metric", "summary"]
    agent: _Code
    completed_at: int
    status: _Status
    revision: _Code | None = None
    response_id: _Code | None = None
    trace_id: str | None = Field(default=None, pattern=r"^[0-9a-f]{32}$")
    span_id: str | None = Field(default=None, pattern=r"^[0-9a-f]{16}$")
    run_id: _Code | None = None
    runner: _Code | None = None
    suite_id: _Code | None = None
    case_id: _Code | None = None
    turn: int | None = Field(default=None, ge=1)
    metric: _Code | None = None
    version: _Code | None = None
    score: float | None = None
    threshold: float | None = None


class TransientExportError(RuntimeError):
    """Signal a temporary delivery failure that can be retried with the same event ID."""


class EvaluationExporter(Protocol):
    """An installed destination, independently owned for a service or evaluation run."""

    async def start(self) -> None:
        """Initialize destination resources before the first delivery."""
        ...

    async def export(self, event: ExportEvent) -> None:
        """Deliver one result, using event_id for idempotence."""
        ...

    async def close(self) -> None:
        """Flush buffered writes and release resources on the owning loop."""
        ...

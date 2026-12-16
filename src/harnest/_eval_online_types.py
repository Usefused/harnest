"""Typed selection, scoring and persistence contracts for production responses."""

from __future__ import annotations

from collections.abc import Awaitable, Callable, Mapping, Sequence
from dataclasses import dataclass, field
from hashlib import sha256
import json
import math
import os
import re
from typing import Any, Literal, Protocol, runtime_checkable

from pydantic import BaseModel, ConfigDict, Field, model_validator
from typing_extensions import Self

from ._eval_capture import ToolActivity
from ._eval_observations import ToolObservation
from .eval_metrics import MetricScore
from .judges import BoundJudge, ScoringJudge, is_judge, require_scorable

SelectionMode = Literal["rule", "sample", "skip", "defer", "capture"]


def _code(value: str) -> None:
    """Require compact stable identifiers instead of arbitrary evidence strings."""
    if not isinstance(value, str) or not re.fullmatch(
        r"[A-Za-z0-9][A-Za-z0-9_.~-]{0,95}", value
    ):
        raise ValueError("expected a stable evaluation code of 1 to 96 characters")


def _probability(value: float) -> None:
    """Reject booleans, non-finite values and scores outside the unit interval."""
    if type(value) not in (int, float) or not 0 <= value <= 1:
        raise ValueError("expected a finite number between 0 and 1")


def _sampled(agent: str, identity: str, rate: float) -> bool:
    """Make retries and replicas select the same cohort, including at the endpoints."""
    _probability(rate)
    digest = sha256(json.dumps([agent, identity]).encode()).digest()
    return int.from_bytes(digest[:8], "big") < rate * (1 << 64)


def _capture_enabled() -> bool:
    """Honor the retention switch across capture and deferred evidence."""
    return os.getenv("HARNEST_EVAL_CAPTURE", "").strip().lower() not in {
        "0",
        "off",
        "false",
        "no",
        "disabled",
    }


@dataclass(frozen=True, slots=True)
class Evidence:
    """Text explicitly approved for evaluating a single turn."""

    input_text: str
    output_text: str


@dataclass(frozen=True, slots=True, kw_only=True)
class EvaluationEvent:
    """Bounded response facts with per-policy access to optional ownership references."""

    agent_name: str
    invocation_id: str
    status: str
    tool_calls: tuple[ToolActivity, ...] = ()
    transport: str | None = None
    elapsed_ms: int | None = None
    total_tokens: int | None = None
    metadata: Mapping[str, Any] = field(default_factory=dict)
    evidence: Evidence | None = field(default=None, repr=False)

    trace_id: str | None = None
    span_id: str | None = None
    conversation_id: str | None = None
    observations: tuple[ToolObservation, ...] = ()
    mcp_calls: tuple[ToolObservation, ...] = ()
    model: str | None = None
    session_id: str | None = field(default=None, repr=False)
    user_id: str | None = field(default=None, repr=False)

    @property
    def duration_ms(self) -> int | None:
        """Return elapsed response time in the same units as managed calls."""
        return self.elapsed_ms

    def sample(self, rate: float) -> bool:
        """Select a stable fraction of invocations independently of early sampling."""
        return _sampled(self.agent_name, self.invocation_id, rate)

    @property
    def capture_enabled(self) -> bool:
        """Expose the retention switch so migrated rules can skip work early."""
        return _capture_enabled()

    def capture_sample(self, rate: float | None = None) -> bool:
        """Sample missed capture rules at the authored or environment fallback rate."""
        if not self.capture_enabled:
            return False
        if rate is not None:
            return self.sample(rate)
        try:
            return self.sample(
                float(os.getenv("HARNEST_EVAL_CAPTURE_SAMPLE_RATE", "0"))
            )
        except ValueError:
            return False

    @property
    def failed(self) -> bool:
        """Report whether the response terminated in failure."""
        return self.status == "failed"

    @property
    def tool_error(self) -> bool:
        """Report any tool error identified by the capture parser."""
        return any(tool.error for tool in self.tool_calls)

    def used_tool(self, name: str) -> bool:
        """Match the exact name of a tool observed during the turn."""
        return any(tool.name == name for tool in self.tool_calls)


@dataclass(frozen=True, slots=True, kw_only=True)
class ToolCall(ToolObservation):
    """One managed execution with its authorized parent references and registry labels."""

    agent_name: str
    invocation_id: str
    transport: str | None = None
    trace_id: str | None = None
    span_id: str | None = None
    conversation_id: str | None = None
    session_id: str | None = field(default=None, repr=False)
    user_id: str | None = field(default=None, repr=False)
    metadata: Mapping[str, Any] = field(default_factory=dict, repr=False)

    def sample(self, rate: float) -> bool:
        """Sample each occurrence independently, including repeated calls to a tool."""
        return _sampled(
            self.agent_name, json.dumps([self.invocation_id, self.id]), rate
        )


@dataclass(frozen=True, slots=True)
class EvaluationDecision:
    """Score, sample, defer to a customer evaluator, or skip a response."""

    mode: SelectionMode
    metrics: tuple[str, ...]
    reason: str
    rate: float = 1.0
    versions: tuple[str, ...] = ()
    retain_evidence: bool = False
    capture: Mapping[str, Any] = field(default_factory=dict, repr=False)

    def __post_init__(self) -> None:
        """Keep skip terminal and require a nonempty, unique set of metric names."""
        _code(self.reason)
        _probability(self.rate)
        if self.mode not in ("rule", "sample", "skip", "defer", "capture"):
            raise ValueError("invalid selection mode")
        if (self.mode in ("capture", "skip")) != (not self.metrics):
            raise ValueError("invalid metric selection")
        if not isinstance(self.metrics, tuple) or len(set(self.metrics)) != len(
            self.metrics
        ):
            raise ValueError("evaluation metrics must be a unique tuple")
        if self.mode != "sample" and self.rate != 1:
            raise ValueError("only sample decisions accept a rate")
        for name in self.metrics:
            _code(name)
        self._validate_assignment()

    def _validate_assignment(self) -> None:
        """Bound external work and prevent unrelated modes from persisting evidence."""
        if type(self.retain_evidence) is not bool or not isinstance(
            self.versions, tuple
        ):
            raise TypeError("invalid assignment options")
        if self.mode != "defer" and (self.versions or self.retain_evidence):
            raise ValueError("assignment options require defer")
        if self.versions and len(self.versions) != len(self.metrics):
            raise ValueError("each metric requires a version")
        for version in self.versions:
            _code(version)
        if self.mode == "defer":
            bounded(len(self.metrics), 1, 64)

    @classmethod
    def skip(cls, *, reason: str = "excluded") -> EvaluationDecision:
        """Exclude this turn from scoring without a sampling fallback."""
        return cls("skip", (), reason)

    @classmethod
    def evaluate(
        cls, *, metrics: Sequence[str], reason: str = "selected"
    ) -> EvaluationDecision:
        """Run every named metric on this turn."""
        return evaluate(metrics=metrics, reason=reason)

    @classmethod
    def defer(
        cls,
        *,
        metrics: Sequence[str] | Mapping[str, str],
        reason: str = "deferred",
        retain_evidence: bool = False,
    ) -> EvaluationDecision:
        """Save pending metric names or a name-to-version mapping without running checks.

        Names inherit registered versions and otherwise default to "1". Retaining
        text also requires an explicit projection on the online selector.
        """
        return defer(metrics=metrics, reason=reason, retain_evidence=retain_evidence)

    @classmethod
    def sample(
        cls, *, rate: float, metrics: Sequence[str], reason: str = "baseline"
    ) -> EvaluationDecision:
        """Choose this turn by a stable hash of agent and response ID."""
        return cls("sample", _names(metrics), reason, rate)


def evaluate(
    *,
    metrics: Sequence[str],
    reason: str = "selected",
    capture: Mapping[str, Any] | None = None,
) -> EvaluationDecision:
    """Score the turn now and optionally retain selected fields with the result."""
    return EvaluationDecision(
        "rule", _names(metrics), reason, capture=_capture_fields(capture)
    )


def defer(
    *,
    metrics: Sequence[str] | Mapping[str, str],
    reason: str = "deferred",
    capture: Mapping[str, Any] | None = None,
    retain_evidence: bool = False,
) -> EvaluationDecision:
    """Assign versioned checks for later processing without running a scorer."""
    versions = tuple(metrics.values()) if isinstance(metrics, Mapping) else ()
    names = tuple(metrics) if isinstance(metrics, Mapping) else _names(metrics)
    return EvaluationDecision(
        "defer",
        names,
        reason,
        versions=versions,
        retain_evidence=retain_evidence,
        capture=_capture_fields(capture),
    )


def capture(*, reason: str = "capture", **fields: Any) -> EvaluationDecision:
    """Save only the specified fields and structural envelope without assigning metrics."""
    return EvaluationDecision("capture", (), reason, capture=_capture_fields(fields))


def _capture_fields(value: Mapping[str, Any] | None) -> dict[str, Any]:
    """Snapshot the field names now and validate references against the worker's event."""
    if value is None:
        return {}
    if not isinstance(value, Mapping):
        raise TypeError("capture requires a mapping")
    bounded(len(value), 0, 32)
    for name in value:
        _code(name)
    return dict(value)


def _names(metrics: Sequence[str]) -> tuple[str, ...]:
    """A bare name must never become a sequence of single-character metrics."""
    if isinstance(metrics, str):
        raise TypeError("pass a sequence of metric names")
    return tuple(metrics)


Value = float | MetricScore | None
Scorer = Callable[[EvaluationEvent], Value | Awaitable[Value]]
Projector = Callable[[Evidence], Evidence | None | Awaitable[Evidence | None]]


@dataclass(frozen=True, slots=True)
class Metric:
    """A versioned metric with an optional pass threshold on a zero-to-one scale."""

    name: str
    scorer: Scorer | ScoringJudge
    version: str = "1"
    threshold: float | None = None

    def __post_init__(self) -> None:
        """Validate declarations during discovery, before any responses arrive."""
        _code(self.name)
        _code(self.version)
        if is_judge(self.scorer):
            require_scorable(self.scorer)
        elif not callable(self.scorer):
            raise TypeError("metric requires a scorer or Judge")
        if self.threshold is not None:
            _probability(self.threshold)

    @classmethod
    def from_judge(
        cls, judge: BoundJudge[Any], *, threshold: float | None = None
    ) -> Metric:
        """Use a reusable judge's authored name and version without wrapping its scorer."""
        if not isinstance(judge, BoundJudge):
            raise TypeError("from_judge requires a named bound judge")
        return cls(judge.name, judge, judge.version, threshold)

    @property
    def metered(self) -> bool:
        """Keep legacy judges metered and ordinary event scorers application-owned."""
        if isinstance(self.scorer, BoundJudge):
            return self.scorer.metered
        return is_judge(self.scorer)


def _tool_success(event: EvaluationEvent) -> float | None:
    """A turn without tool calls supplies no evidence of tool success."""
    return float(not event.tool_error) if event.tool_calls else None


BUILTINS = (
    Metric("tool_success", _tool_success, threshold=1),
    Metric("completed", lambda event: float(event.status == "completed"), threshold=1),
)


@dataclass(frozen=True, slots=True)
class OnlineOptions:
    """Validated limits and metric registry attached to one online selector."""

    revision: str
    metrics: tuple[Metric, ...]
    project: Projector | None
    metadata_keys: tuple[str, ...]
    max_calls_per_day: int
    concurrency: int
    queue_size: int
    timeout_seconds: float
    conversation_secret: bytes | None = field(default=None, repr=False)

    def __post_init__(self) -> None:
        """Require an explicit text policy and a positive budget for model calls."""
        _code(self.revision)
        bounded(self.concurrency, 1, 32)
        bounded(self.queue_size, 1, 4096)
        bounded(self.max_calls_per_day, 0, 10_000_000)
        if (
            type(self.timeout_seconds) not in (int, float)
            or not math.isfinite(self.timeout_seconds)
            or not 0 < self.timeout_seconds <= 300
        ):
            raise ValueError("invalid online evaluation timeout")
        if self.project is not None and not callable(self.project):
            raise TypeError("project must be callable")
        bounded(len(self.metadata_keys), 0, 32)
        for key in self.metadata_keys:
            _code(key)
        _check_metrics(self.metrics, self.project, self.max_calls_per_day)


def bounded(value: int, low: int, high: int) -> None:
    """Apply strict integer limits to operator-configured resources."""
    if type(value) is not int or not low <= value <= high:
        raise ValueError(f"expected an integer between {low} and {high}")


def _check_metrics(
    metrics: tuple[Metric, ...], project: Projector | None, budget: int
) -> None:
    """Protect the built-in names and reject incomplete judge declarations."""
    names = {metric.name for metric in BUILTINS}
    bounded(len(metrics), 0, 64)
    for metric in metrics:
        if not isinstance(metric, Metric) or metric.name in names:
            raise ValueError("expected a unique online metric")
        names.add(metric.name)
        if is_judge(metric.scorer) and project is None:
            raise ValueError("a judge requires project")
        if metric.metered and not budget:
            raise ValueError("a metered judge requires max_calls_per_day")


class AssignedMetric(BaseModel):
    """A versioned check requested for one response, independent of its implementation."""

    model_config = ConfigDict(frozen=True, strict=True)
    metric: str
    version: str
    threshold: float | None = None


class EvaluationAssignment(BaseModel):
    """Pending work for a customer evaluator. Only store readers can retrieve approved text."""

    model_config = ConfigDict(frozen=True, strict=True, hide_input_in_errors=True)
    status: Literal["pending"] = "pending"
    metrics: tuple[AssignedMetric, ...] = Field(min_length=1, max_length=64)
    conversation_id: str | None = None
    evidence: Evidence | None = Field(default=None, repr=False)


class Score(AssignedMetric):
    """One metric outcome. Free-form scorer evidence is deliberately excluded."""

    status: Literal[
        "scored", "unscored", "error", "timeout", "budget", "missing_evidence"
    ]
    score: float | None = Field(default=None, ge=0, le=1)


class EvaluationResult(BaseModel):
    """A terminal response with scores or a pending assignment for external evaluation."""

    model_config = ConfigDict(frozen=True, strict=True, hide_input_in_errors=True)
    agent: str
    response_id: str
    revision: str
    completed_at: int
    outcome: str
    elapsed_ms: int | None
    total_tokens: int | None
    tool_count: int
    tool_error: bool
    mode: SelectionMode
    reason: str
    selected: bool
    scores: tuple[Score, ...] = ()
    assignment: EvaluationAssignment | None = None
    configuration: str | None = None
    policy_version: str | None = None
    occurrence_id: str | None = None
    capture: dict[str, Any] | None = Field(default=None, repr=False)

    @property
    def record_id(self) -> str:
        """Keep existing rows readable while separating policy and call occurrences."""
        if self.configuration is None:
            return self.response_id
        identity = (
            self.agent,
            self.configuration,
            self.policy_version,
            self.response_id,
            self.occurrence_id,
        )
        return sha256(json.dumps(identity).encode()).hexdigest()

    @model_validator(mode="after")
    def _validate_assignment(self) -> Self:
        """Keep deferred work selected, pending and separate from completed scores."""
        if (self.mode == "defer") != (self.assignment is not None):
            raise ValueError("only deferred responses require an assignment")
        if self.assignment is not None and (not self.selected or self.scores):
            raise ValueError("pending assignments must be selected and unscored")
        return self

    @property
    def id(self) -> str:
        """Return the stable write key for a connector, including on retry."""
        return self.record_id

    def to_json(self) -> dict[str, Any]:
        """Return a detached JSON representation for a custom storage connector."""
        return {
            "schemaVersion": 1,
            "id": self.id,
            **self.model_dump(mode="json", exclude_none=True),
        }


class EvaluationPage(BaseModel):
    """Datastore-filtered response results with totals across matching pages."""

    items: tuple[EvaluationResult, ...]
    eligible: int
    selected: int
    scored: int
    errors: int
    pending: int = 0
    configurations: tuple[str, ...] = ()
    responses: int | None = None
    next_cursor: str | None = None


@runtime_checkable
class EvaluationStore(Protocol):
    """Persistence and shared judge budget capability of a named store."""

    async def start(self) -> None:
        """Open storage resources at runtime startup."""
        ...

    async def close(self) -> None:
        """Release resources after evaluation workers stop."""
        ...

    async def save_evaluation(self, result: EvaluationResult) -> bool:
        """Insert once per response and return whether the insert committed."""
        ...

    async def reserve_call(self, agent: str, day: int, limit: int) -> bool:
        """Atomically consume one judge call for this agent and UTC epoch day."""
        ...

    async def evaluations(
        self,
        agent: str,
        *,
        configuration: str | None = None,
        policy_version: str | None = None,
        revision: str | None = None,
        reason: str | None = None,
        mode: str | None = None,
        cursor: str | None = None,
        limit: int = 25,
    ) -> EvaluationPage:
        """Fetch one filtered page in descending completion order."""
        ...

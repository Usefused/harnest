"""Evaluate projected online and retained turns without executing the agent."""

from __future__ import annotations

import asyncio
from collections.abc import Sequence
from dataclasses import replace
from hashlib import sha256
import json
import time
from typing import Any

from ._eval_online_types import (
    BUILTINS,
    EvaluationDecision,
    EvaluationEvent,
    EvaluationStore,
    Evidence,
    Metric,
    OnlineOptions,
    Projector,
    Score,
    _probability,
)
from .decision_types import DecisionTimeoutError
from .eval_capture import CaptureRecord, ToolActivity
from ._judge_core import call
from .judges import Judge, ScoringJudge, is_judge
from .eval_metrics import MetricScore
from .logging import get_logger

_AUDIT = get_logger("eval.online.audit")
MAX_TEXT = 32768


def selected(agent: str, identity: str, decision: EvaluationDecision) -> bool:
    """Make retries and replicas select the same sample without affecting other rules."""
    if decision.mode != "sample":
        return decision.mode in ("rule", "defer")
    digest = sha256(json.dumps([agent, identity]).encode()).digest()
    return int.from_bytes(digest[:8], "big") < decision.rate * (1 << 64)


async def projected(
    event: EvaluationEvent, project: Projector | None, timeout: float
) -> EvaluationEvent:
    """Pass text on only after explicit projection, including on retrospective runs."""
    if event.evidence is None or project is None:
        return replace(event, evidence=None)
    value = await asyncio.wait_for(call(project, event.evidence), timeout)
    if value is not None and (not isinstance(value, Evidence) or not fits(value)):
        raise ValueError("invalid evaluation evidence")
    return replace(event, evidence=value)


def fits(value: Evidence) -> bool:
    """Bound UTF-8 payload size before retaining or transmitting evidence."""
    if len(value.input_text) + len(value.output_text) > MAX_TEXT:
        return False
    return len(value.input_text.encode()) + len(value.output_text.encode()) <= MAX_TEXT


def structural_tools(tools: Sequence[ToolActivity]) -> tuple[ToolActivity, ...]:
    """Drop tool inputs and outputs even when a saved capture retained those fields."""
    return tuple(ToolActivity(item.name, error=item.error) for item in tools)


async def _judge(
    judge: ScoringJudge, evidence: Evidence, timeout: float
) -> float | None:
    """Forward only projected text, keeping budget and time limits with the evaluator."""
    state = {"input": evidence.input_text, "answer": evidence.output_text}
    if isinstance(judge, Judge):
        return await judge.score(state, timeout_seconds=timeout)
    return await judge.score(state)


async def _score(
    metric: Metric,
    event: EvaluationEvent,
    store: EvaluationStore | None,
    agent: str,
    options: OnlineOptions,
) -> Score:
    """Reserve a shared budget slot before any billed work and discard raw evidence."""
    fields: dict[str, Any] = dict(
        metric=metric.name, version=metric.version, threshold=metric.threshold
    )
    scorer = metric.scorer
    if is_judge(scorer):
        if (
            event.status != "completed"
            or not event.evidence
            or not event.evidence.output_text
        ):
            return Score(**fields, status="missing_evidence")
        if metric.metered and (store is None or not await store.reserve_call(
            agent, int(time.time()) // 86400, options.max_calls_per_day
        )):
            return Score(**fields, status="budget")
        value = await _judge(scorer, event.evidence, options.timeout_seconds)
    else:
        value = await call(scorer, event)
    value = value.score if isinstance(value, MetricScore) else value
    if value is None:
        return Score(**fields, status="unscored")
    _probability(value)
    return Score(**fields, status="scored", score=value)


async def scores(
    metrics: Sequence[Metric],
    event: EvaluationEvent,
    store: EvaluationStore | None,
    agent: str,
    options: OnlineOptions,
) -> tuple[Score, ...]:
    """Isolate each metric and keep results in selection order."""
    result = []
    for metric in metrics:
        try:
            score = await asyncio.wait_for(
                _score(metric, event, store, agent, options), options.timeout_seconds
            )
        except Exception as exc:
            status = "timeout" if isinstance(exc, (asyncio.TimeoutError, DecisionTimeoutError)) else "error"
            _AUDIT.warning(
                "eval.metric", operation="score", trigger="eval", outcome=status
            )
            score = Score(
                metric=metric.name,
                version=metric.version,
                threshold=metric.threshold,
                status=status,
            )
        result.append(score)
    return tuple(result)


async def evaluate_capture(
    record: CaptureRecord,
    *,
    metrics: Sequence[Metric | str],
    project: Projector | None = None,
    store: EvaluationStore | None = None,
    max_calls_per_day: int = 0,
    timeout_seconds: float = 10,
) -> tuple[Score, ...]:
    """Evaluate one stored turn without rerunning it or treating the answer as truth.

    Only explicitly retained text can enter a projection. Metered judges additionally
    require a budget store. Results are returned without overwriting live scores.
    """
    builtins = {metric.name: metric for metric in BUILTINS}
    chosen = tuple(
        builtins[item] if isinstance(item, str) else item for item in metrics
    )
    custom = tuple(item for item in metrics if isinstance(item, Metric))
    options = OnlineOptions(
        "offline", custom, project, (), max_calls_per_day, 1, 1, timeout_seconds
    )
    if store is None and any(item.metered for item in chosen):
        raise ValueError("a judge needs a budget store")
    text = (
        Evidence(record.input_text, record.output_text)
        if record.content == "redacted"
        else None
    )
    event = EvaluationEvent(
        agent_name=record.agent_name,
        invocation_id=record.invocation_id,
        status=record.status,
        tool_calls=structural_tools(record.tool_calls),
        evidence=text,
    )
    safe = await projected(event, project, timeout_seconds)
    return await scores(chosen, safe, store, record.agent_name, options)

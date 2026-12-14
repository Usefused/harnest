"""Join capture-driver facts with terminal receipts and run bounded evaluation workers."""

from __future__ import annotations

import asyncio
from collections.abc import Callable, Mapping, Sequence
from contextvars import Context
from dataclasses import dataclass, replace
import os
import time
from types import MappingProxyType
from typing import Any

from ._eval_exports import OnlineExports, trace_ids
from ._eval_online_types import (
    BUILTINS,
    AssignedMetric,
    EvaluationAssignment,
    EvaluationDecision,
    EvaluationEvent,
    EvaluationResult,
    EvaluationStore,
    Evidence,
    OnlineOptions,
)
from ._eval_scoring import MAX_TEXT, call, fits, projected, scores, selected, structural_tools
from .eval_capture import ToolActivity
from .logging import get_logger
from .runtime_contract import InvocationRequest, RuntimeEvent

_AUDIT = get_logger("eval.online.audit")
MAX_TOOL_EVENTS = 512


@dataclass(slots=True)
class _Observation:
    """Keep no reference to the invocation or its principal across waits."""

    started: float
    event: EvaluationEvent
    trace: tuple[str | None, str | None]
    exclusion: str | None = None
    conversation_id: str | None = None


def configure_online(
    agent: str, listeners: Sequence[Any], stores: Mapping[str, Any]
) -> OnlineRuntime | None:
    """Resolve the online selector independently from capture and offline runners."""
    listener = next((item for item in listeners if item.phase == "eval_online"), None)
    if listener is None or os.getenv("HARNEST_EVAL_ONLINE", "").lower() in {
        "0",
        "off",
        "false",
        "no",
        "disabled",
    }:
        return None
    store = stores.get(listener.registration_name)
    options = getattr(listener.callback, "__harnest_online_options__", None)
    if not isinstance(options, OnlineOptions) or not isinstance(store, EvaluationStore):
        raise ValueError(
            "online evaluation requires a named EvaluationStore and an online selector"
        )
    return OnlineRuntime(agent, listener.callback, options, store)


def _metadata(keys: tuple[str, ...], values: Mapping[str, Any]) -> Mapping[str, Any]:
    """Copy only explicitly allowed, bounded scalar facts into detached work."""
    result = {}
    for key in keys:
        if key not in values:
            continue
        value = values[key]
        if (
            type(value) not in (str, int, float, bool, type(None))
            or len(str(value)) > 512
        ):
            raise ValueError("invalid selection metadata")
        result[key] = value
    return MappingProxyType(result)


def _observed_tools(events: Sequence[RuntimeEvent]) -> tuple[ToolActivity, ...] | None:
    """Reject oversized traces before pairing calls or admitting partial evidence."""
    from ._eval_capture_runtime import _tool_activity

    if len(events) > 10000:
        return None
    tool_events = [e for e in events if e.get("type") in ("tool_call", "tool_result")]
    if len(tool_events) > MAX_TOOL_EVENTS:
        return None
    tools = _tool_activity(tool_events)
    if len(tools) > 256 or any(len(item.name) > 256 for item in tools):
        return None
    return structural_tools(tools)


class OnlineRuntime:
    """Admit only real response turns and detach evaluation from serving capacity."""

    def __init__(
        self,
        agent: str,
        selector: Callable[..., Any],
        options: OnlineOptions,
        store: EvaluationStore,
    ) -> None:
        """Bound observations by the host's active response receipts."""
        self.agent = agent
        self.store = store
        self._exports = OnlineExports(store)
        self.options = options
        self._selector = selector
        self._metrics = {
            metric.name: metric for metric in (*BUILTINS, *options.metrics)
        }
        self._active: dict[str, _Observation] = {}
        self._queue: asyncio.Queue[tuple[_Observation, int]] = asyncio.Queue(
            options.queue_size
        )
        self._workers: set[asyncio.Task[None]] = set()
        self.dropped = 0

    def begin(
        self, identity: str, *, user_id: str, session_id: str,
        metadata: Mapping[str, Any], transport: str | None,
    ) -> None:
        """Snapshot selection facts before a timeout can bypass driver observation."""
        from ._eval_capture_runtime import conversation_reference

        event = EvaluationEvent(
            agent_name=self.agent, invocation_id=identity, status="in_progress", transport=transport
        )
        turn = _Observation(time.monotonic(), event, trace_ids())
        try:
            # Ownership stays with the receipt. Keep only its optional keyed reference.
            if self.options.conversation_secret:
                turn.conversation_id = conversation_reference(
                    self.options.conversation_secret, self.agent, user_id, session_id
                )
            turn.event = replace(event, metadata=_metadata(self.options.metadata_keys, metadata))
        except Exception:
            turn.exclusion = "projection_error"
        self._active[identity] = turn

    def observe(
        self, request: InvocationRequest, events: Sequence[RuntimeEvent]
    ) -> None:
        """Add observed tool facts and optional text to the original selection facts."""
        from ._eval_capture_runtime import _input_text

        turn = self._active.get(request.invocation_id)
        if turn is None or turn.exclusion:
            return
        try:
            tools = _observed_tools(events)
            if tools is None:
                turn.exclusion = "oversized"
                return
            text = _input_text(request.input) if self.options.project else ""
            if len(text) > MAX_TEXT:
                turn.exclusion = "oversized"
                return
            turn.event = replace(
                turn.event,
                tool_calls=tools,
                evidence=Evidence(text, "") if self.options.project else None,
            )
        except Exception:
            turn.exclusion = "projection_error"

    def finish(self, identity: str, payload: Mapping[str, Any]) -> None:
        """Consume admission once. Never let telemetry change a response or block a stream."""
        turn = self._active.pop(identity, None)
        if turn is None:
            return
        try:
            self._finalize(turn, payload)
            self._queue.put_nowait((turn, int(time.time() * 1000)))
            self._workers = {task for task in self._workers if not task.done()}
            if len(self._workers) < self.options.concurrency:
                # Do not inherit the request principal, headers or framework context.
                task = asyncio.create_task(self._drain(), context=Context())
                self._workers.add(task)
        except Exception:
            self.dropped += 1
            _AUDIT.warning(
                "eval.online.drop",
                operation="enqueue",
                trigger="runtime",
                outcome="dropped",
            )

    @staticmethod
    def _finalize(turn: _Observation, payload: Mapping[str, Any]) -> None:
        """Use the actual delivered answer, excluding partial and rejected output."""
        evidence = turn.event.evidence if payload["status"] == "completed" else None
        if evidence:
            text = payload.get("outputText") or ""
            evidence = replace(evidence, output_text=text)
            if not fits(evidence):
                turn.exclusion = "oversized"
                evidence = None
        usage = payload.get("usage") or {}
        turn.event = replace(
            turn.event,
            status=payload["status"],
            evidence=evidence,
            elapsed_ms=int((time.monotonic() - turn.started) * 1000),
            total_tokens=usage.get("totalTokens"),
        )

    async def _drain(self) -> None:
        """Drain without waiting on idle workers or spawning one task per turn."""
        while not self._queue.empty():
            turn, completed = self._queue.get_nowait()
            try:
                result = await self._evaluate(turn, completed)
                if await asyncio.wait_for(
                    self.store.save_evaluation(result), self.options.timeout_seconds
                ):
                    _AUDIT.info(
                        "eval.online.saved",
                        operation="save",
                        trigger="runtime",
                        outcome="committed",
                    )
                    # Pending work belongs to the store, outside result delivery.
                    if result.assignment is None:
                        self._exports.publish(result, turn.trace)
            except Exception:
                _AUDIT.warning(
                    "eval.online.failed",
                    operation="save",
                    trigger="runtime",
                    outcome="failed",
                )
            finally:
                self._queue.task_done()

    async def _decide(self, turn: _Observation) -> EvaluationDecision:
        """Only locally executed checks require a registered scorer."""
        if turn.exclusion:
            return EvaluationDecision.skip(reason=turn.exclusion)
        try:
            turn.event = await projected(
                turn.event, self.options.project, self.options.timeout_seconds
            )
        except Exception:
            return EvaluationDecision.skip(reason="projection_error")
        try:
            decision = await asyncio.wait_for(
                call(self._selector, turn.event), self.options.timeout_seconds
            )
            if isinstance(decision, EvaluationDecision) and (
                decision.mode == "defer" or set(decision.metrics) <= self._metrics.keys()
            ):
                return decision
        except Exception:
            pass
        return EvaluationDecision.skip(reason="policy_error")

    def _assignment(self, turn: _Observation, decision: EvaluationDecision) -> EvaluationAssignment:
        """Resolve metadata only. External metric versions need no local package."""
        metrics = []
        for index, name in enumerate(decision.metrics):
            local = self._metrics.get(name)
            version = local.version if local else "1"
            if decision.versions:
                version = decision.versions[index]
            threshold = local.threshold if local and local.version == version else None
            metrics.append(AssignedMetric(metric=name, version=version, threshold=threshold))
        return EvaluationAssignment(
            metrics=tuple(metrics), conversation_id=turn.conversation_id,
            evidence=turn.event.evidence if decision.retain_evidence else None,
        )

    async def _evaluate(self, turn: _Observation, completed: int) -> EvaluationResult:
        """Keep pending assignments out of the scoring and budget paths entirely."""
        decision = await self._decide(turn)
        event = turn.event
        chosen = selected(self.agent, event.invocation_id, decision)
        assignment = None
        results = ()
        if decision.mode == "defer":
            assignment = self._assignment(turn, decision)
        elif chosen:
            metrics = [self._metrics[name] for name in decision.metrics]
            results = await scores(metrics, event, self.store, self.agent, self.options)
        return EvaluationResult(
            agent=self.agent,
            response_id=event.invocation_id,
            revision=self.options.revision,
            completed_at=completed,
            outcome=event.status,
            elapsed_ms=event.elapsed_ms,
            total_tokens=event.total_tokens,
            tool_count=len(event.tool_calls),
            tool_error=event.tool_error,
            mode=decision.mode,
            reason=decision.reason,
            selected=chosen,
            scores=results,
            assignment=assignment,
        )

    async def close(self) -> None:
        """Drain and cancel within a grace period before the store owner shuts down."""
        self._active.clear()
        if self._workers:
            _, pending = await asyncio.wait(self._workers, timeout=5)
            for task in pending:
                task.cancel()
            if pending:
                await asyncio.gather(*pending, return_exceptions=True)
        self._workers.clear()
        if self._exports.dispatcher.destinations:
            await asyncio.to_thread(self._exports.dispatcher.close)

"""Run admitted policies against isolated views and deliver only authorized records."""

from __future__ import annotations

import asyncio
from collections.abc import Callable, Mapping, Sequence
from dataclasses import dataclass, fields, replace
from datetime import datetime, timezone
from functools import partial
import hmac
import json
from types import MappingProxyType
from typing import Any

from ._eval_capture import CaptureRecord, CaptureStore, ToolActivity
from ._eval_exports import OnlineExports
from ._eval_handoff import Frame, ToolFact
from ._eval_observations import ToolObservation, resolve_calls
from ._eval_online_types import (
    BUILTINS,
    AssignedMetric,
    EvaluationAssignment,
    EvaluationDecision,
    EvaluationEvent,
    EvaluationResult,
    ToolCall,
    _capture_enabled,
)
from ._eval_policy import (
    Policy,
    OnlineRegistration,
    online_registration,
)
from ._eval_projection import project_capture
from ._eval_scoring import call, projected, scores, selected
from .logging import get_logger
from ._runtime_events import publish

_AUDIT = get_logger("eval.online.audit")
_STRUCTURAL_FIELDS = {"evidence", "tool_calls", "conversation_id"}


@dataclass(frozen=True, slots=True)
class Turn:
    """Worker-local event shared across configurations before private projection."""

    event: EvaluationEvent
    completed: int
    observations: tuple[ToolObservation, ...] = ()
    occurrence: str | None = None
    user: str | None = None
    session: str | None = None
    sample: float = 0.0

    @classmethod
    def from_frame(cls, frame: Frame) -> Turn:
        """Build the public event once, after crossing the process boundary."""
        origin = frame.origin
        event = EvaluationEvent(
            agent_name=origin.agent_name,
            invocation_id=origin.invocation_id,
            status=frame.status,
            transport=origin.transport,
            metadata=origin.metadata or {},
            trace_id=origin.trace_id,
            span_id=origin.span_id,
            elapsed_ms=frame.elapsed_ms,
            total_tokens=frame.total_tokens,
            model=frame.model,
            evidence=frame.evidence,
            tool_calls=_tool_activity(frame.neutral) if frame.neutral else (),
        )
        return cls(
            event,
            frame.completed,
            frame.observations,
            frame.occurrence,
            origin.user,
            origin.session,
            frame.sample,
        )


def _tool_activity(events: Sequence[ToolFact]) -> tuple[ToolActivity, ...]:
    """Pair tool calls with results by id, falling back to call order."""

    calls: list[dict[str, Any]] = []
    by_id: dict[Any, dict[str, Any]] = {}
    for event in events:
        if event.is_call:
            item = {"name": event.name}
            calls.append(item)
            if event.id is not None:
                by_id[event.id] = item
        else:
            _attach_result(calls, by_id, event)
    return tuple(
        ToolActivity(
            name=item["name"],
            error=bool(item.get("error", False)),
        )
        for item in calls
    )


def _attach_result(
    calls: list[dict[str, Any]],
    by_id: Mapping[Any, dict[str, Any]],
    event: ToolFact,
) -> None:
    """Attach one tool result to its call, or record an orphan result."""

    call_id = event.id
    target: dict[str, Any] | None = by_id.get(call_id)
    if call_id is None:
        # Only id-less results can use call order. An unknown explicit ID is an orphan.
        name = event.name
        target = next(
            (
                item
                for item in calls
                if "error" not in item and (not name or item["name"] == name)
            ),
            None,
        )
    if target is None:
        target = {"name": event.name}
        calls.append(target)
    target["error"] = event.error


def registration(callback: Policy) -> OnlineRegistration:
    """Reject stale or undecorated declarations before evaluating any turns."""
    item = online_registration(callback)
    if item is None:
        raise ValueError("expected a registered online evaluation")
    return item


def _conversation(turn: Turn, config: OnlineRegistration) -> str | None:
    """Use the original keyed conversation format without persisting ownership."""
    secret = config.options.conversation_secret
    if not secret:
        return None
    payload = json.dumps([turn.event.agent_name, turn.user, turn.session]).encode()
    return hmac.digest(secret, payload, "sha256").hex()


def _calls(
    event: EvaluationEvent, calls: tuple[ToolObservation, ...]
) -> EvaluationEvent:
    """Recompute tool facts from the currently visible call occurrences."""
    tools = tuple(ToolActivity(item.name, error=item.error) for item in calls)
    return replace(
        event,
        observations=calls,
        mcp_calls=tuple(c for c in calls if c.client),
        tool_calls=tools or event.tool_calls,
    )


def _tool_view(event: EvaluationEvent) -> ToolCall:
    """Add only the authorized parent references to the single managed occurrence."""
    (call,) = event.observations
    return ToolCall(
        **{field.name: getattr(call, field.name) for field in fields(ToolObservation)},
        agent_name=event.agent_name,
        invocation_id=event.invocation_id,
        trace_id=event.trace_id,
        span_id=event.span_id,
        transport=event.transport,
        metadata=event.metadata,
        session_id=event.session_id,
        user_id=event.user_id,
        conversation_id=event.conversation_id,
    )


def _capture_record(result: EvaluationResult) -> CaptureRecord:
    """Map the structural capture subset into the existing capture-store contract."""
    data = result.capture or {}
    evidence = data.get("evidence", {})
    return CaptureRecord(
        id=result.record_id,
        agent_name=result.agent,
        invocation_id=result.response_id,
        captured_at=datetime.fromtimestamp(
            result.completed_at / 1000, timezone.utc
        ).isoformat(),
        status=result.outcome,
        reasons=(result.reason,),
        conversation_id=data.get("conversation_id"),
        tool_calls=tuple(ToolActivity(**tool) for tool in data.get("tool_calls", ())),
        input_text=evidence.get("input_text", ""),
        output_text=evidence.get("output_text", ""),
        content="redacted" if evidence else "omitted",
    )


class PolicyWorker:
    """Isolate each configuration's queue, policy function and deadlines."""

    def __init__(self, callback: Policy, stores: Mapping[str, Any], activity: object) -> None:
        """Bind resources and a counter notification scope for this generation."""
        self.activity = activity
        self.config = registration(callback)
        self.options = self.config.options
        self.policy = callback
        self.store = stores[self.config.store]
        self.registry = (
            stores.get(self.config.registry) if self.config.registry else None
        )
        self.metrics = {m.name: m for m in (*BUILTINS, *self.options.metrics)}
        self.exports = OnlineExports(self.store)
        self.queue: asyncio.Queue[Turn] = asyncio.Queue(self.options.queue_size)
        self.tasks: set[asyncio.Task[None]] = set()
        self.offered = 0
        self.admitted = 0
        self.persisted = 0
        self.dropped = 0
        self.skipped = 0
        self.failed = 0

    def offer(self, turn: Turn) -> None:
        """One full policy queue must not prevent another policy seeing this turn."""
        if (turn.occurrence is not None) != (self.config.scope == "tool_call"):
            return
        self.offered += 1
        if turn.sample >= self.config.sample_rate:
            self.skipped += 1
            return
        try:
            self.queue.put_nowait(turn)
        except asyncio.QueueFull:
            self.dropped += 1
            return
        self.tasks = {task for task in self.tasks if not task.done()}
        if len(self.tasks) < self.options.concurrency:
            self.tasks.add(asyncio.create_task(self._drain()))

    async def _drain(self) -> None:
        """Hold only admitted work in this policy's bounded task pool."""
        while not self.queue.empty():
            turn = self.queue.get_nowait()
            try:
                result = await self.evaluate(turn)
                if result is None:
                    self.skipped += 1
                elif await self._deliver(result):
                    self.persisted += 1
                    _AUDIT.info(
                        "eval.online.saved",
                        operation="save",
                        trigger="runtime",
                        outcome="committed",
                    )
                    if result.scores:
                        self.exports.publish(
                            result, (turn.event.trace_id, turn.event.span_id)
                        )
            except Exception:
                self.failed += 1
                _AUDIT.warning(
                    "eval.online.failed",
                    operation="evaluate",
                    trigger="runtime",
                    outcome="failed",
                )
            finally:
                self.queue.task_done()
                publish(self.activity, ("eval", "counters"))

    async def _invoke(self, fn: Callable[..., Any], *args: Any) -> Any:
        """Give sync and async policies the same deadline without blocking peers."""
        return await asyncio.wait_for(
            call(partial(fn, *args[:-1]), args[-1]), self.options.timeout_seconds
        )

    async def _deliver(self, result: EvaluationResult) -> bool:
        """Use capture stores for structural captures and one connector contract otherwise."""
        structural = (result.capture or {}).keys() <= _STRUCTURAL_FIELDS
        if (
            result.mode == "capture"
            and structural
            and isinstance(self.store, CaptureStore)
        ):
            await asyncio.wait_for(
                self.store.append(_capture_record(result)), self.options.timeout_seconds
            )
            return True
        # Retry the detached result only. A write failure must never replay policy
        # code, metered scoring, or a live tool call.
        for attempt in range(3):
            try:
                saved = await self._invoke(
                    self.store.save_evaluation, result.model_copy(deep=True)
                )
                return saved is not False
            except (OSError, TimeoutError):
                if attempt == 2:
                    raise
                await asyncio.sleep(0.05 * (2**attempt))
        return False

    async def _event(self, turn: Turn) -> EvaluationEvent:
        """Give each callback only its authorized references, metadata and registry matches."""
        if self.registry is not None and turn.observations:
            calls = await self._invoke(resolve_calls, turn.observations, self.registry)
        else:
            calls = resolve_calls(turn.observations, None)
        metadata = {
            k: turn.event.metadata[k]
            for k in self.options.metadata_keys
            if k in turn.event.metadata
        }
        event = replace(
            _calls(turn.event, calls) if calls else turn.event,
            metadata=MappingProxyType(metadata),
            conversation_id=_conversation(turn, self.config),
            session_id=turn.session if self.config.capture_session_id else None,
            user_id=turn.user if self.config.capture_user_id else None,
        )
        return await projected(
            event, self.options.project, self.options.timeout_seconds
        )

    def _assignment(
        self, event: EvaluationEvent, decision: EvaluationDecision
    ) -> EvaluationAssignment:
        """External checks may have no installed scorer or different versions."""
        metrics = []
        for index, name in enumerate(decision.metrics):
            local = self.metrics.get(name)
            version = local.version if local else "1"
            if decision.versions:
                version = decision.versions[index]
            threshold = local.threshold if local and local.version == version else None
            metrics.append(
                AssignedMetric(metric=name, version=version, threshold=threshold)
            )
        return EvaluationAssignment(
            metrics=tuple(metrics),
            conversation_id=event.conversation_id,
            evidence=event.evidence
            if decision.retain_evidence and _capture_enabled()
            else None,
        )

    async def evaluate(self, turn: Turn) -> EvaluationResult | None:
        """Invoke the policy once. A bare return produces no score or storage record."""
        event = await self._event(turn)
        argument = _tool_view(event) if turn.occurrence else event
        decision = await self._invoke(self.policy, argument)
        if decision is None:
            return None
        if not isinstance(decision, EvaluationDecision):
            raise TypeError("return evals.evaluate, evals.defer, evals.capture or None")
        if not self._selected(turn, decision):
            return None
        self.admitted += 1
        publish(self.activity, ("eval", "counters"))
        # Retention and scoring have distinct semantics. Disabling capture
        # must not change which calls a metric evaluates on the same turn.
        retain = _capture_enabled()
        if not retain and decision.mode == "capture":
            return None
        data, calls = project_capture(decision.capture, event, argument)
        if calls:
            event = _calls(event, calls)
        if not retain:
            data = {}
        # A scorer sees the projected turn without the callback's raw owner grants.
        event = replace(event, session_id=None, user_id=None)
        return await self._result(turn, event, data, decision)

    def _selected(self, turn: Turn, decision: EvaluationDecision) -> bool:
        """Use independent samples while retaining the historical upgrade cohort."""
        event = turn.event
        identity = event.invocation_id
        if decision.mode == "sample" and self.config.name != "migrated-online":
            identity = json.dumps(
                [self.config.name, self.config.version, identity, turn.occurrence]
            )
        return selected(event.agent_name, identity, decision)

    async def _result(
        self,
        turn: Turn,
        event: EvaluationEvent,
        data: dict[str, Any],
        decision: EvaluationDecision,
    ) -> EvaluationResult:
        """Bind policy identity independently of response identity and agent revision."""
        results = ()
        assignment = None
        if decision.mode == "defer":
            assignment = self._assignment(event, decision)
        elif decision.mode != "capture":
            metrics = [self.metrics[name] for name in decision.metrics]
            if any(metric.metered for metric in metrics) and not callable(
                getattr(self.store, "reserve_call", None)
            ):
                raise ValueError("metered evaluation requires a budget store")
            results = await scores(
                metrics, event, self.store, event.agent_name, self.options
            )
        return EvaluationResult(
            agent=event.agent_name,
            response_id=event.invocation_id,
            revision=self.options.revision,
            configuration=self.config.name,
            policy_version=self.config.version,
            occurrence_id=turn.occurrence,
            capture=data or None,
            completed_at=turn.completed,
            outcome=event.status,
            elapsed_ms=event.elapsed_ms,
            total_tokens=event.total_tokens,
            tool_count=len(event.tool_calls),
            tool_error=event.tool_error,
            mode=decision.mode,
            reason=decision.reason,
            selected=True,
            scores=results,
            assignment=assignment,
        )

    async def close(self) -> None:
        """Give admitted turns a finite shutdown window before stores close."""
        if self.tasks:
            _, pending = await asyncio.wait(self.tasks, timeout=5)
            for task in pending:
                task.cancel()
            await asyncio.gather(*pending, return_exceptions=True)
        if self.exports.dispatcher.destinations:
            await asyncio.to_thread(self.exports.dispatcher.close)


class WorkerGroup:
    """Dispatch each observation once to independent registration queues."""

    def __init__(self, callbacks: Sequence[Policy], stores: Mapping[str, Any]) -> None:
        """Keep store identity shared across policies in this generation."""
        self.activity = object()
        self.workers = [PolicyWorker(callback, stores, self.activity) for callback in callbacks]

    def offer(self, frame: Frame) -> None:
        """Dispatch without waiting for any earlier policy's persistence."""
        turn = Turn.from_frame(frame)
        for worker in self.workers:
            worker.offer(turn)
        # Dropped and sampled-out turns never reach a worker's drain.
        publish(self.activity, ("eval", "counters"))

    def counters(self) -> dict[str, dict[str, int]]:
        """Return only fixed aggregate counters, never event contents or free-form labels."""
        return {
            w.config.name: dict(
                offered=w.offered,
                admitted=w.admitted,
                skipped=w.skipped,
                persisted=w.persisted,
                dropped=w.dropped,
                failed=w.failed,
            )
            for w in self.workers
        }

    @property
    def dropped(self) -> int:
        return sum(worker.dropped for worker in self.workers)

    async def close(self) -> None:
        """Drain concurrently so shutdown time does not scale with policy count."""
        await asyncio.gather(*(worker.close() for worker in self.workers))

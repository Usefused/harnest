"""Collect bounded response facts once and hand them to isolated online policies."""

from __future__ import annotations

from collections.abc import Mapping, Sequence
from dataclasses import dataclass
from hashlib import sha256
import os
import time
from typing import Any

from ._eval_exports import trace_ids
from ._eval_handoff import Frame, Origin, ToolFact, input_text, tool_events
from ._eval_observations import ToolObservation, ToolObservations
from ._eval_online_types import EvaluationStore, Evidence
from ._eval_policy import Policy, OnlineRegistration
from ._eval_process import ProcessDispatcher
from ._eval_scoring import fits
from ._eval_worker import registration
from .runtime_contract import InvocationRequest, RuntimeEvent


@dataclass(slots=True)
class _Observation:
    """Collect only selected facts across waits, never a request or principal."""

    started: float
    origin: Origin
    tools: ToolObservations
    sample: float
    collect_turn: bool
    neutral: tuple[ToolFact, ...] = ()
    text: str | None = None
    excluded: bool = False


def configure_online(
    agent: str, listeners: Sequence[Any], stores: Mapping[str, Any]
) -> OnlineRuntime | None:
    """An empty or disabled registry creates neither a driver nor a worker."""
    callbacks = [item.callback for item in listeners if item.phase == "eval_online"]
    if not callbacks or os.getenv("HARNEST_EVAL_ONLINE", "").strip().lower() in {
        "0",
        "off",
        "false",
        "no",
        "disabled",
    }:
        return None
    active = [
        callback for callback in callbacks if registration(callback).sample_rate > 0
    ]
    return OnlineRuntime(agent, active, stores) if active else None


def _metadata(keys: frozenset[str], values: Mapping[str, Any]) -> dict[str, Any]:
    """Snapshot requested bounded scalars without passing request objects to IPC."""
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
    return result


def _sample(identity: str) -> float:
    """Use one hash for all configured early thresholds."""
    return int.from_bytes(sha256(identity.encode()).digest()[:8], "big") / (1 << 64)


def _projection_rate(configs: Sequence[OnlineRegistration]) -> float:
    """A broader structural policy cannot authorize text for an unsampled peer."""
    return max(
        (
            c.sample_rate
            for c in configs
            if c.scope == "invocation" and c.options.project
        ),
        default=0,
    )


def _completed_evidence(
    text: str | None, payload: Mapping[str, Any]
) -> Evidence | None:
    """Forward only bounded text for explicitly enabled projections on a completed response."""
    if text is None or payload["status"] != "completed":
        return None
    evidence = Evidence(text, payload.get("outputText") or "")
    if not fits(evidence):
        raise ValueError("oversized evidence")
    return evidence


def _reported_model(payload: Mapping[str, Any]) -> str | None:
    """Read a bounded tail of normalized output, ignoring caller-provided metadata."""
    output = payload.get("output")
    if not isinstance(output, (list, tuple)):
        return None
    for item in reversed(output[-32:]):
        if type(item) is dict and item.get("type") == "agent_metadata":
            model = item.get("model")
            if type(model) is str and 0 < len(model) <= 256:
                return model
    return None


class OnlineRuntime:
    """Bind the original receipt to one terminal handoff with optional call observations."""

    def __init__(
        self, agent: str, callbacks: Sequence[Policy], stores: Mapping[str, Any]
    ) -> None:
        """Precompute the union of all bounds outside the serving path."""
        self.agent = agent
        configs = [registration(callback) for callback in callbacks]
        self.stores = {
            c.name: stores[c.store]
            for c in configs
            if isinstance(stores[c.store], EvaluationStore)
        }
        self._configure_projection(configs)
        self._configure_sampling(configs)
        self._active: dict[str, _Observation] = {}
        self.dispatch = ProcessDispatcher(callbacks)
        self._lost = 0

    def _configure_projection(self, configs: Sequence[OnlineRegistration]) -> None:
        """Only copy content and identifiers requested by at least one registration."""
        self._keys = frozenset(k for c in configs for k in c.options.metadata_keys)
        if len(self._keys) > 128:
            raise ValueError("online evaluations may share up to 128 metadata keys")
        self._project_rate = _projection_rate(configs)
        self._user = any(
            c.capture_user_id or c.options.conversation_secret for c in configs
        )
        self._session = any(
            c.capture_session_id or c.options.conversation_secret for c in configs
        )

    def _configure_sampling(self, configs: Sequence[OnlineRegistration]) -> None:
        """A full-coverage registration must not be sampled out by a narrower peer."""
        turn_rates = [c.sample_rate for c in configs if c.scope == "invocation"]
        call_rates = [c.sample_rate for c in configs if c.scope == "tool_call"]
        self._turn_rate = max(turn_rates, default=0)
        self._call_rate = max(call_rates, default=0)
        self._hash_turns = any(rate < 1 for rate in turn_rates)
        self._hash_calls = any(rate < 1 for rate in call_rates)

    @property
    def dropped(self) -> int:
        return self.dispatch.dropped + self._lost

    def start(self) -> None:
        """Start the process dispatcher at the host's lifespan boundary."""
        self.dispatch.start()

    def begin(
        self,
        identity: str,
        *,
        user_id: str,
        session_id: str,
        metadata: Mapping[str, Any],
        transport: str | None,
    ) -> None:
        """Snapshot trace and metadata before a timeout can bypass driver observation."""
        try:
            sample = _sample(self.agent + "/" + identity) if self._hash_turns else 0.0
            collect_turn = sample < self._turn_rate
            if not collect_turn and not self._call_rate:
                return
            trace, span = trace_ids()
            origin = Origin(
                self.agent,
                identity,
                transport,
                _metadata(self._keys, metadata) if self._keys else None,
                trace,
                span,
                user_id if self._user else None,
                session_id if self._session else None,
            )
            tools = ToolObservations(
                (lambda item: self._tool(origin, item)) if self._call_rate else None
            )
            self._active[identity] = _Observation(
                time.monotonic(), origin, tools, sample, collect_turn
            )
        except Exception:
            self._lost += 1

    def _tool(self, origin: Origin, item: ToolObservation) -> None:
        """Send a terminal call independently, without waiting for a final answer."""
        if origin.invocation_id not in self._active:
            return
        sample = (
            _sample(f"{self.agent}/{origin.invocation_id}/{item.id}")
            if self._hash_calls
            else 0.0
        )
        if sample >= self._call_rate:
            return
        self.dispatch.offer(
            Frame(
                origin,
                item.outcome,
                time.time_ns() // 1_000_000,
                item.duration_ms,
                sample,
                observations=(item,),
                occurrence=item.id,
            )
        )

    def observer(self, request: InvocationRequest) -> ToolObservations | None:
        """Bypass the driver instrumentation for turns excluded at the receipt boundary."""
        item = self._active.get(request.invocation_id)
        return item.tools if item else None

    def observe(
        self,
        request: InvocationRequest,
        events: Sequence[RuntimeEvent],
        *,
        stream: tuple[ToolFact, ...] | None = None,
    ) -> None:
        """Use neutral tool events for drivers without managed execution observations."""
        item = self._active.get(request.invocation_id)
        if item is None or not item.collect_turn:
            return
        try:
            if item.tools.total:
                # A managed execution on resume supersedes earlier neutral facts.
                item.neutral = ()
            else:
                item.neutral = stream if stream is not None else tool_events(events)
            if item.sample < self._project_rate:
                item.text = input_text(request.input)
        except Exception:
            item.excluded = True

    def finish(self, identity: str, payload: Mapping[str, Any]) -> None:
        """Release the receipt even on drop and never wait for a consumer."""
        item = self._active.pop(identity, None)
        if item is None or not item.collect_turn:
            return
        try:
            if item.excluded or item.tools.truncated:
                raise ValueError("incomplete observation")
            # Only detached facts cross the queue. Tool callbacks share the origin
            # but never receive invocation text or the mutable accumulator.
            self.dispatch.offer(
                Frame(
                    item.origin,
                    payload["status"],
                    time.time_ns() // 1_000_000,
                    int((time.monotonic() - item.started) * 1000),
                    item.sample,
                    item.tools.snapshot(),
                    neutral=item.neutral,
                    total_tokens=(payload.get("usage") or {}).get("totalTokens"),
                    model=_reported_model(payload),
                    evidence=_completed_evidence(item.text, payload),
                )
            )
        except Exception:
            self._lost += 1

    async def close(self) -> None:
        """Revoke incomplete observations before draining the handoff."""
        self._active.clear()
        await self.dispatch.close()

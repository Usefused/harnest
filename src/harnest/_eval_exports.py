"""Project committed online scores and finalized offline runs into independent deliveries."""

from __future__ import annotations

from collections.abc import Iterable, Iterator
from contextlib import contextmanager
from contextvars import ContextVar
from dataclasses import dataclass, field
from hashlib import sha256
import json
import time
from typing import TYPE_CHECKING, Any
from uuid import uuid4

try:
    from opentelemetry import trace
except ImportError:
    # OpenTelemetry is optional; trace correlation yields (None, None) when absent.
    trace = None  # type: ignore[assignment]

from ._eval_components import selected_exporters
from ._eval_delivery import ExportDispatcher
from ._eval_export_api import EvalMetricOutcome, ExportEvent
from ._eval_runner_config import BUILTIN_RUNNER
from .logging import get_logger

if TYPE_CHECKING:
    from ._eval_online_types import EvaluationResult, EvaluationStore

_AUDIT = get_logger("eval.export.audit")


def _emit(dispatcher: ExportDispatcher, scope: str, index: int, **fields: Any) -> None:
    """Identify each metric occurrence independently of its delivery time or destination."""
    try:
        identity = [scope, index, *(fields.get(key) for key in (
            "source", "kind", "agent", "revision", "response_id", "run_id",
            "runner", "suite_id", "case_id", "turn", "metric", "version",
        ))]
        event_id = sha256(json.dumps(identity).encode()).hexdigest()
        dispatcher.submit(ExportEvent(event_id=event_id, **fields))
    except Exception:
        # Invalid identifiers or unavailable destinations cannot undo the local result.
        _AUDIT.warning("eval.export", operation="prepare", trigger="eval", outcome="dropped")


def trace_ids() -> tuple[str | None, str | None]:
    """Capture only local span identifiers before detaching from the request context."""
    # Return empty IDs cleanly when optional opentelemetry-api is not installed.
    if trace is None:
        return None, None
    span = trace.get_current_span().get_span_context()
    if span.is_valid and not span.is_remote:
        return f"{span.trace_id:032x}", f"{span.span_id:016x}"
    return None, None


class OnlineExports:
    """Freeze deployment scope and selected exporters before worker context isolation."""

    def __init__(self, store: EvaluationStore) -> None:
        self.dispatcher = ExportDispatcher(selected_exporters("online"))
        self.scope = getattr(store, "_space", "")

    def publish(self, result: EvaluationResult, ids: tuple[str | None, str | None]) -> None:
        """Emit only metric outcomes from a newly committed result."""
        if not self.dispatcher.destinations:
            return
        for index, score in enumerate(result.scores):
            _emit(
                self.dispatcher, self.scope + result.record_id, index, source="online", kind="metric",
                agent=result.agent, revision=result.revision, response_id=result.response_id,
                completed_at=result.completed_at, trace_id=ids[0], span_id=ids[1],
                metric=score.metric, version=score.version, status=score.status,
                score=score.score, threshold=score.threshold,
            )


@dataclass
class _OfflineRun:
    """Share a run ID across all packages and prevent duplicate built-in reports."""

    agent: str
    dispatcher: ExportDispatcher
    run_id: str = field(default_factory=lambda: uuid4().hex)
    published: set[str] = field(default_factory=set)


_offline: ContextVar[_OfflineRun | None] = ContextVar("offline_exports", default=None)


def offline_active() -> bool:
    """Suppress production evaluation for the CLI's in-process test client."""
    return _offline.get() is not None


@contextmanager
def offline_exports(agent: str) -> Iterator[None]:
    """Start one isolated export scope for both custom runners and built-in-only runs."""
    dispatcher = ExportDispatcher(selected_exporters("offline"))
    run = _OfflineRun(agent, dispatcher)
    token = _offline.set(run)
    try:
        yield
    except Exception:
        # Built-in discovery can fail before constructing its result collector.
        if not run.published:
            publish_runner(BUILTIN_RUNNER, "error")
        raise
    finally:
        _offline.reset(token)
        dispatcher.close()


def publish_runner(
    name: str, status: str, outcomes: Iterable[EvalMetricOutcome] = (),
) -> None:
    """Publish explicit outcomes and a verdict, never a runner's native artifacts."""
    run = _offline.get()
    if run is None or not run.dispatcher.destinations or name in run.published:
        return
    run.published.add(name)
    shared: dict[str, Any] = dict(
        source="offline", agent=run.agent, runner=name,
        run_id=run.run_id, completed_at=int(time.time() * 1000),
    )
    try:
        for index, item in enumerate(outcomes):
            _emit(run.dispatcher, run.run_id, index, kind="metric", **shared, **item.model_dump())
    except Exception:
        _AUDIT.warning("eval.export", operation="outcomes", trigger="eval", outcome="dropped")
    _emit(run.dispatcher, run.run_id, 0, kind="summary", status=status, **shared)

"""Collect completed managed tool traces and serve authorized learned skills."""

from __future__ import annotations

from collections.abc import AsyncIterator, Iterator, Mapping
from contextlib import contextmanager
from contextvars import ContextVar
from dataclasses import dataclass, field
import re
from typing import Any

from .agent_principal import permissions_are_available
from .learning import SkillCandidate, SkillLearning, SkillReview
from .lifecycle import LifecycleListener
from .lifecycle_transition import Next
from .logging import get_logger
from .runtime_auth import _active_authenticated_principal
from .runtime_contract import InvocationRequest, InvocationResult, RuntimeEvent
from .skills import (
    SkillContext,
    SkillDocument,
    SkillNotFoundError,
    SkillPage,
    SkillSource,
    SkillValidationError,
    _rank_skill_descriptors,
)
from .tool_lifecycle import ToolCallRequest, ToolLifecycleContext
from .tracing import current_trace_ids


_AUDIT = get_logger("skill.learning")
_ACTIVE: ContextVar[_Trace | None] = ContextVar("learning_trace", default=None)


def _scope(learning: SkillLearning, user: str) -> SkillReview | None:
    """Never take tenant scope from prompts, session state, or request metadata."""

    scope = learning.policy.scope
    if scope == "agent":
        return learning.review()
    principal = _active_authenticated_principal()
    if principal is None or principal.user_id != user:
        return None
    subject = user if scope == "user" else principal.claims.get(f"{scope}_id")
    if not isinstance(subject, str) or not subject.strip():
        return None
    return learning.review(subject=subject)


class LearnedSource(SkillSource):
    """Make only active versions available through normal skill access."""

    def __init__(self, learning: SkillLearning) -> None:
        """Bind one dynamic source to the root agent's tool set."""

        self.learning = learning

    async def _visible(self, context: SkillContext) -> tuple[SkillCandidate, ...]:
        """Recheck authorization on every list and load, including pinned versions."""

        if context.agent_name != self.learning.agent:
            return ()
        review = _scope(self.learning, context.user_id)
        if review is None:
            return ()
        permissions = self.learning._permissions
        return tuple(
            item
            for item in await review.list()
            if item.status == "active"
            and all(
                name in permissions and permissions_are_available(permissions[name])
                for name in item.tools
            )
        )

    async def list(
        self,
        context: SkillContext,
        *,
        query: str | None = None,
        cursor: str | None = None,
        limit: int = 50,
    ) -> SkillPage:
        """Search and page a single bounded scope without exposing evidence."""

        if cursor is not None and not re.fullmatch(r"[0-9]{1,3}", cursor):
            raise SkillValidationError("invalid learned skill cursor")
        index = int(cursor or 0)
        items = tuple(
            item.document().descriptor for item in await self._visible(context)
        )
        if query:
            items = _rank_skill_descriptors(items, query)
        end = index + limit
        return SkillPage(items[index:end], str(end) if end < len(items) else None)

    async def load(
        self,
        skill_id: str,
        context: SkillContext,
        *,
        version: str | None = None,
    ) -> SkillDocument:
        """Do not reveal whether an unavailable ID exists in another scope."""

        for item in await self._visible(context):
            if item.name == skill_id and version in (None, item.version):
                return item.document()
        raise SkillNotFoundError("learned skill unavailable")


@dataclass(slots=True)
class _Trace:
    """Record only names from executed tools, never the model's claimed actions."""

    learning: SkillLearning
    invocation: str
    tools: list[str] = field(default_factory=list)
    pending: str | None = None
    nomination: str | None = None
    invalid: bool = False
    verified: bool = False

    def start(self, name: str) -> None:
        """Parallel calls do not imply a safe serial ordering for a new skill."""

        if (
            self.pending
            or name not in self.learning._permissions
            or len(self.tools) >= 16
        ):
            self.invalid = True
        else:
            self.pending = name

    def finish(self, name: str, result: Any) -> None:
        """Require a matching completion and reject structured failures."""

        if self.pending != name or _failed(result):
            self.invalid = True
        else:
            self.tools.append(name)
            self.pending = None

    async def commit(self, user: str) -> None:
        """Ignore incomplete traces and isolate capture failures from successful replies."""

        if self.invalid or self.pending or not self.tools:
            return
        if self.learning.policy.requireOutcome and not self.verified:
            return
        try:
            review = _scope(self.learning, user)
            if review is not None:
                trace, _ = current_trace_ids()
                await review._observe(
                    tuple(self.tools),
                    self.invocation,
                    trace,
                    self.nomination,
                    verified=self.verified,
                )
        except Exception as exc:  # noqa: BLE001 - never replace a successful response
            _AUDIT.warning(
                "skill.observation.failed",
                trigger="runtime",
                outcome="failed",
                error_type=type(exc).__name__,
            )


def _failed(result: Any) -> bool:
    """Recognize common explicit negative outcomes without interpreting free text."""

    if result is False:
        return True
    if not isinstance(result, Mapping):
        return False
    try:
        return bool(
            result.get("error")
            or result.get("isError")
            or result.get("success") is False
            or result.get("ok") is False
            or result.get("status") in ("error", "failed", "denied", "pending")
        )
    except Exception:  # noqa: BLE001 - custom mapping access must not break a response
        return True


def nominate(context: SkillContext, name: str, reason: str) -> bool:
    """Accept one safe workflow label, leaving free-form rationale out of storage."""

    active = _current(context)
    if active is None:
        return False
    if not re.fullmatch(r"[a-z][a-z0-9]*(?:-[a-z0-9]+)*", name) or len(name) > 64:
        raise SkillValidationError(
            "use a lowercase kebab-case name of at most 64 characters"
        )
    if not isinstance(reason, str) or not reason.strip():
        raise SkillValidationError("a proposal requires a reason")
    active.nomination = name
    return True


def record_outcome(context: SkillContext, successful: bool) -> None:
    """Let trusted application code veto false positives or confirm business success."""

    if type(successful) is not bool:
        raise TypeError("successful must be a boolean")
    trace = _current(context)
    if trace is not None:
        # A later positive signal cannot erase a failure in the same workflow.
        trace.verified = successful
        trace.invalid |= not successful


def _current(context: ToolLifecycleContext | SkillContext) -> _Trace | None:
    """Exclude nested agents and any call outside the observed root invocation."""

    trace = _ACTIVE.get()
    if trace is None or trace.learning.agent != context.agent_name:
        return None
    if trace.invocation != context.invocation_id:
        return None
    if isinstance(context, ToolLifecycleContext) and context.tool_name == "list_skills":
        # Discovery often precedes a new workflow. Loading an existing skill,
        # however, should not count as independent evidence for a new one.
        return None
    return trace


def _before(context: ToolLifecycleContext, request: ToolCallRequest) -> Next[Any]:
    """Capture dispatch order before any authored interception."""

    trace = _current(context)
    if trace is not None:
        trace.start(request.name)
    return context.next()


def _after(context: ToolLifecycleContext, result: Any) -> Next[Any]:
    """Only a completed lifecycle can confirm a step."""

    trace = _current(context)
    if trace is not None:
        trace.finish(context.tool_name, result)
    return context.next()


def _error(context: ToolLifecycleContext, error: BaseException) -> None:
    """Exclude even recovered tool exceptions from success evidence."""

    trace = _current(context)
    if trace is not None:
        trace.invalid = True


def learning_listeners() -> tuple[LifecycleListener, ...]:
    """Use trusted tool callbacks even when a deployment hides public tool events."""

    return (
        LifecycleListener(
            "before_tool", _before, -(10**9), "harnest.learning", 1, "before"
        ),
        LifecycleListener("after_tool", _after, 10**9, "harnest.learning", 2, "after"),
        LifecycleListener("on_tool_error", _error, 0, "harnest.learning", 3, "error"),
    )


@contextmanager
def _observing(trace: _Trace) -> Iterator[None]:
    """Keep the proposal binding out of the caller consuming a stream."""

    token = _ACTIVE.set(trace)
    try:
        yield
    finally:
        _ACTIVE.reset(token)


class _LearningDriver:
    """Finalize evidence only on normal return or full stream exhaustion."""

    def __init__(self, driver: Any, learning: SkillLearning) -> None:
        """Leave resource ownership and shutdown with the wrapped pipeline."""

        self._driver = driver
        self._learning = learning

    def __getattr__(self, name: str) -> Any:
        """Forward session, startup, shutdown and continuation operations."""

        return getattr(self._driver, name)

    async def invoke(self, request: InvocationRequest) -> InvocationResult:
        """Discard failed or suspended traces without changing the exception."""

        trace = _Trace(self._learning, request.invocation_id)
        with _observing(trace):
            result = await self._driver.invoke(request)
        if (result.text.strip() or result.result is not None) and not _failed(
            result.result
        ):
            await trace.commit(request.user_id)
        return result

    async def stream(self, request: InvocationRequest) -> AsyncIterator[RuntimeEvent]:
        """Do not count interrupted, cancelled or abandoned streams."""

        trace = _Trace(self._learning, request.invocation_id)
        iterator = self._driver.stream(request)
        answered = False
        try:
            while True:
                with _observing(trace):
                    event = await anext(iterator, None)
                if event is None:
                    break
                answered |= _answered(event)
                if _failed_event(event):
                    trace.invalid = True
                yield event
        finally:
            if hasattr(iterator, "aclose"):
                await iterator.aclose()
        if answered:
            await trace.commit(request.user_id)


def _failed_event(event: RuntimeEvent) -> bool:
    """Exclude failed structured outputs even when a stream also emitted text."""

    if event.get("type") == "graph_output":
        return _failed(event.get("result"))
    return event.get("type") == "error"


def _answered(event: RuntimeEvent) -> bool:
    """Exclude streams that only yielded tool activity or reasoning."""

    if event.get("type") == "message":
        return bool(str(event.get("text") or "").strip())
    return event.get("type") == "graph_output" and event.get("result") is not None


def with_skill_learning(driver: Any, application: Any) -> Any:
    """Leave the production driver unchanged when learning is absent."""

    learning = getattr(application, "skill_learning", None)
    return driver if learning is None else _LearningDriver(driver, learning)

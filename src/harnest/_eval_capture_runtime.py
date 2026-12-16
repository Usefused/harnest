"""Observe managed invocations and neutral tool events for registered evaluations."""

from __future__ import annotations

from collections.abc import AsyncIterator, Mapping, Sequence
from typing import Any

from ._eval_handoff import MAX_TOOL_EVENTS, ToolFact, tool_fact
from ._eval_observations import ToolObservations
from ._eval_online_runtime import OnlineRuntime, configure_online
from .runtime_contract import AgentInfo, InvocationRequest, InvocationResult, RuntimeEvent


def production_driver(
    driver: Any, listeners: Sequence[Any], stores: Mapping[str, Any]
) -> tuple[Any, OnlineRuntime | None]:
    """Keep offline runs and agents with no registrations free of observers."""
    from ._eval_exports import offline_active

    if not listeners or offline_active():
        return driver, None
    online = configure_online(driver.info.id, listeners, stores)
    if online is None:
        return driver, None
    return EvalCaptureRuntimeDriver(driver, online), online


def with_eval_capture(driver: Any, application: Any) -> Any:
    """Compose production observers with the independent skill learning driver."""
    from ._learning_runtime import with_skill_learning

    return production_driver(
        with_skill_learning(driver, application),
        getattr(application, "lifecycle_extensions", ()),
        getattr(application, "custom_stores", {}),
    )[0]


class EvalCaptureRuntimeDriver:
    """Scope managed tool observations to the underlying driver call."""

    def __init__(self, driver: Any, online: OnlineRuntime) -> None:
        self._driver = driver
        self._online = online

    @property
    def info(self) -> AgentInfo:
        """Read live driver metadata directly during request validation."""
        return self._driver.info

    def __getattr__(self, name: str) -> Any:
        return getattr(self._driver, name)

    async def invoke(self, request: InvocationRequest) -> InvocationResult:
        """Keep results unchanged even if projecting evidence fails."""
        observer = self._online.observer(request)
        if observer is None:
            return await self._driver.invoke(request)
        with observer.activate():
            result = await self._driver.invoke(request)
            self._online.observe(request, result.events)
            return result

    async def stream(self, request: InvocationRequest) -> AsyncIterator[RuntimeEvent]:
        """Never accumulate streamed text or unbounded tool payloads."""
        observer = self._online.observer(request)
        if observer is None:
            async for event in self._driver.stream(request):
                yield event
            return
        events: list[ToolFact] = []
        with observer.activate():
            try:
                async for event in self._driver.stream(request):
                    if not observer.total and not observer.truncated:
                        _stream_fact(observer, events, event)
                    yield event
            finally:
                self._online.observe(request, (), stream=tuple(events))

    async def close(self) -> None:
        """Drain the independent worker before releasing the parent driver."""
        try:
            await self._online.close()
        finally:
            await self._driver.close()


def _stream_fact(
    observer: ToolObservations, events: list[ToolFact], event: RuntimeEvent
) -> None:
    """Detach only structural tool facts, keeping malformed events out of the response path."""
    try:
        kind = event.get("type")
        if kind not in ("tool_call", "tool_result"):
            return
        if len(events) >= MAX_TOOL_EVENTS:
            observer.truncated = True
            return
        events.append(tool_fact(event, kind == "tool_call"))
    except Exception:
        observer.truncated = True

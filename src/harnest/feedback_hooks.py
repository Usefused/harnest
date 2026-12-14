"""Dispatch validation hooks and deliver committed feedback changes across restarts."""

from __future__ import annotations

import asyncio
from collections.abc import AsyncIterator, Callable, Sequence
from contextlib import asynccontextmanager, suppress
import inspect
from typing import Any

from .feedback_types import (
    FeedbackContext,
    FeedbackDelivery,
    FeedbackFailure,
    FeedbackKey,
    FeedbackOutbox,
    FeedbackRejected,
    FeedbackState,
    FeedbackStore,
    StaleFeedback,
    Vote,
)
from .lifecycle import LifecycleListener
from .logging import get_logger

_AUDIT = get_logger("feedback.audit")


async def _invoke(
    callback: Callable[..., Any], ctx: FeedbackContext, value: Any
) -> None:
    """Run blocking callbacks off the event loop and reject implicit transformations."""
    if inspect.iscoroutinefunction(callback):
        result = callback(ctx, value)
    else:
        result = await asyncio.to_thread(callback, ctx, value)
    if inspect.isawaitable(result):
        result = await result
    if result is not None:
        raise TypeError("feedback hooks must return None")


def _after_listeners(
    listeners: Sequence[LifecycleListener],
) -> dict[str, Callable[..., Any]]:
    """Reject ambiguous delivery identities during application construction."""
    result = {}
    for item in listeners:
        if item.phase == "feedback_after":
            name = f"{item.relative_path}:{item.function_name}"
            if name in result:
                raise ValueError("duplicate feedback.after listener")
            result[name] = item.callback
    return result


class FeedbackHooks:
    """Keep pre-commit policy separate from retryable post-commit delivery."""

    def __init__(
        self, agent: str, store: FeedbackStore, listeners: Sequence[LifecycleListener]
    ) -> None:
        """Bind delivery to source names so changing line numbers preserves retries."""
        self.agent = agent
        self.store = store
        self.before = [x.callback for x in listeners if x.phase == "feedback_before"]
        self.errors = [x.callback for x in listeners if x.phase == "feedback_on_error"]
        self.after = _after_listeners(listeners)
        self.outbox = store if isinstance(store, FeedbackOutbox) else None
        if self.after and self.outbox is None:
            raise ValueError("feedback.after requires a FeedbackOutbox store")
        self.wake = asyncio.Event()

    async def _notify(self, ctx: FeedbackContext, failure: FeedbackFailure) -> None:
        """Prevent error handlers from replacing the failure or recursively firing."""
        for callback in self.errors:
            try:
                await asyncio.wait_for(_invoke(callback, ctx, failure), 1)
            except Exception:
                _AUDIT.warning(
                    "feedback.on_error",
                    operation="on_error",
                    trigger="hook",
                    outcome="failed",
                )

    async def _validate(self, ctx: FeedbackContext, vote: Vote) -> None:
        """Allow explicit vetoes while hiding errors and messages from clients."""
        try:
            for callback in self.before:
                await asyncio.wait_for(_invoke(callback, ctx, vote), 5)
        except FeedbackRejected:
            raise
        except Exception as exc:
            await self._notify(ctx, FeedbackFailure("before", type(exc).__name__))
            raise RuntimeError("feedback validation unavailable") from None

    async def mutate(
        self, key: FeedbackKey, vote: Vote | None, revision: int | None
    ) -> FeedbackState:
        """Check ownership before callbacks and never let policy veto withdrawal."""
        ctx = FeedbackContext(key.agent, key.response_id)
        if vote is not None and self.before:
            try:
                current = await self.store.read(key)
            except KeyError:
                raise
            except Exception as exc:
                await self._notify(ctx, FeedbackFailure("store", type(exc).__name__))
                raise
            if revision is not None and revision != current.revision:
                raise StaleFeedback
            if vote == current.vote:
                return current
            # Recheck the observed version under lock after user code has run.
            revision = current.revision
            await self._validate(ctx, vote)
        return await self._save(ctx, key, vote, revision)

    async def _save(
        self,
        ctx: FeedbackContext,
        key: FeedbackKey,
        vote: Vote | None,
        revision: int | None,
    ) -> FeedbackState:
        """Wake the worker only after the transaction has committed."""
        try:
            if not self.after or self.outbox is None:
                return await self.store.replace(key, vote, revision)
            state = await self.outbox.replace_and_enqueue(
                key, vote, revision, tuple(self.after)
            )
        except (KeyError, StaleFeedback):
            raise
        except Exception as exc:
            await self._notify(ctx, FeedbackFailure("store", type(exc).__name__))
            raise
        self.wake.set()
        return state

    async def _deliver(self, job: FeedbackDelivery) -> bool:
        """Keep callback duration below the lease and report only failure type."""
        try:
            await asyncio.wait_for(
                _invoke(self.after[job.listener], job.context, job.event), 10
            )
            return True
        except Exception as exc:
            _AUDIT.warning(
                "feedback.after", operation="after", trigger="hook", outcome="failed"
            )
            await self._notify(
                job.context, FeedbackFailure("after", type(exc).__name__)
            )
            return False

    async def run(self, outbox: FeedbackOutbox) -> None:
        """Poll for due retries and other replicas' writes even without local activity."""
        while True:
            self.wake.clear()
            operation = "claim"
            try:
                job = await outbox.claim(self.agent, tuple(self.after))
                if job is not None:
                    _AUDIT.info(
                        "feedback.claim",
                        operation=operation,
                        trigger="hook",
                        outcome="committed",
                    )
                    success = await self._deliver(job)
                    operation = "ack" if success else "retry"
                    saved = await outbox.finish(job, success)
                    _AUDIT.info(
                        "feedback.finish",
                        operation=operation,
                        trigger="hook",
                        outcome="committed" if saved else "stale",
                    )
                    continue
            except Exception:
                _AUDIT.warning(
                    "feedback.delivery",
                    operation=operation,
                    trigger="hook",
                    outcome="failed",
                )
            with suppress(asyncio.TimeoutError):
                await asyncio.wait_for(self.wake.wait(), 1)


@asynccontextmanager
async def feedback_workers(app: Any) -> AsyncIterator[None]:
    """Keep the worker strictly inside the named stores' running lifetime."""
    hooks: FeedbackHooks | None = getattr(app.state, "feedback_hooks", None)
    if hooks is None or not hooks.after or hooks.outbox is None:
        yield
        return
    worker = asyncio.create_task(hooks.run(hooks.outbox))
    try:
        yield
    finally:
        worker.cancel()
        with suppress(asyncio.CancelledError):
            await worker

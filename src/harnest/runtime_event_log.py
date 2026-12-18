"""Durable log of a response's streamed frames, so clients can reconnect and catch up.

Frames are saved with the same sequence numbers the live stream sends, before
each frame reaches the client. Text and thinking deltas are batched (one write
per second or per 64 frames) so streaming does not cost a write per token; at
most the last batch can be missing after a crash. Records go through the
durability codec and expire after the retention period.
"""

from __future__ import annotations

import asyncio
from collections.abc import AsyncIterator, Callable, Mapping
import json
import time
from typing import Any

from ._durability_records import DurableRecords
from ._runtime_events import Subscription, publish
from .checkpoint import CheckpointStore, RunScope, get_durable_run_result
from .durability import durability_tier
from .logging import get_logger
from .runtime_contract import InvocationRequest
from .runtime_run_ownership import RUN_KIND, run_key_for


EVENT_KIND = "event"
_AUDIT = get_logger("response.events")
_DELTAS = frozenset({"response.text.delta", "response.thinking.delta"})
_TERMINAL = frozenset({"response.completed", "error"})
_PAGE = 200


class ResponseEventLog:
    """Record a response's frames and replay them to a reconnecting client."""

    def __init__(
        self,
        records: DurableRecords,
        application_id: str,
        *,
        retention_seconds: float = 7 * 86_400,
        flush_seconds: float = 1.0,
        batch_size: int = 64,
        poll_seconds: float = 0.5,
        clock: Callable[[], float] = time.time,
    ) -> None:
        """Bind the store and the batching and following intervals."""

        self._records = records
        self._application_id = application_id
        self._retention = retention_seconds
        self._flush_seconds = flush_seconds
        self._batch_size = batch_size
        self._poll = poll_seconds
        self._clock = clock

    def recorder(self, request: InvocationRequest) -> FrameRecorder:
        """Start recording one response's frames."""

        prefix = self._prefix(request.user_id, request.session_id, request.invocation_id)
        return FrameRecorder(self, prefix)

    async def exists(self, *, user_id: str, session_id: str, response_id: str) -> bool:
        """Report whether anything was recorded for this response and owner."""

        page = await self._records.list_records(
            EVENT_KIND, self._prefix(user_id, session_id, response_id), limit=1
        )
        return bool(page.records)

    async def replay(
        self, *, user_id: str, session_id: str, response_id: str, after: int, timeout: float
    ) -> AsyncIterator[tuple[str, dict[str, Any]]]:
        """Yield recorded frames after ``after``, then follow until the response ends."""

        prefix = self._prefix(user_id, session_id, response_id)
        lease = run_key_for(self._application_id, user_id, session_id, response_id)
        state = _Follow(after, asyncio.get_running_loop().time() + timeout)
        # Subscribe before reading so a write between the last page and sleep is retained.
        with Subscription(self._records.store, ("response", prefix)) as changes:
            while not state.done:
                new = 0
                async for name, payload in self._read_from(prefix, state):
                    new += 1
                    yield name, payload
                if state.done or not await self._keep_following(lease, state, new):
                    return
                await changes.wait(min(self._poll, state.deadline - asyncio.get_running_loop().time()))

    async def finish_recovery(self, scope: RunScope, store: CheckpointStore) -> None:
        """Append the terminal frame only to a stream that stopped mid-response."""

        prefix = self._prefix(scope.user_id, scope.session_id, scope.run_id)
        state = _Follow(-1, 0)
        async for _ in self._read_from(prefix, state):
            pass
        if state.done or state.cursor is None:
            return
        run = await store.get_run(scope=scope)
        if run is None or run.status not in {"completed", "failed", "cancelled"}:
            return
        result = await get_durable_run_result(store, scope=scope)
        if result is not None and run.status == "completed":
            data = result.completed_payload(scope.run_id, scope.session_id)
            data.pop("id")
        else:
            # A run without a saved result failed, unless its user stopped it.
            status = "cancelled" if run.status == "cancelled" else "failed"
            data = {"sessionId": scope.session_id, "status": status, "output": [], "outputText": "", "metadata": {}}
        data.update(type="response.completed", sequence=state.after + 1, responseId=scope.run_id)
        await self.write(prefix, [("response.completed", data)])

    async def write(self, prefix: str, frames: list[tuple[str, dict[str, Any]]]) -> None:
        """Save one batch under its first sequence number."""

        first = int(frames[0][1].get("sequence", 0))
        saved = await self._records.put_record(
            EVENT_KIND, f"{prefix}{first:010d}", {"frames": [list(frame) for frame in frames]},
            expires_at=self._clock() + self._retention,
        )
        if saved is not None:
            publish(self._records.store, ("response", prefix))

    async def _read_from(
        self, prefix: str, state: _Follow
    ) -> AsyncIterator[tuple[str, dict[str, Any]]]:
        """Read every page after the cursor, skipping frames the client already has."""

        while True:
            page = await self._records.list_records(EVENT_KIND, prefix, limit=_PAGE, cursor=state.cursor)
            for record in page.records:
                state.cursor = record.key
                for name, payload in record.value.get("frames", ()):
                    if int(payload.get("sequence", -1)) > state.after:
                        state.after = int(payload["sequence"])
                        state.done = state.done or name in _TERMINAL
                        yield name, payload
            if page.next_cursor is None:
                return

    async def _keep_following(self, lease_key: str, state: _Follow, new: int) -> bool:
        """Follow while the run is owned, plus a short grace for its final frames."""

        if asyncio.get_running_loop().time() >= state.deadline:
            return False
        if new or await self._records.get_record(RUN_KIND, lease_key) is not None:
            state.idle = 0
            return True
        # The run lease is released when the agent finishes, slightly before
        # the transport writes its final frame; wait a few polls for it.
        state.idle += 1
        return state.idle < 3

    def _prefix(self, user_id: str, session_id: str, response_id: str) -> str:
        """All of one response's batches share the run's digest as a prefix."""

        return run_key_for(self._application_id, user_id, session_id, response_id) + "/"


class FrameRecorder:
    """Buffer deltas, write everything else immediately, flush on close."""

    def __init__(self, log: ResponseEventLog, prefix: str) -> None:
        """Start with an empty batch."""

        self._log = log
        self._prefix = prefix
        self._pending: list[tuple[str, dict[str, Any]]] = []
        self._opened = 0.0

    async def record(self, name: str, payload: Mapping[str, Any]) -> None:
        """Add one frame; non-delta frames and full batches are written at once."""

        if not self._pending:
            self._opened = time.monotonic()
        self._pending.append((name, json.loads(json.dumps(payload, ensure_ascii=False))))
        if name not in _DELTAS or self._batch_due():
            await self.flush()

    async def flush(self) -> None:
        """Write the current batch, if any."""

        frames, self._pending = self._pending, []
        if frames:
            await self._log.write(self._prefix, frames)

    def _batch_due(self) -> bool:
        """Deltas are written once a batch is large or old enough."""

        if len(self._pending) >= self._log._batch_size:
            return True
        return time.monotonic() - self._opened >= self._log._flush_seconds


class KeptStream:
    """Give a durable run its own task, so losing the client only loses a reader.

    HTTP cannot tell a lost connection from a closed one. The run goes on either way, and
    ``cancel`` is how an app stops it.
    """

    def __init__(self) -> None:
        """Start without a task; the first read starts the run."""

        self.cancelled = False
        self._task: asyncio.Task[None] | None = None

    async def read(self, source: AsyncIterator[str]) -> AsyncIterator[str]:
        """Start the run and pass its chunks on for as long as somebody listens."""

        # The response is recorded anyway, so a slow reader need not slow the agent down.
        chunks: asyncio.Queue[str | None] = asyncio.Queue()
        listening = True

        async def work() -> None:
            """Keep going after the reader has left."""

            try:
                async for chunk in source:
                    if listening:
                        chunks.put_nowait(chunk)
            finally:
                chunks.put_nowait(None)

        task = self._task = asyncio.create_task(work())
        task.add_done_callback(_report_unheard_error)
        try:
            while (chunk := await chunks.get()) is not None:
                yield chunk
            # Raise what the reader would have seen without the extra task.
            await task
        finally:
            listening = False

    @property
    def running(self) -> bool:
        """Tell whether the run has started and not ended yet."""

        return self._task is not None and not self._task.done()

    async def cancel(self) -> None:
        """Stop the run for the user and wait until it has stopped."""

        self.cancelled = True
        await self.stop()

    async def stop(self) -> None:
        """Stop working on the run in this process, whatever happens to it next."""

        if self._task is not None:
            self._task.cancel()
            await asyncio.wait({self._task})


def _report_unheard_error(task: asyncio.Task[None]) -> None:
    """Read the error of a run whose client has left, so asyncio does not log its details."""

    if not task.cancelled() and (error := task.exception()) is not None:
        _AUDIT.warning("response.stream", outcome="failed", error_type=type(error).__name__)


class _Follow:
    """Replay position: last sequence sent, list cursor, idle polls, deadline."""

    def __init__(self, after: int, deadline: float) -> None:
        """Start after the client's last sequence."""

        self.after = after
        self.cursor: str | None = None
        self.idle = 0
        self.deadline = deadline
        self.done = False


async def recorded_stream(
    open_stream: Callable[[Callable[[str, Mapping[str, Any]], str]], AsyncIterator[str]],
    recorder: FrameRecorder,
    encode: Callable[[str, Mapping[str, Any]], str],
    kept: KeptStream | None = None,
) -> AsyncIterator[str]:
    """Save each frame before the client receives it.

    The transport encodes frames synchronously, so frames are captured by the
    encoder and written by this generator before it passes the chunk on.
    """

    captured: list[tuple[str, Mapping[str, Any]]] = []
    last: Mapping[str, Any] = {}

    def capture(name: str, payload: Mapping[str, Any]) -> str:
        """Remember the frame and its position, then encode it for the client."""

        nonlocal last
        captured.append((name, payload))
        last = payload
        return encode(name, payload)

    try:
        async for chunk in open_stream(capture):
            for name, payload in captured:
                await recorder.record(name, payload)
            captured.clear()
            yield chunk
    except asyncio.CancelledError:
        if kept is None or not kept.cancelled or not last:
            raise
        # The user stopped this run, so everybody who follows it gets a proper last event.
        payload = cancelled_payload(
            str(last["responseId"]), str(last["sessionId"]), sequence=int(last["sequence"]) + 1
        )
        await recorder.record("response.completed", payload)
        yield encode("response.completed", payload)
    finally:
        await recorder.flush()


def cancelled_payload(response_id: str, session_id: str, *, sequence: int) -> dict[str, Any]:
    """Build the last event of a response that its user stopped."""

    return {
        "type": "response.completed", "sequence": sequence, "responseId": response_id,
        "sessionId": session_id, "status": "cancelled", "outputText": "", "output": [], "metadata": {},
    }


def response_events_for(application: Any) -> ResponseEventLog | None:
    """Reconnecting needs a tier 2 durability store to list and follow frames."""

    registry = getattr(application, "storage_registry", None)
    store = getattr(registry, "durability", None)
    if getattr(application, "checkpointer", None) is None or store is None or durability_tier(store) < 2:
        return None
    return ResponseEventLog(DurableRecords(store, codec=registry.durability_codec), application.name,
                            retention_seconds=getattr(application, "retention_seconds", 604800))


__all__ = [
    "EVENT_KIND", "FrameRecorder", "KeptStream", "ResponseEventLog", "cancelled_payload",
    "recorded_stream", "response_events_for",
]

"""Bound each evaluation destination's queue, client, retries and shutdown independently."""

from __future__ import annotations

import asyncio
from contextvars import Context
from importlib import import_module
from queue import Queue
from threading import Lock, Thread
import time
from typing import TYPE_CHECKING

from ._eval_export_api import EvaluationExporter, ExportEvent, TransientExportError
from .logging import get_logger

if TYPE_CHECKING:
    from ._eval_runner_config import ExporterSpec

_AUDIT = get_logger("eval.export.audit")
_CAPACITY = 256
_TIMEOUT = 1.0
_GRACE = 4.0


class _Destination:
    """Isolate even blocking factory imports and SDK calls from the serving loop."""

    def __init__(self, spec: ExporterSpec) -> None:
        """Reserve one queue slot for shutdown so saturation cannot block close."""
        self.spec = spec
        self.queue: Queue[ExportEvent | None] = Queue(_CAPACITY + 1)
        self.worker: Thread | None = None
        self.deadline = float("inf")
        self.lock = Lock()
        self.ready = asyncio.Event()
        self.loop: asyncio.AbstractEventLoop | None = None

    def _audit(self, operation: str, outcome: str) -> None:
        """Expose only a configured destination name and fixed status codes."""
        log = _AUDIT.info if outcome == "committed" else _AUDIT.warning
        log("eval.export", operation=operation, trigger="eval", outcome=outcome,
            destination=self.spec.name)

    def submit(self, event: ExportEvent) -> None:
        """Start lazily on the first eligible event and never wait for network I/O."""
        try:
            with self.lock:
                if self.worker is None and self.deadline == float("inf"):
                    # Do not inherit the invocation's identity or framework context.
                    self.worker = Thread(target=Context().run, args=(self._run,), daemon=True)
                    self.worker.start()
                if self.deadline == float("inf") and self.queue.qsize() < _CAPACITY and self._offer(event):
                    return
        except Exception:
            pass
        self._audit("enqueue", "dropped")

    def _offer(self, event: ExportEvent | None) -> bool:
        """Wake a waiting consumer without blocking the exporter's async SDK timers."""
        if self.worker is None or not self.worker.is_alive():
            return False
        self.queue.put_nowait(event)
        if self.loop is not None:
            self.loop.call_soon_threadsafe(self.ready.set, context=Context())
        return True

    def stop(self, deadline: float) -> None:
        """Seal the queue once and wake an idle client, even during startup."""
        with self.lock:
            if self.deadline == float("inf"):
                self.deadline = deadline
                try:
                    self._offer(None)
                except RuntimeError:
                    # The loop closed between checking the worker and signalling it.
                    self._audit("drain", "failed")

    def _run(self) -> None:
        """Create and release the exporter on one dedicated event loop."""
        try:
            module, name = self.spec.entrypoint.split(":")
            factory = getattr(import_module(module), name)
            asyncio.run(self._consume(factory))
        except (Exception, asyncio.CancelledError):
            self._audit("worker", "failed")

    async def _consume(self, factory: object) -> None:
        """Drain in order, giving even a partially started client a chance to close."""
        assert callable(factory)
        client: EvaluationExporter = factory(self.spec.options)
        self.loop = asyncio.get_running_loop()
        try:
            await asyncio.wait_for(client.start(), _TIMEOUT)
            while time.monotonic() < self.deadline:
                self.ready.clear()
                if self.queue.empty():
                    await self.ready.wait()
                    continue
                event = self.queue.get_nowait()
                if event is None:
                    return
                await self._deliver(client, event)
            if not self.queue.empty():
                self._audit("drain", "dropped")
        finally:
            await asyncio.wait_for(client.close(), _TIMEOUT)

    async def _deliver(self, client: EvaluationExporter, event: ExportEvent) -> None:
        """Retry only when the destination signals a transient failure or times out."""
        for attempt in range(3):
            try:
                await asyncio.wait_for(client.export(event), _TIMEOUT)
            except (TransientExportError, TimeoutError):
                if attempt < 2:
                    await asyncio.sleep(0.05 * (2 ** attempt))
            except Exception:
                break
            else:
                self._audit("export", "committed")
                return
        self._audit("export", "failed")


class ExportDispatcher:
    """Offer each frozen event to independently buffered destinations."""

    def __init__(self, specs: tuple[ExporterSpec, ...]) -> None:
        self.destinations = tuple(_Destination(spec) for spec in specs)

    def submit(self, event: ExportEvent) -> None:
        """A failing destination cannot interrupt delivery to its peers."""
        for destination in self.destinations:
            destination.submit(event)

    def close(self) -> None:
        """Use one grace period shared by all destinations regardless of their count."""
        deadline = time.monotonic() + _GRACE
        for destination in self.destinations:
            destination.stop(deadline)
        for destination in self.destinations:
            worker = destination.worker
            if worker and worker.is_alive():
                worker.join(max(0, deadline - time.monotonic()))
                if worker.is_alive():
                    destination._audit("flush", "timeout")

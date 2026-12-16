"""Supervise a private evaluation subprocess and a bounded, nonblocking serving handoff."""

from __future__ import annotations

import asyncio
from collections.abc import Callable, Mapping, Sequence
from contextlib import AsyncExitStack, suppress
from contextvars import Context
import inspect
import json
import os
from pathlib import Path
from queue import Empty, SimpleQueue
import subprocess
import sys
from threading import Event, Thread
from typing import IO, Any, BinaryIO

from pydantic import TypeAdapter

from ._eval_components import _selection, evaluation_scope
from ._eval_handoff import Frame
from ._eval_policy import Policy
from ._eval_worker import WorkerGroup, registration
from ._library import authored_library
from .logging import get_logger
from ._runtime_events import Subscription

_AUDIT = get_logger("eval.online.audit")
_FRAME_LIMIT = 2**20
_PROTOCOL = "harnest.observation.v2"


def _manifest(callbacks: Sequence[Policy]) -> bytes:
    """Describe trusted source locations only. Never serialize agent objects."""
    policies = []
    stores: dict[str, tuple[str, str]] = {}
    for callback in callbacks:
        config = registration(callback)
        if config.source is None:
            raise ValueError("online evaluation requires lifecycle discovery")
        policies.append(
            (str(config.source), callback.__name__, config.name, config.version)
        )
        for name, factory in (
            (config.store, config.store_factory),
            (config.registry, config.registry_factory),
        ):
            if name and factory:
                stores[name] = (
                    str(Path(inspect.getfile(factory)).resolve()),
                    factory.__name__,
                )
    project = registration(callbacks[0]).project
    if project is None:
        raise ValueError("missing evaluation project")
    manifest = {
        "protocol": _PROTOCOL,
        "project": str(project),
        "policies": policies,
        "stores": stores,
    }
    return json.dumps(manifest).encode() + b"\n"


class ProcessDispatcher:
    """Only the sender thread may start a child, serialize a turn or wait for IPC."""

    def __init__(self, callbacks: Sequence[Policy]) -> None:
        """Freeze source identity and CLI selections before leaving app context."""
        self.manifest = _manifest(callbacks)
        self.selection = _selection().model_dump_json()
        capacity = max(
            registration(callback).options.queue_size for callback in callbacks
        )
        # Reserve a free slot atomically. Unlike Queue.put_nowait this does not
        # wait on a condition mutex held by the consumer during a context switch.
        self.queue: SimpleQueue[Frame | subprocess.Popen[bytes] | None] = SimpleQueue()
        self.slots: SimpleQueue[None] = SimpleQueue()
        for _ in range(min(256, capacity)):
            self.slots.put(None)
        self.stopping = Event()
        self.child: subprocess.Popen[bytes] | None = None
        self.thread = Thread(
            target=Context().run, args=(self._run,), daemon=True, name="harnest-evals"
        )
        self.lost = 0
        self._counters: dict[str, dict[str, int]] = {}

    def counters(self) -> dict[str, dict[str, int]]:
        """Snapshots are replaced atomically and only read by authorized reviewers."""
        return self._counters

    @property
    def dropped(self) -> int:
        """Include failures at both the serving and worker queue boundaries."""
        return self.lost + sum(row["dropped"] for row in self._counters.values())

    def start(self) -> None:
        """Start during server lifespan, never synchronously in an invocation."""
        self.thread.start()

    def offer(self, frame: Frame) -> None:
        """Drop excess work instead of waiting on the child or its storage."""
        if self.stopping.is_set():
            self.lost += 1
            return
        try:
            self.slots.get_nowait()
        except Empty:
            self.lost += 1
            return
        self.queue.put(frame)

    def _run(self) -> None:
        """Restart a failed generation with bounded backoff while the host is live."""
        codec = TypeAdapter(Frame)
        while True:
            try:
                self._session(codec)
            except Exception:
                _AUDIT.warning(
                    "eval.worker.failed",
                    operation="dispatch",
                    trigger="runtime",
                    outcome="failed",
                )
            if self.stopping.wait(0.5):
                return

    def _session(self, codec: TypeAdapter[Frame]) -> None:
        """Use private JSON frames so authored hooks cannot inject executable IPC objects."""
        env = dict(os.environ, HARNEST_EVAL_SELECTION=self.selection)
        child = subprocess.Popen(
            [sys.executable, "-m", "harnest._eval_process"],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            env=env,
        )
        self.child = child
        assert child.stdout is not None
        monitor = Thread(
            target=self._monitor, args=(child, child.stdout), daemon=True, name="eval-counts"
        )
        monitor.start()
        try:
            assert child.stdin is not None
            child.stdin.write(self.manifest)
            child.stdin.flush()
            # Queue order preserves admitted frames before the shutdown sentinel.
            while True:
                frame = self.queue.get()
                if frame is None or frame is child:
                    break
                if not isinstance(frame, Frame):
                    # EOF from a failed generation can arrive after its replacement starts.
                    continue
                try:
                    self._write(child.stdin, codec, frame)
                finally:
                    self.slots.put(None)
        finally:
            try:
                if child.stdin:
                    child.stdin.close()
            finally:
                child.wait()
                monitor.join(timeout=1)

    def _monitor(self, child: subprocess.Popen[bytes], channel: BinaryIO) -> None:
        """Wake the blocked sender on pipe EOF without polling the process table."""
        try:
            self._read_counts(channel)
        finally:
            self.queue.put(child)

    def _read_counts(self, channel: BinaryIO) -> None:
        """Accumulate worker generations without blocking requests on counter reads."""
        baseline = self._counters
        with channel:
            for line in channel:
                rows = json.loads(line)
                self._counters = {
                    name: {
                        key: baseline.get(name, {}).get(key, 0) + value
                        for key, value in row.items()
                    }
                    for name, row in rows.items()
                }

    def _write(
        self,
        channel: IO[bytes],
        codec: TypeAdapter[Frame],
        frame: Frame,
    ) -> None:
        """Bound encoded bytes and count failed handoffs without logging payloads."""
        try:
            data = codec.dump_json(frame)
            if len(data) > _FRAME_LIMIT:
                self.lost += 1
                return
            channel.write(data + b"\n")
            channel.flush()
        except Exception:
            self.lost += 1
            raise

    async def close(self) -> None:
        """Close stdin to drain pending work, terminating a wedged child on timeout."""
        self.stopping.set()
        self.queue.put(None)
        if self.thread.is_alive():
            await asyncio.to_thread(self.thread.join, 7)
        if self.thread.is_alive() and self.child:
            self.child.kill()
            await asyncio.to_thread(self.thread.join, 1)


def _load(manifest: Mapping[str, Any]) -> tuple[list[Policy], dict[str, Any]]:
    """Resolve only the registered callbacks and their named storage factories."""
    from .extension_loader import _load_module

    modules: dict[str, Any] = {}

    def lookup(path: str, name: str) -> Any:
        """Import a shared lifecycle module only once per generation."""
        if path not in modules:
            modules[path] = _load_module(Path(path))
        return getattr(modules[path], name)

    callbacks = []
    for path, symbol, name, version in manifest["policies"]:
        callback = lookup(path, symbol)
        config = registration(callback)
        if (config.name, config.version) != (name, version):
            raise ValueError("online evaluation registration changed")
        callbacks.append(callback)
    instances: dict[Callable[..., Any], Any] = {}
    stores = {}
    for key, source in manifest["stores"].items():
        factory = lookup(*source)
        if factory not in instances:
            instances[factory] = factory()
        stores[key] = instances[factory]
    return callbacks, stores


async def _receive(group: WorkerGroup) -> None:
    """Read bounded observations until the owner closes its private pipe."""
    codec = TypeAdapter(Frame)
    while line := await asyncio.to_thread(sys.stdin.buffer.readline, _FRAME_LIMIT + 2):
        group.offer(codec.validate_json(line))


async def _report(group: WorkerGroup, channel: BinaryIO) -> None:
    """Batch active counter updates without inspecting idle workers."""
    last = {}
    with Subscription(group.activity, ("eval", "counters")) as changes:
        while True:
            current = group.counters()
            if current != last:
                channel.write(json.dumps(current).encode() + b"\n")
                channel.flush()
                last = current
            await changes.wait(None)
            # Limit IPC volume during sustained traffic, including rejected turns.
            await asyncio.sleep(0.2)


async def _serve(group: WorkerGroup, channel: BinaryIO | None) -> None:
    """Keep reporting through shutdown and publish final counts after the drain."""
    reporter = asyncio.create_task(_report(group, channel)) if channel else None
    try:
        await _receive(group)
    finally:
        await group.close()
        if reporter and channel:
            reporter.cancel()
            with suppress(asyncio.CancelledError):
                await reporter
            channel.write(json.dumps(group.counters()).encode() + b"\n")
            channel.flush()


async def _main(channel: BinaryIO | None = None) -> None:
    """Load the project's library and component selection without booting an agent."""
    manifest = json.loads(sys.stdin.buffer.readline())
    if manifest["protocol"] != _PROTOCOL:
        raise ValueError("incompatible observation protocol")
    root = Path(manifest["project"])
    with evaluation_scope(root, "online"), authored_library(root):
        callbacks, stores = _load(manifest)
        async with AsyncExitStack() as resources:
            for store in {id(item): item for item in stores.values()}.values():
                await store.start()
                resources.push_async_callback(store.close)
            group = WorkerGroup(callbacks, stores)
            await _serve(group, channel)


if __name__ == "__main__":
    try:
        # Reserve the original pipe for counters before importing authored code.
        with os.fdopen(os.dup(sys.stdout.fileno()), "wb") as channel:
            os.dup2(sys.stderr.fileno(), sys.stdout.fileno())
            asyncio.run(_main(channel))
    except Exception:
        # Authored module and connector exceptions may contain owner data.
        _AUDIT.warning(
            "eval.worker.failed",
            operation="worker",
            trigger="runtime",
            outcome="failed",
        )
        sys.exit(1)

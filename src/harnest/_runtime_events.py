"""Broadcast process-local wake-ups for committed work without transporting its contents."""

from __future__ import annotations

import asyncio
from bisect import bisect_left, bisect_right
from contextvars import Context
from threading import Lock
import time
from typing import Self


# A second process, a restart or a missed notification can leave ready work in storage.
RECHECK_SECONDS = 1.0
EXPIRY_TOPIC = ("durability", "expiry")
_MAX_DEADLINES = 512
Topic = tuple[str, str]
_lock = Lock()
_listeners: dict[tuple[int, Topic], set[Subscription]] = {}


def publish(source: object, topic: Topic, *, due_at: float | None = None) -> None:
    """Notify every interested worker after commit, without running subscriber code."""
    with _lock:
        for listener in _listeners.get((id(source), topic), ()):
            listener._notify(due_at)


class Subscription:
    """Coalesce bursts for one consumer, including writes racing its previous scan."""

    def __init__(self, source: object, *topics: Topic) -> None:
        """Subscribe before the initial scan and retain the source to prevent ID reuse."""
        self._source = source
        self._topics = frozenset(topics)
        self._loop = asyncio.get_running_loop()
        self._changed = asyncio.Event()
        self._waiting = False
        self._pending = False
        self._deadlines: list[float] = []
        with _lock:
            for topic in self._topics:
                _listeners.setdefault((id(source), topic), set()).add(self)

    def __enter__(self) -> Self:
        return self

    def __exit__(self, *exc: object) -> None:
        self.close()

    def close(self) -> None:
        """Remove this consumer without disturbing other workers sharing the store."""
        with _lock:
            for topic in self._topics:
                key = (id(self._source), topic)
                if listeners := _listeners.get(key):
                    listeners.discard(self)
                    if not listeners:
                        del _listeners[key]

    def wake(self) -> None:
        """Interrupt only this worker for local control changes such as shutdown."""
        with _lock:
            self._notify(None)

    def _notify(self, due_at: float | None) -> None:
        """Under the registry lock, interrupt sleep only for work or an earlier deadline."""
        if due_at is None or due_at <= time.time():
            self._pending = True
        else:
            index = bisect_left(self._deadlines, due_at)
            if index < len(self._deadlines) and self._deadlines[index] == due_at:
                return
            # Retain only the nearest hints. Storage remains authoritative on overflow.
            self._deadlines.insert(index, due_at)
            del self._deadlines[_MAX_DEADLINES:]
            if index:
                return
        if self._waiting:
            self._waiting = False
            try:
                # Publishers can be on another loop and carry private caller ContextVars.
                self._loop.call_soon_threadsafe(self._changed.set, context=Context())
            except RuntimeError:
                # A closing loop cannot turn a committed write into a provider failure.
                pass

    def _arm(self, limit: float | None) -> float | None:
        """Consume ready hints or arm a sleep while publishers are excluded."""
        now = time.time()
        due = bisect_right(self._deadlines, now)
        if self._pending or due:
            self._pending = False
            del self._deadlines[:due]
            return 0
        remaining = None if limit is None else limit - self._loop.time()
        if self._deadlines:
            delay = self._deadlines[0] - now
            remaining = delay if remaining is None else min(remaining, delay)
        self._waiting = remaining is None or remaining > 0
        return remaining

    async def wait(self, timeout: float | None = RECHECK_SECONDS) -> None:
        """Wait for work or a bounded rescan, retaining later deadlines across wakes."""
        limit = None if timeout is None else self._loop.time() + timeout
        while True:
            self._changed.clear()
            with _lock:
                remaining = self._arm(limit)
                if not self._waiting:
                    return
            try:
                async with asyncio.timeout(remaining):
                    await self._changed.wait()
            except TimeoutError:
                # Recheck the wall clock before consuming a scheduled hint.
                pass
            finally:
                with _lock:
                    self._waiting = False

"""Bounded, owner-scoped response receipts shared by neutral transports."""

from __future__ import annotations

from collections import OrderedDict
from copy import deepcopy
from dataclasses import dataclass
from threading import Lock
import time
from typing import TYPE_CHECKING, Any, Callable, Mapping

if TYPE_CHECKING:
    from ._eval_online_runtime import OnlineRuntime
    from .feedback_types import FeedbackKey
    from .feedback_runtime import FeedbackRuntime


_TERMINAL_STATUSES = frozenset({"cancelled", "completed", "denied", "failed"})


class ResponseStatusCapacityError(RuntimeError):
    """Raised before execution when no response receipt can be retained."""


@dataclass(slots=True)
class _ResponseReceipt:
    """One transport-neutral response snapshot and its complete owner scope."""

    user_id: str
    session_id: str
    payload: dict[str, Any]
    updated_at: float
    feedback_key: FeedbackKey | None = None

    @property
    def terminal(self) -> bool:
        return self.payload.get("status") in _TERMINAL_STATUSES


class InMemoryResponseStatusStore:
    """Retain bounded response receipts for retry and same-process recovery."""

    def __init__(
        self,
        *,
        feedback: FeedbackRuntime | None = None,
        online: OnlineRuntime | None = None,
        max_responses: int = 1024,
        tombstone_seconds: float = 300,
        clock: Callable[[], float] = time.monotonic,
    ) -> None:
        """Configure bounded retention without storing request or credential data."""

        if max_responses < 1:
            raise ValueError("response max_responses must be at least one")
        if tombstone_seconds < 0:
            raise ValueError("response tombstone_seconds cannot be negative")
        self._feedback = feedback
        self._online = online
        self._max_responses = max_responses
        self._tombstone_seconds = tombstone_seconds
        self._clock = clock
        self._items: OrderedDict[str, _ResponseReceipt] = OrderedDict()
        self._lock = Lock()

    def begin(
        self,
        *,
        response_id: str,
        user_id: str,
        session_id: str,
        metadata: Mapping[str, Any],
        request_id: str | None = None,
        transport: str | None = None,
    ) -> dict[str, Any]:
        """Reserve polling ownership and keep selection context out of the wire payload."""

        payload: dict[str, Any] = {
            "id": response_id,
            "sessionId": session_id,
            "status": "in_progress",
            "outputText": "",
            "output": [],
            "metadata": dict(metadata),
        }
        if request_id is not None:
            payload["requestId"] = request_id
        return self.record(
            initial=True,
            transport=transport,
            response_id=response_id,
            user_id=user_id,
            session_id=session_id,
            payload=payload,
        )

    async def publish(
        self, *, response_id: str, user_id: str, session_id: str, payload: Mapping[str, Any],
        require_existing: bool = False,
    ) -> dict[str, Any]:
        """Let background followers update only a receipt that still belongs to the run."""
        with self._lock:
            current = self._items.get(response_id)
            key = current.feedback_key if current and not current.terminal else None
        result = self.record(
            response_id=response_id, user_id=user_id, session_id=session_id, payload=payload,
            require_existing=require_existing,
        )
        if self._feedback and key and result["status"] == "completed":
            await self._feedback.complete(key)
        return result

    def _admit(self, current: _ResponseReceipt, identity: str, transport: str | None) -> None:
        """Bind feedback and evaluation to the initiating request across continuations."""
        if self._feedback:
            current.feedback_key = self._feedback.key(identity, current.user_id, current.session_id)
        if self._online:
            self._online.begin(
                identity, user_id=current.user_id, session_id=current.session_id,
                metadata=current.payload["metadata"], transport=transport,
            )

    def record(
        self,
        *,
        response_id: str,
        user_id: str,
        session_id: str,
        payload: Mapping[str, Any],
        initial: bool = False,
        require_existing: bool = False,
        transport: str | None = None,
    ) -> dict[str, Any]:
        """Publish one detached snapshot without weakening its original ownership."""

        normalized = _status_payload(payload, response_id, session_id)
        now = self._clock()
        finished = False
        with self._lock:
            self._prune_locked(now)
            current = self._items.get(response_id)
            if current is not None and (
                current.user_id != user_id or current.session_id != session_id
            ):
                raise KeyError("response not found")
            if current is None:
                # A remote deletion can revoke the receipt while cancellation is
                # still travelling through the framework's notification queue.
                if require_existing:
                    raise KeyError("response not found")
                self._make_room_locked()
                current = _ResponseReceipt(user_id, session_id, normalized, now)
                if initial:
                    self._admit(current, response_id, transport)
                self._items[response_id] = current
            else:
                current.payload = normalized
                current.updated_at = now
                # Only an admitted turn can consume its terminal transition. Polling
                # and approval resubmission cannot schedule duplicate scoring.
                finished = current.terminal
            self._items.move_to_end(response_id)
        # Never hold the receipt lock across the evaluation handoff.
        if finished and self._online:
            self._online.finish(response_id, normalized)
        return deepcopy(normalized)

    def get(
        self, *, response_id: str, user_id: str, session_id: str
    ) -> dict[str, Any]:
        """Read one exact owner-scoped snapshot without revealing mismatches."""

        with self._lock:
            self._prune_locked(self._clock())
            current = self._items.get(response_id)
            if current is None or (
                current.user_id != user_id or current.session_id != session_id
            ):
                raise KeyError("response not found")
            self._items.move_to_end(response_id)
            return deepcopy(current.payload)

    def discard_session(self, *, user_id: str, session_id: str) -> None:
        """Release all local receipts after their owning session is deleted."""
        with self._lock:
            # Parked receipts never expire. Leaving them here both consumes
            # capacity and exposes stale actions if the session ID is reused.
            owned = [
                identity for identity, receipt in self._items.items()
                if receipt.user_id == user_id and receipt.session_id == session_id
            ]
            for identity in owned:
                del self._items[identity]
                if self._online:
                    self._online.discard(identity)

    def _make_room_locked(self) -> None:
        """Evict an oldest terminal receipt but never hide active work."""

        if len(self._items) < self._max_responses:
            return
        for response_id, receipt in self._items.items():
            if receipt.terminal:
                self._items.pop(response_id)
                return
        raise ResponseStatusCapacityError("response status capacity is exhausted")

    def _prune_locked(self, now: float) -> None:
        """Expire only terminal receipts so unresolved actions remain recoverable."""

        expired = tuple(
            response_id
            for response_id, receipt in self._items.items()
            if receipt.terminal
            and now - receipt.updated_at >= self._tombstone_seconds
        )
        for response_id in expired:
            self._items.pop(response_id, None)


def _status_payload(
    payload: Mapping[str, Any], response_id: str, session_id: str
) -> dict[str, Any]:
    """Normalize JSON, SSE, and WebSocket payloads onto the polling envelope."""

    normalized = deepcopy(dict(payload))
    normalized.pop("type", None)
    normalized.pop("sequence", None)
    normalized.pop("responseId", None)
    normalized["id"] = response_id
    normalized["sessionId"] = session_id
    if not isinstance(normalized.get("status"), str):
        raise ValueError("response status payload requires status")
    return normalized


__all__ = [
    "InMemoryResponseStatusStore",
    "ResponseStatusCapacityError",
]

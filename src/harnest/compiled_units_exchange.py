"""One protocol call: send a request, answer calls back into Harnest, return the outcome.

A unit may write ``call`` messages before its final ``done``, ``suspend``, or
``failed`` response. Each is answered by a host handler running in the calling
coroutine's context, so approvals, identity, and sandbox grants resolve
against the invocation that made the call. Ordinary errors go back to the unit
as error replies; framework control flow (a durable interrupt) and cancellation
abort the whole call instead.

While any call back is outstanding the unit is waiting on Harnest, often on a
human, so that time does not count against the unit's timeout, and a serve
slot is lent to other calls until the unit is running again.
"""

from __future__ import annotations

import asyncio
import json
from collections.abc import Awaitable, Callable, Mapping
from typing import Any, Protocol

from .compiled_units_errors import CompiledUnitError, CompiledUnitTimeout


HostHandler = Callable[[Mapping[str, Any]], Awaitable[Any]]
Receive = Callable[[], Awaitable[dict[str, Any]]]
Send = Callable[[dict[str, Any]], Awaitable[None]]
_VERSION = 1


class Slot(Protocol):
    """A concurrency slot a waiting call can lend out and take back."""

    def release(self) -> None: ...

    async def acquire(self) -> None: ...


class HostCallFailed(Exception):
    """A call back into Harnest failed in a way the unit should see and may handle."""

    def __init__(self, message: str, kind: str = "error") -> None:
        super().__init__(message)
        self.kind = kind


async def converse(
    request: Mapping[str, Any],
    receive: Receive,
    send: Send,
    host: HostHandler | None,
    timeout: float,
    slot: Slot | None = None,
) -> dict[str, Any]:
    """Answer the unit's calls until it sends its final response."""

    loop = asyncio.get_running_loop()
    budget = timeout
    abort: asyncio.Future[None] = loop.create_future()
    answering: set[asyncio.Task[None]] = set()
    settled = asyncio.Event()
    try:
        while True:
            waiting_on_harnest = bool(answering)
            started = loop.time()
            message = await _next(receive, abort, settled, None if waiting_on_harnest else budget, request, timeout)
            if not waiting_on_harnest:
                budget -= loop.time() - started
            if message is None:
                await _running_again(answering, settled, slot)
                continue
            call = message.get("call")
            if call is None:
                return message
            if not answering and slot is not None:
                slot.release()
            task = asyncio.create_task(_answer(request["id"], call, host, send, abort))
            answering.add(task)
            task.add_done_callback(lambda done: _finished(answering, done, settled))
    finally:
        for task in answering:
            task.cancel()


async def _running_again(answering: set[asyncio.Task[None]], settled: asyncio.Event, slot: Slot | None) -> None:
    """Every call back finished: the unit is running, so take a slot back."""

    settled.clear()
    if not answering and slot is not None:
        await slot.acquire()


def _finished(answering: set[asyncio.Task[None]], task: asyncio.Task[None], settled: asyncio.Event) -> None:
    answering.discard(task)
    if not answering:
        settled.set()


async def _next(
    receive: Receive,
    abort: asyncio.Future[None],
    settled: asyncio.Event,
    remaining: float | None,
    request: Mapping[str, Any],
    timeout: float,
) -> dict[str, Any] | None:
    """Wait for the unit's next message, an aborting host call, the last call
    back finishing (None), or the deadline. ``remaining`` None means no limit."""

    if remaining is not None and remaining <= 0:
        raise _timeout(request, timeout)
    receiving = asyncio.ensure_future(receive())
    settling = asyncio.ensure_future(settled.wait())
    try:
        done, _ = await asyncio.wait(
            {receiving, abort, settling}, timeout=remaining, return_when=asyncio.FIRST_COMPLETED
        )
    finally:
        settling.cancel()
    if receiving in done:
        return receiving.result()
    receiving.cancel()
    if abort in done:
        abort.result()
    if settling in done:
        return None
    raise _timeout(request, timeout)


def _timeout(request: Mapping[str, Any], timeout: float) -> CompiledUnitTimeout:
    return CompiledUnitTimeout(f"compiled unit {request.get('unit')!r} timed out after {timeout:g}s")


async def _answer(
    request_id: str,
    call: Mapping[str, Any],
    host: HostHandler | None,
    send: Send,
    abort: asyncio.Future[None],
) -> None:
    """Run one host call and send its reply; control flow aborts the call."""

    seq = call.get("seq")
    try:
        if host is None:
            raise HostCallFailed("calls back into Harnest are not available here", "unavailable")
        reply: dict[str, Any] = {"seq": seq, "ok": await host(call)}
        json.dumps(reply)
    except asyncio.CancelledError:
        raise
    except BaseException as exc:  # noqa: BLE001 - every outcome must reach the unit or abort
        if _aborts(exc):
            await _send_quietly(send, request_id, {"seq": seq, "error": {"message": "call abandoned", "kind": "cancelled"}})
            if not abort.done():
                abort.set_exception(exc)
            return
        reply = {"seq": seq, "error": {"message": str(exc) or type(exc).__name__, "kind": _kind(exc)}}
    await _send_quietly(send, request_id, reply)


def _aborts(error: BaseException) -> bool:
    """Approval pauses and other non-Exception signals stop the outer call."""

    if not isinstance(error, Exception):
        return True
    from .durable import is_framework_suspension

    return is_framework_suspension(error)


def _kind(error: BaseException) -> str:
    if isinstance(error, HostCallFailed):
        return error.kind
    from .agent.approval import ApprovalDenied, ApprovalExpired

    return "denied" if isinstance(error, (ApprovalDenied, ApprovalExpired)) else "error"


async def _send_quietly(send: Send, request_id: str, reply: dict[str, Any]) -> None:
    """Reply if the unit is still listening; a stopped unit fails its call anyway."""

    try:
        await send({"v": _VERSION, "id": request_id, "reply": reply})
    except (CompiledUnitError, OSError):
        pass


__all__ = ["HostCallFailed", "HostHandler", "converse"]

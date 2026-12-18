"""LoopProtocol v1 NDJSON framing, reverse callback correlation, and async stdio loop."""

from __future__ import annotations

import asyncio
from collections.abc import Awaitable, Callable
from dataclasses import dataclass
import json
import sys
from typing import Any, TextIO


PROTOCOL_VERSION = 1


class SuspendLoop(Exception):
    """Signal that execution paused and must emit a LoopProtocol suspend envelope."""

    def __init__(
        self,
        *,
        reason: str,
        continuation_id: str,
        message: str = "",
        payload: dict[str, Any] | None = None,
        state: dict[str, Any] | None = None,
    ) -> None:
        """Store suspension metadata needed to build a canonical suspend envelope."""
        super().__init__(message or reason)
        self.reason = reason
        self.continuation_id = continuation_id
        self.message = message
        self.payload = payload or {}
        self.state = state or {}


class LoopFailure(Exception):
    """Structured LoopProtocol error mapped directly onto a failed terminal envelope."""

    def __init__(self, code: str, message: str, *, retryable: bool = False) -> None:
        """Record canonical error code, message, and retryability."""
        super().__init__(message)
        self.code = code
        self.message = message
        self.retryable = retryable


@dataclass(slots=True)
class ActiveRun:
    """Tracks one in-flight run or resume task for cancellation and callback routing."""

    req_id: str
    run_id: str
    task: asyncio.Task[None]
    abort_event: asyncio.Event


class HarnessClient:
    """Per-request handle enabling loops and proxy tools to emit events and call Fused capabilities."""

    def __init__(
        self,
        req_id: str,
        emit_fn: Callable[[dict[str, Any]], Awaitable[None]],
        call_fn: Callable[[str, dict[str, Any]], Awaitable[Any]],
    ) -> None:
        """Bind a single turn's event emitter and reverse callback dispatcher."""
        self.req_id = req_id
        self._emit_fn = emit_fn
        self._call_fn = call_fn

    async def emit(self, event: dict[str, Any]) -> None:
        """Emit one canonical LoopProtocol event frame for the active turn."""
        await self._emit_fn(event)

    async def call(self, op: str, **fields: Any) -> Any:
        """Invoke a Fused reverse callback operation and return its output payload."""
        return await self._call_fn(op, fields)

    async def call_tool(
        self, name: str, tool_input: dict[str, Any] | None = None, *, call_id: str = ""
    ) -> Any:
        """Invoke a Fused-owned tool via reverse tool.call."""
        payload: dict[str, Any] = {"name": name, "input": tool_input or {}}
        # Include call_id only when present to keep protocol frames concise.
        if call_id:
            payload["call_id"] = call_id
        return await self._call_fn("tool.call", payload)

    async def request_approval(
        self,
        tool_name: str,
        message: str,
        *,
        call_id: str = "",
        tool_input: dict[str, Any] | None = None,
    ) -> dict[str, Any]:
        """Request human approval from the Fused runtime via approval.request."""
        payload: dict[str, Any] = {"tool_name": tool_name, "message": message}
        # Attach optional call_id and tool input arguments when supplied.
        if call_id:
            payload["call_id"] = call_id
        if tool_input is not None:
            payload["input"] = tool_input
        result = await self._call_fn("approval.request", payload)
        return dict(result) if isinstance(result, dict) else {"approved": bool(result)}

    async def request_client_tool(
        self, name: str, tool_input: dict[str, Any] | None = None, *, call_id: str = ""
    ) -> Any:
        """Request execution of a client-side tool via client_tool.request."""
        payload: dict[str, Any] = {"name": name, "input": tool_input or {}}
        # Include call_id when tracking a specific model tool invocation.
        if call_id:
            payload["call_id"] = call_id
        return await self._call_fn("client_tool.request", payload)

    async def get_state(self, session_id: str = "") -> dict[str, Any]:
        """Read the latest server state via reverse state.get."""
        payload: dict[str, Any] = {"session_id": session_id} if session_id else {}
        result = await self._call_fn("state.get", payload)
        return dict(result) if isinstance(result, dict) else {}

    async def get_journal(self, key: str, session_id: str = "") -> dict[str, Any]:
        """Read a durable journal key via reverse journal.get."""
        payload: dict[str, Any] = {"key": key}
        # Forward explicit session_id when overriding the active run session.
        if session_id:
            payload["session_id"] = session_id
        result = await self._call_fn("journal.get", payload)
        return dict(result) if isinstance(result, dict) else {"found": False, "value": None}

    async def put_journal(self, key: str, value: Any, session_id: str = "") -> dict[str, Any]:
        """Persist a durable journal entry via reverse journal.put."""
        payload: dict[str, Any] = {"key": key, "value": value}
        # Forward explicit session_id when overriding the active run session.
        if session_id:
            payload["session_id"] = session_id
        result = await self._call_fn("journal.put", payload)
        return dict(result) if isinstance(result, dict) else {"stored": True}


class StdioProtocolServer:
    """Multiplexed LoopProtocol v1 NDJSON server supporting concurrent runs, cancels, and callbacks."""

    def __init__(
        self,
        bridge: Any,
        *,
        stdin: TextIO | None = None,
        stdout: TextIO | None = None,
    ) -> None:
        """Initialize transport streams and correlation tables for an external loop bridge."""
        self._bridge = bridge
        self._stdin = stdin or sys.stdin
        self._stdout = stdout or sys.stdout
        self._write_lock = asyncio.Lock()
        self._active_runs: dict[str, ActiveRun] = {}
        self._pending_replies: dict[tuple[str, int], asyncio.Future[dict[str, Any]]] = {}
        self._seq_counter = 0
        self._stop_requested = False

    async def write_frame(self, frame: dict[str, Any]) -> None:
        """Serialize and flush one NDJSON envelope line safely across concurrent tasks."""
        line = json.dumps(frame, separators=(",", ":"), default=str) + "\n"
        async with self._write_lock:
            self._stdout.write(line)
            self._stdout.flush()

    async def call_host(self, req_id: str, op: str, fields: dict[str, Any]) -> Any:
        """Send a reverse call frame and await its seq-correlated reply from Fused."""
        self._seq_counter += 1
        seq = self._seq_counter
        loop = asyncio.get_running_loop()
        future: asyncio.Future[dict[str, Any]] = loop.create_future()
        key = (req_id, seq)
        self._pending_replies[key] = future
        try:
            await self.write_frame({"v": PROTOCOL_VERSION, "id": req_id, "seq": seq, "call": {"op": op, **fields}})
            reply = await future
        finally:
            self._pending_replies.pop(key, None)
        return _unwrap_reply(reply)

    async def serve(self) -> int:
        """Read NDJSON requests until EOF or shutdown, returning the process exit code."""
        loop = asyncio.get_running_loop()
        while not self._stop_requested:
            raw_line = await loop.run_in_executor(None, self._stdin.readline)
            # Stop serving cleanly once stdin reaches EOF.
            if raw_line == "":
                break
            stripped = raw_line.strip()
            # Ignore empty keepalive lines between JSON frames.
            if not stripped:
                continue
            await self._dispatch_line(stripped)
        await self._drain_runs()
        return 0

    async def _dispatch_line(self, line: str) -> None:
        """Decode one inbound NDJSON line and route replies, control ops, or turn requests."""
        try:
            frame = json.loads(line)
        except json.JSONDecodeError as exc:
            await self.write_frame(_failed_frame("", "invalid_json", f"malformed request: {exc}", False))
            return
        # Reject non-object JSON payloads (arrays, numbers, strings, null) before field access.
        if not isinstance(frame, dict):
            await self.write_frame(_failed_frame("", "invalid_json", "request frame must be a JSON object", False))
            return
        # Resolve pending reverse-callback futures before checking op commands.
        if "reply" in frame:
            self._resolve_reply(frame)
            return
        req_id = str(frame.get("id", ""))
        # Reject mismatched protocol versions immediately.
        if frame.get("v") != PROTOCOL_VERSION:
            await self.write_frame(_failed_frame(req_id, "bad_version", f"unsupported version {frame.get('v')}", False))
            return
        await self._handle_op(req_id, frame)

    async def _handle_op(self, req_id: str, frame: dict[str, Any]) -> None:
        """Dispatch control operations synchronously and launch run/resume turns concurrently."""
        op = frame.get("op")
        if op == "initialize":
            await self.write_frame({"v": PROTOCOL_VERSION, "id": req_id, "initialized": self._bridge.describe()})
            return
        if op == "health":
            await self.write_frame({"v": PROTOCOL_VERSION, "id": req_id, "ok": True})
            return
        if op == "shutdown":
            self._stop_requested = True
            await self.write_frame({"v": PROTOCOL_VERSION, "id": req_id, "ok": True})
            return
        if op == "cancel":
            await self._handle_cancel(req_id, str(frame.get("run_id", "")))
            return
        if op in {"run", "resume"}:
            self._start_turn_task(req_id, op, frame)
            return
        await self.write_frame(_failed_frame(req_id, "unsupported_op", f"unknown op {op!r}", False))

    def _resolve_reply(self, frame: dict[str, Any]) -> None:
        """Deliver a reverse-callback reply to the suspended coroutine awaiting (id, seq)."""
        seq = frame.get("seq")
        # Guard against missing, boolean, or non-integer seq values before dictionary lookup.
        if not isinstance(seq, int) or isinstance(seq, bool):
            return
        reply = frame.get("reply")
        # Ignore malformed replies that are not JSON objects.
        if not isinstance(reply, dict):
            return
        key = (str(frame.get("id", "")), seq)
        future = self._pending_replies.get(key)
        # Ignore late replies for calls whose turn already exited.
        if future is not None and not future.done():
            future.set_result(dict(reply))

    async def _handle_cancel(self, req_id: str, run_id: str) -> None:
        """Signal abort and cancel the active task for run_id, then acknowledge immediately."""
        active = self._active_runs.get(run_id)
        # Cancel only when the target run is currently active.
        if active is not None:
            active.abort_event.set()
            active.task.cancel()
        await self.write_frame({"v": PROTOCOL_VERSION, "id": req_id, "ok": True})

    def _start_turn_task(self, req_id: str, op: str, frame: dict[str, Any]) -> None:
        """Spawn a background asyncio task for a run or resume turn."""
        raw_payload = frame.get(op)
        payload = dict(raw_payload) if isinstance(raw_payload, dict) else {}
        run_id = str(payload.get("run_id") or req_id)
        abort_event = asyncio.Event()
        task = asyncio.create_task(self._execute_turn(req_id, op, payload, abort_event))
        active = ActiveRun(req_id=req_id, run_id=run_id, task=task, abort_event=abort_event)
        self._active_runs[run_id] = active

        def _cleanup(_done: asyncio.Task[None]) -> None:
            # Remove only if this exact ActiveRun instance is still registered under run_id.
            if self._active_runs.get(run_id) is active:
                self._active_runs.pop(run_id, None)

        task.add_done_callback(_cleanup)

    async def _execute_turn(
        self, req_id: str, op: str, payload: dict[str, Any], abort_event: asyncio.Event
    ) -> None:
        """Execute one run or resume turn and guarantee exactly one terminal LoopProtocol frame."""
        client = HarnessClient(
            req_id=req_id,
            emit_fn=lambda event: self.write_frame({"v": PROTOCOL_VERSION, "id": req_id, "event": event}),
            call_fn=lambda call_op, fields: self.call_host(req_id, call_op, fields),
        )
        try:
            if op == "run":
                done_payload = await self._bridge.run_turn(payload, client, abort_event)
            else:
                done_payload = await self._bridge.resume_turn(payload, client, abort_event)
            await self.write_frame({"v": PROTOCOL_VERSION, "id": req_id, "done": done_payload})
        except SuspendLoop as susp:
            await self.write_frame({
                "v": PROTOCOL_VERSION,
                "id": req_id,
                "suspend": {
                    "reason": susp.reason,
                    "continuation_id": susp.continuation_id,
                    "message": susp.message,
                    "payload": susp.payload,
                    "state": susp.state,
                },
            })
        except asyncio.CancelledError:
            await self.write_frame(_failed_frame(req_id, "cancelled", "run cancelled", False))
        except LoopFailure as exc:
            await self.write_frame(_failed_frame(req_id, exc.code, exc.message, exc.retryable))
        except Exception as exc:
            await self.write_frame(_failed_frame(req_id, "internal_error", str(exc), False))

    async def _drain_runs(self) -> None:
        """Abort, cancel, and fail pending callback futures for leftover runs on EOF or shutdown."""
        entries = list(self._active_runs.values())
        for entry in entries:
            entry.abort_event.set()
        self._fail_pending_replies()
        tasks = [entry.task for entry in entries if not entry.task.done()]
        # Skip awaiting when no background turns remain open.
        if not tasks:
            return
        for task in tasks:
            task.cancel()
        await asyncio.gather(*tasks, return_exceptions=True)

    def _fail_pending_replies(self) -> None:
        """Fail all unresolved reverse-callback futures so draining runs cannot hang on stdin EOF."""
        for key, future in list(self._pending_replies.items()):
            self._pending_replies.pop(key, None)
            if not future.done():
                future.set_exception(LoopFailure("cancelled", "protocol stream closed", retryable=False))


def _unwrap_reply(reply: dict[str, Any]) -> Any:
    """Extract output from a reverse-callback reply or raise LoopFailure on error."""
    # Raise structured LoopFailure when Fused denied or failed the callback.
    if not reply.get("ok", False):
        err = reply.get("error") or {}
        raise LoopFailure(
            str(err.get("code") or "callback_error"),
            str(err.get("message") or "callback failed"),
            retryable=False,
        )
    return reply.get("output")


def _failed_frame(req_id: str, code: str, message: str, retryable: bool) -> dict[str, Any]:
    """Build a canonical LoopProtocol v1 terminal failed envelope."""
    return {
        "v": PROTOCOL_VERSION,
        "id": req_id,
        "failed": {"code": code, "message": message, "retryable": retryable},
    }

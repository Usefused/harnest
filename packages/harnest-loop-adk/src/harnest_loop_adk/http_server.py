"""Optional HTTP+SSE FastAPI transport adapter for LoopProtocol v1 bridges."""

import asyncio
from collections.abc import AsyncIterator
import json
import time
from typing import Any

from .protocol import PROTOCOL_VERSION, HarnessClient, LoopFailure, SuspendLoop


def create_http_app(bridge: Any) -> Any:
    """Create a FastAPI app exposing LoopProtocol v1 /describe, /run, /resume, and /cancel."""
    from fastapi import FastAPI, Request
    from fastapi.responses import JSONResponse, StreamingResponse

    app = FastAPI(title=f"LoopProtocol ({bridge.describe().get('name', 'loop')})")
    active_runs: dict[str, tuple[asyncio.Task[Any], asyncio.Event]] = {}

    @app.get("/harnest/loop/v1/describe")
    async def describe() -> dict[str, Any]:
        """Return the LoopProtocol v1 initialized metadata payload."""
        return dict(bridge.describe())

    @app.post("/harnest/loop/v1/run")
    async def run_endpoint(request: Request) -> StreamingResponse:
        """Execute a run request and stream LoopProtocol envelopes over SSE."""
        body = await request.json()
        req_id = str(body.get("id") or "run-http")
        payload = dict(body.get("run") or body)
        return StreamingResponse(
            _stream_sse_turn(bridge, req_id, "run", payload, active_runs),
            media_type="text/event-stream",
        )

    @app.post("/harnest/loop/v1/resume")
    async def resume_endpoint(request: Request) -> StreamingResponse:
        """Execute a resume request and stream LoopProtocol envelopes over SSE."""
        body = await request.json()
        req_id = str(body.get("id") or "resume-http")
        payload = dict(body.get("resume") or body)
        return StreamingResponse(
            _stream_sse_turn(bridge, req_id, "resume", payload, active_runs),
            media_type="text/event-stream",
        )

    @app.post("/harnest/loop/v1/cancel")
    async def cancel_endpoint(request: Request) -> JSONResponse:
        """Cancel an active HTTP+SSE run by run_id and return 200 OK."""
        body = await request.json()
        run_id = str(body.get("run_id") or "")
        entry = active_runs.get(run_id)
        # Signal abort and cancel the running asyncio task when active.
        if entry is not None:
            task, abort_event = entry
            abort_event.set()
            task.cancel()
        return JSONResponse({"v": PROTOCOL_VERSION, "id": str(body.get("id") or ""), "ok": True})

    return app


async def _stream_sse_turn(
    bridge: Any,
    req_id: str,
    op: str,
    payload: dict[str, Any],
    active_runs: dict[str, tuple[asyncio.Task[Any], asyncio.Event]],
) -> AsyncIterator[str]:
    """Run one turn and yield formatted SSE frames until done, suspend, or failed."""
    queue: asyncio.Queue[tuple[str, dict[str, Any]] | None] = asyncio.Queue()
    abort_event = asyncio.Event()
    run_id = str(payload.get("run_id") or req_id)
    ctx = dict(payload.get("ctx") or {})
    cb_url = str(ctx.get("callback_url") or "")
    cb_token = str(ctx.get("callback_token") or "")
    timeout_s = _callback_timeout_seconds(ctx.get("deadline_ms"))
    seq_box = [0]
    import httpx

    # Reuse one AsyncClient for the entire turn without httpx's default 5s timeout cutting off slow tools.
    async with httpx.AsyncClient(timeout=timeout_s) as http_client:

        async def emit_fn(event: dict[str, Any]) -> None:
            """Enqueue a streaming event envelope for SSE emission."""
            await queue.put(("event", {"v": PROTOCOL_VERSION, "id": req_id, "event": event}))

        async def call_fn(call_op: str, fields: dict[str, Any]) -> Any:
            """Forward a reverse callback to the Fused HTTP callback endpoint."""
            seq_box[0] += 1
            return await _http_callback(http_client, cb_url, cb_token, req_id, seq_box[0], call_op, fields)

        client = HarnessClient(req_id=req_id, emit_fn=emit_fn, call_fn=call_fn)
        task = asyncio.create_task(_drive_turn(bridge, op, payload, client, abort_event, req_id, queue))
        entry = (task, abort_event)
        active_runs[run_id] = entry
        try:
            while True:
                item = await queue.get()
                # Sentinel None signals the turn emitted its terminal frame.
                if item is None:
                    break
                kind, frame = item
                yield f"event: {kind}\ndata: {json.dumps(frame, default=str)}\n\n"
        finally:
            # Remove only if this exact turn entry is still registered for run_id.
            if active_runs.get(run_id) is entry:
                active_runs.pop(run_id, None)
            if not task.done():
                abort_event.set()
                task.cancel()


async def _drive_turn(
    bridge: Any,
    op: str,
    payload: dict[str, Any],
    client: HarnessClient,
    abort_event: asyncio.Event,
    req_id: str,
    queue: asyncio.Queue[tuple[str, dict[str, Any]] | None],
) -> None:
    """Execute bridge run/resume and enqueue the terminal SSE frame before signaling EOF."""
    try:
        result = (
            await bridge.run_turn(payload, client, abort_event)
            if op == "run"
            else await bridge.resume_turn(payload, client, abort_event)
        )
        await queue.put(("done", {"v": PROTOCOL_VERSION, "id": req_id, "done": result}))
    except SuspendLoop as susp:
        await queue.put((
            "suspend",
            {
                "v": PROTOCOL_VERSION,
                "id": req_id,
                "suspend": {
                    "reason": susp.reason,
                    "continuation_id": susp.continuation_id,
                    "message": susp.message,
                    "payload": susp.payload,
                    "state": susp.state,
                },
            },
        ))
    except asyncio.CancelledError:
        await queue.put(("failed", {"v": PROTOCOL_VERSION, "id": req_id, "failed": {"code": "cancelled", "message": "run cancelled", "retryable": False}}))
    except LoopFailure as exc:
        await queue.put(("failed", {"v": PROTOCOL_VERSION, "id": req_id, "failed": {"code": exc.code, "message": exc.message, "retryable": exc.retryable}}))
    except Exception as exc:
        await queue.put(("failed", {"v": PROTOCOL_VERSION, "id": req_id, "failed": {"code": "internal_error", "message": str(exc), "retryable": False}}))
    finally:
        await queue.put(None)


def _callback_timeout_seconds(deadline_ms: Any) -> float | None:
    """Derive callback HTTP timeout from deadline_ms, or return None to disable the default 5s cap."""
    if not isinstance(deadline_ms, (int, float)) or isinstance(deadline_ms, bool) or deadline_ms <= 0:
        return None
    remaining = (float(deadline_ms) / 1000.0) - time.time()
    return max(0.5, remaining)


async def _http_callback(
    http_client: Any,
    cb_url: str,
    cb_token: str,
    req_id: str,
    seq: int,
    op: str,
    fields: dict[str, Any],
) -> Any:
    """POST one LoopProtocol reverse call frame to Fused's callback_url and unwrap its reply."""
    # Reject reverse calls when the HTTP run request omitted callback_url.
    if not cb_url:
        raise LoopFailure("unavailable", "callback_url is not configured on this HTTP run")
    headers = {"Authorization": f"Bearer {cb_token}"} if cb_token else {}
    frame = {"v": PROTOCOL_VERSION, "id": req_id, "seq": seq, "call": {"op": op, **fields}}
    resp = await http_client.post(cb_url, json=frame, headers=headers)
    resp.raise_for_status()
    body = resp.json()
    reply = body.get("reply") or {}
    if not reply.get("ok", False):
        err = reply.get("error") or {}
        raise LoopFailure(str(err.get("code") or "callback_error"), str(err.get("message") or "callback failed"))
    return reply.get("output")

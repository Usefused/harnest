"""Stdlib-only LoopProtocol v1.1 stdio JSONL server and reverse governance RPC client."""

from __future__ import annotations

import asyncio
import json
import sys
from typing import Any, Awaitable, Callable

PROTOCOL_VERSION = 1
GOVERNANCE_HOOKS = ["before_tool", "after_tool", "before_model", "after_model"]


class SuspendLoop(Exception):
    """Raised when an execution must pause for human approval or external resume."""

    def __init__(
        self,
        *,
        reason: str,
        continuation_id: str,
        message: str = "",
        payload: dict[str, Any] | None = None,
        state: dict[str, Any] | None = None,
    ) -> None:
        super().__init__(message or reason)
        self.reason = reason
        self.continuation_id = continuation_id
        self.message = message
        self.payload = payload or {}
        self.state = state or {}


class PolicyDeniedError(RuntimeError):
    """Raised when Fused pack governance denies a tool or model call with end_run semantics."""


class HarnessClient:
    """Issues correlated reverse LoopProtocol v1.1 RPCs back to the Fused Go runtime."""

    def __init__(
        self,
        *,
        request_id: str,
        session_id: str,
        send: Callable[[dict[str, Any]], Awaitable[None]],
        next_seq: Callable[[], int],
        register_reply: Callable[[tuple[str, int]], asyncio.Future[dict[str, Any]]],
    ) -> None:
        self._request_id = request_id
        self._session_id = session_id
        self._send = send
        self._next_seq = next_seq
        self._register_reply = register_reply

    async def call(self, op: str, **fields: Any) -> Any:
        """Send a reverse callback frame and await the Fused runtime reply payload."""
        seq = self._next_seq()
        fut = self._register_reply((self._request_id, seq))
        body: dict[str, Any] = {"op": op, **fields}
        # Default session_id to the active turn session so Go session checks pass automatically.
        if self._session_id and "session_id" not in body:
            body["session_id"] = self._session_id
        await self._send({"v": PROTOCOL_VERSION, "id": self._request_id, "seq": seq, "call": body})
        reply = await fut
        # Convert non-OK callback replies into explicit runtime errors for the caller.
        if not reply.get("ok"):
            err = reply.get("error") or {}
            raise RuntimeError(f"{err.get('code', 'rpc_error')}: {err.get('message', 'callback failed')}")
        return reply.get("output")

    async def policy_before_tool(
        self, *, tool: str, args: dict[str, Any] | None = None, call_id: str = "", framework: str = "", agent_name: str = ""
    ) -> dict[str, Any]:
        """Request pack governance and custom hook evaluation before running a native tool."""
        out = await self.call(
            "policy.before_tool", tool=tool, args=args or {}, call_id=call_id, framework=framework, agent_name=agent_name
        )
        return out if isinstance(out, dict) else {"decision": "allow"}

    async def policy_after_tool(
        self,
        *,
        tool: str,
        args: dict[str, Any] | None = None,
        result: Any = None,
        error: str = "",
        call_id: str = "",
        framework: str = "",
        agent_name: str = "",
    ) -> dict[str, Any]:
        """Report native tool output to pack audit and redaction hooks."""
        out = await self.call(
            "policy.after_tool",
            tool=tool,
            args=args or {},
            result=result,
            error=error,
            call_id=call_id,
            framework=framework,
            agent_name=agent_name,
        )
        return out if isinstance(out, dict) else {}

    async def policy_before_model(
        self, *, provider: str = "", model: str = "", tools: list[str] | None = None, framework: str = "", agent_name: str = ""
    ) -> dict[str, Any]:
        """Validate provider/model allowlists, budgets, and hidden tools before a model call."""
        out = await self.call(
            "policy.before_model",
            provider=provider,
            model=model,
            tools=tools or [],
            framework=framework,
            agent_name=agent_name,
        )
        return out if isinstance(out, dict) else {"decision": "allow"}

    async def policy_after_model(
        self,
        *,
        provider: str = "",
        model: str = "",
        input_tokens: int = 0,
        output_tokens: int = 0,
        text: str = "",
        framework: str = "",
        agent_name: str = "",
    ) -> dict[str, Any]:
        """Report model token usage and output text to pack budget and rewrite hooks."""
        out = await self.call(
            "policy.after_model",
            provider=provider,
            model=model,
            input_tokens=input_tokens,
            output_tokens=output_tokens,
            text=text,
            framework=framework,
            agent_name=agent_name,
        )
        return out if isinstance(out, dict) else {"decision": "allow"}

    async def call_tool(self, *, name: str, input: dict[str, Any] | None = None, call_id: str = "") -> Any:
        """Invoke a Fused-owned tool over reverse tool.call."""
        return await self.call("tool.call", name=name, input=input or {}, call_id=call_id)


class LoopProtocolServer:
    """Serves LoopProtocol v1.1 envelopes over stdin/stdout NDJSON."""

    def __init__(self, handler: Any, *, out: Any = None, inp: Any = None) -> None:
        self._handler = handler
        # Allow callers to bind dedicated stdio streams so user print() calls cannot corrupt NDJSON framing.
        self._out = out if out is not None else sys.stdout
        self._inp = inp if inp is not None else sys.stdin
        self._write_lock = asyncio.Lock()
        self._pending_replies: dict[tuple[str, int], asyncio.Future[dict[str, Any]]] = {}
        self._active_tasks: dict[str, asyncio.Task[None]] = {}
        self._seq = 0

    def _next_seq(self) -> int:
        """Allocate a monotonically increasing reverse-RPC sequence number."""
        self._seq += 1
        return self._seq

    def _register_reply(self, key: tuple[str, int]) -> asyncio.Future[dict[str, Any]]:
        """Register an awaitable future correlated to an outbound reverse call key."""
        fut: asyncio.Future[dict[str, Any]] = asyncio.get_running_loop().create_future()
        self._pending_replies[key] = fut
        return fut

    async def _send(self, env: dict[str, Any]) -> None:
        """Write one JSONL envelope to stdout under lock so concurrent tasks never interleave frames."""
        line = json.dumps(env, separators=(",", ":")) + "\n"
        async with self._write_lock:
            self._out.write(line)
            self._out.flush()

    async def serve_stdio(self) -> None:
        """Read NDJSON frames from stdin until EOF or shutdown."""
        loop = asyncio.get_running_loop()
        while True:
            raw = await loop.run_in_executor(None, self._inp.readline)
            # Stop cleanly when the Go runtime closes stdin.
            if not raw:
                break
            text = raw.strip()
            if not text:
                continue
            try:
                env = json.loads(text)
            except json.JSONDecodeError as exc:
                sys.stderr.write(f"invalid LoopProtocol JSON: {exc}\n")
                sys.stderr.flush()
                continue
            # Route correlated reverse-RPC replies directly without spawning a handler task.
            if env.get("reply") is not None:
                self._resolve_reply(env)
                continue
            if await self._dispatch(env):
                break
        await self._drain_tasks()

    def _resolve_reply(self, env: dict[str, Any]) -> None:
        """Complete the waiting future matching an incoming reply frame."""
        key = (str(env.get("id", "")), int(env.get("seq", 0)))
        fut = self._pending_replies.pop(key, None)
        if fut is not None and not fut.done():
            fut.set_result(env["reply"])

    async def _dispatch(self, env: dict[str, Any]) -> bool:
        """Dispatch control or turn requests; returns True when shutdown was requested."""
        op, req_id = env.get("op", ""), str(env.get("id", ""))
        if op == "initialize":
            await self._send({"v": PROTOCOL_VERSION, "id": req_id, "initialized": self._handler.describe()})
            return False
        if op == "health":
            await self._send({"v": PROTOCOL_VERSION, "id": req_id, "ok": True})
            return False
        if op == "shutdown":
            await self._send({"v": PROTOCOL_VERSION, "id": req_id, "ok": True})
            return True
        if op == "cancel":
            task = self._active_tasks.get(str(env.get("run_id", "")))
            if task is not None:
                task.cancel()
            await self._send({"v": PROTOCOL_VERSION, "id": req_id, "ok": True})
            return False
        if op in ("run", "resume"):
            payload = env.get(op) or {}
            run_id = str(payload.get("run_id") or req_id)
            self._active_tasks[run_id] = asyncio.create_task(self._run_turn(op, req_id, run_id, payload))
            return False
        await self._send({
            "v": PROTOCOL_VERSION,
            "id": req_id,
            "failed": {"code": "unsupported", "message": f"unsupported op {op!r}"},
        })
        return False

    async def _run_turn(self, op: str, req_id: str, run_id: str, payload: dict[str, Any]) -> None:
        """Execute one run or resume turn and emit its terminal LoopProtocol envelope."""
        client = HarnessClient(
            request_id=req_id,
            session_id=str(payload.get("session_id", "")),
            send=self._send,
            next_seq=self._next_seq,
            register_reply=self._register_reply,
        )

        async def emit(event: dict[str, Any]) -> None:
            """Stream one intermediate event envelope tied to the active turn id."""
            await self._send({"v": PROTOCOL_VERSION, "id": req_id, "event": event})

        try:
            done = await (
                self._handler.run_turn(payload, client, emit)
                if op == "run"
                else self._handler.resume_turn(payload, client, emit)
            )
            await self._send({"v": PROTOCOL_VERSION, "id": req_id, "done": done})
        except SuspendLoop as susp:
            await self._send({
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
            await self._send({"v": PROTOCOL_VERSION, "id": req_id, "failed": {"code": "cancelled", "message": "turn cancelled"}})
        except Exception as exc:
            await self._send({"v": PROTOCOL_VERSION, "id": req_id, "failed": {"code": "loop_error", "message": str(exc)}})
        finally:
            self._active_tasks.pop(run_id, None)

    async def _drain_tasks(self) -> None:
        """Cancel and await any remaining turn tasks during transport shutdown."""
        if not self._active_tasks:
            return
        tasks = list(self._active_tasks.values())
        for task in tasks:
            task.cancel()
        await asyncio.gather(*tasks, return_exceptions=True)

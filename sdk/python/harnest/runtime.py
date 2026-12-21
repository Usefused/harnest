"""Embedded native Harnest Loop Runtime executing Go goruntime inside `harnest sidecar` with live host closures."""

from __future__ import annotations

import asyncio
import os
from dataclasses import dataclass, field
from typing import Any, AsyncIterator

from unit import RetryableError, Suspension, UnitContext, UnitDefinition, build_app_description
from unit.app import Agent, Graph, get_app_registry
from unit.loader import _coerce_unit_object
from unit.protocol import _call_maybe_async, _unit_descriptor

from .sidecar import EventCallback, SidecarClient


@dataclass
class RunResult:
    """Terminal result returned by Runtime.run() and Runtime.resume()."""

    status: str
    text: str = ""
    output: Any = None
    state_delta: dict[str, Any] = field(default_factory=dict)
    suspend: dict[str, Any] | None = None
    error_code: str = ""
    error_message: str = ""
    metadata: dict[str, Any] = field(default_factory=dict)

    @classmethod
    def from_wire(cls, raw: dict[str, Any] | Any) -> RunResult:
        """Construct a RunResult from a SidecarProtocol loop.run/loop.resume reply."""
        data = raw if isinstance(raw, dict) else {}
        return cls(
            status=str(data.get("status") or "done"),
            text=str(data.get("text") or ""),
            output=data.get("output"),
            state_delta=dict(data.get("state_delta") or {}),
            suspend=dict(data["suspend"]) if isinstance(data.get("suspend"), dict) else None,
            error_code=str(data.get("error_code") or ""),
            error_message=str(data.get("error_message") or ""),
            metadata=dict(data.get("metadata") or {}),
        )


def _collect_units_and_handlers() -> tuple[list[dict[str, Any]], dict[str, UnitDefinition]]:
    """Convert all registered in-memory UnitDefinitions into descriptors and live callable units."""
    registry = get_app_registry()
    descriptors: list[dict[str, Any]] = []
    handlers: dict[str, UnitDefinition] = {}
    for name, raw_unit in registry.units.items():
        unit_def = _coerce_unit_object(raw_unit, fallback_name=name)
        # Skip non-unit entries defensively if any were placed in the registry.
        if unit_def is None or unit_def.run is None:
            continue
        descriptors.append(_unit_descriptor(name, unit_def))
        handlers[name] = unit_def
    return descriptors, handlers


class Runtime:
    """Runs a native Harnest Agent or Graph inside `harnest sidecar` while keeping closures live in Python."""

    def __init__(
        self,
        app_root: Agent | Graph,
        *,
        pack: str | os.PathLike[str] | list[str | os.PathLike[str]] | None = None,
        binary: str | None = None,
        cwd: str | os.PathLike[str] | None = None,
        env: dict[str, str] | None = None,
    ) -> None:
        if not isinstance(app_root, (Agent, Graph)):
            raise TypeError(f"Runtime requires a Harnest Agent or Graph, got {type(app_root).__name__}")
        self._app_root = app_root
        self._client = SidecarClient(pack=pack, binary=binary, cwd=cwd, env=env, on_call=self._handle_reverse_call)
        self._handlers: dict[str, UnitDefinition] = {}
        self._initialized = False
        self._init_loop: asyncio.AbstractEventLoop | None = None

    @property
    def client(self) -> SidecarClient:
        """Return the underlying SidecarClient."""
        return self._client

    async def __aenter__(self) -> Runtime:
        await self.start()
        return self

    async def __aexit__(self, _exc_type: Any, _exc: Any, _tb: Any) -> None:
        await self.close()

    async def start(self) -> dict[str, Any]:
        """Start the sidecar subprocess and initialize the embedded Go loop runtime once per event loop."""
        loop = asyncio.get_running_loop()
        if self._initialized and self._init_loop is loop:
            return {}
        await self._client.start()
        descriptors, handlers = _collect_units_and_handlers()
        app_desc = build_app_description(self._app_root)
        self._handlers = handlers
        hello = await self._client.request("loop.init", {"app": app_desc, "units": descriptors})
        self._initialized = True
        self._init_loop = loop
        return hello if isinstance(hello, dict) else {}

    async def run(
        self,
        input: Any,
        *,
        session_id: str = "",
        run_id: str = "",
        on_event: EventCallback | None = None,
    ) -> RunResult:
        """Execute one embedded loop turn and return its terminal RunResult."""
        await self.start()
        raw = await self._client.request(
            "loop.run",
            {
                "input": input,
                "session_id": session_id,
                "run_id": run_id,
                "stream": on_event is not None,
            },
            on_event=on_event,
        )
        return RunResult.from_wire(raw)

    async def stream(
        self,
        input: Any,
        *,
        session_id: str = "",
        run_id: str = "",
    ) -> AsyncIterator[dict[str, Any]]:
        """Yield live SidecarProtocol event frames followed by a terminal `turn.done` event."""
        queue: asyncio.Queue[dict[str, Any] | None] = asyncio.Queue()

        async def _on_event(ev: dict[str, Any]) -> None:
            await queue.put(ev)

        async def _runner() -> RunResult:
            try:
                return await self.run(input, session_id=session_id, run_id=run_id, on_event=_on_event)
            finally:
                await queue.put(None)

        task = asyncio.create_task(_runner())
        while True:
            item = await queue.get()
            if item is None:
                break
            yield item
        res = await task
        yield {"type": "turn.done", "data": {"status": res.status, "text": res.text, "output": res.output}}

    async def resume(
        self,
        continuation_id: str,
        *,
        session_id: str = "",
        run_id: str = "",
        reason: str = "approval",
        approved: bool | None = None,
        state: dict[str, Any] | None = None,
        payload: dict[str, Any] | None = None,
        on_event: EventCallback | None = None,
    ) -> RunResult:
        """Resume a suspended embedded loop turn."""
        await self.start()
        params: dict[str, Any] = {
            "continuation_id": continuation_id,
            "session_id": session_id,
            "run_id": run_id,
            "reason": reason,
            "state": state or {},
            "payload": payload or {},
            "stream": on_event is not None,
        }
        if approved is not None:
            params["approved"] = approved
        raw = await self._client.request("loop.resume", params, on_event=on_event)
        return RunResult.from_wire(raw)

    async def close(self) -> None:
        """Close the embedded sidecar runtime."""
        self._initialized = False
        self._init_loop = None
        await self._client.close()

    async def _handle_reverse_call(self, call: dict[str, Any]) -> dict[str, Any]:
        """Dispatch a Go sidecar reverse unit.invoke call to the live in-memory Python closure."""
        unit_name = str(call.get("unit") or "")
        unit_def = self._handlers.get(unit_name)
        if unit_def is None or unit_def.run is None:
            return {"ok": False, "error": {"message": f"unknown embedded unit {unit_name!r}"}}
        meta = call.get("context") if isinstance(call.get("context"), dict) else {}
        ctx = UnitContext(
            unit=unit_name,
            request_id=str(meta.get("run_id") or meta.get("call_id") or "embedded"),
            invocation_id=str(meta.get("run_id") or ""),
            call_id=str(meta.get("call_id") or ""),
            session_id=str(meta.get("session_id") or ""),
            framework="harnest",
            host=None,
        )
        raw_input = call.get("input") if isinstance(call.get("input"), dict) else {}
        try:
            out = await _call_maybe_async(unit_def.run, ctx, raw_input)
        except Suspension as susp:
            return {"ok": True, "suspended": {"message": susp.message, "state": susp.state if isinstance(susp.state, dict) else {"value": susp.state}}}
        except RetryableError as exc:
            return {"ok": False, "error": {"message": str(exc), "retryable": True}}
        except Exception as exc:
            return {"ok": False, "error": {"message": str(exc) or type(exc).__name__}}
        if isinstance(out, Suspension):
            return {"ok": True, "suspended": {"message": out.message, "state": out.state if isinstance(out.state, dict) else {"value": out.state}}}
        return {"ok": True, "output": out}

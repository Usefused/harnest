"""Embedded native Harnest Loop Runtime executing Go goruntime inside `harnest sidecar` with live host closures."""

from __future__ import annotations

import asyncio
import os
from dataclasses import dataclass, field
from typing import Any, AsyncIterator, Callable

from unit import HostError, ResumeDecision, RetryableError, Suspension, UnitContext, UnitDefinition, build_app_description
from unit.app import Agent, Graph, get_app_registry
from unit.loader import _coerce_unit_object
from unit.protocol import _call_maybe_async, _unit_descriptor, invoke_cron_callback

from .governance import ApprovalHandler, GovernanceCore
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


def _wrap_suspended(susp: Suspension) -> dict[str, Any]:
    """Serialize a unit Suspension into a SidecarProtocol ReverseReply suspended frame."""
    state = susp.state if isinstance(susp.state, dict) else {"value": susp.state}
    return {"ok": True, "suspended": {"message": susp.message, "state": state}}


class _EmbeddedHostInvoker:
    """Bridges UnitContext reverse host calls (state, memory, journal, credentials) to `loop.host_call`."""

    def __init__(self, client: SidecarClient, *, run_id: str, call_id: str, session_id: str) -> None:
        self._client = client
        self._run_id = run_id
        self._call_id = call_id
        self._session_id = session_id

    async def invoke_host(self, request_id: str, op: str, args: dict[str, Any]) -> Any:
        """Forward one protocol v1 host helper op through the sidecar multiplexer."""
        _ = request_id
        reply = await self._client.request(
            "loop.host_call",
            {
                "run_id": self._run_id,
                "call_id": self._call_id,
                "session_id": self._session_id,
                "op": op,
                "args": dict(args or {}),
            },
        )
        if not isinstance(reply, dict) or not reply.get("ok"):
            err_msg = str((reply or {}).get("error_message") or f"host op {op!r} failed") if isinstance(reply, dict) else f"host op {op!r} failed"
            err_kind = str((reply or {}).get("error_kind") or "error") if isinstance(reply, dict) else "error"
            raise HostError(err_msg, kind=err_kind, op=op)
        return reply.get("value")


def _collect_units_and_handlers(units: tuple[UnitDefinition, ...] = ()) -> tuple[list[dict[str, Any]], dict[str, UnitDefinition]]:
    """Convert all registered in-memory UnitDefinitions into descriptors and live callable units."""
    registry = get_app_registry()
    descriptors: list[dict[str, Any]] = []
    handlers: dict[str, UnitDefinition] = {}
    declared = dict(registry.units)
    for unit in units:
        # Explicit worker units must never replace a registered application handler.
        if not unit.name or unit.name in declared:
            raise ValueError(f"missing or duplicate embedded unit name: {unit.name!r}")
        declared[unit.name] = unit
    for name, raw_unit in declared.items():
        unit_def = _coerce_unit_object(raw_unit, fallback_name=name)
        # Invalid declarations fail before the sidecar can start with an incomplete set of units.
        if unit_def is None or unit_def.run is None:
            raise TypeError(f"missing handler for {name}")
        if unit_def.problems:
            raise ValueError(f"invalid unit declarations: {name}: {', '.join(unit_def.problems)}")
        descriptors.append(_unit_descriptor(name, unit_def))
        handlers[name] = unit_def
    return descriptors, handlers


def detect_target_framework(target: Any) -> str:
    """Detect whether target is a native Harnest Agent/Graph, an ADK object, or a LangGraph graph."""
    if isinstance(target, (Agent, Graph)):
        return "harnest"
    for cls in type(target).__mro__:
        mod = getattr(cls, "__module__", "") or ""
        # Match google.adk types strictly by module prefix without eagerly importing google-adk.
        if mod.startswith("google.adk"):
            return "adk"
        # Match langgraph types strictly by module prefix without eagerly importing langgraph.
        if mod.startswith("langgraph"):
            return "langgraph"
    # Duck-typed fallbacks for unit tests or thin framework wrappers.
    if isinstance(getattr(target, "plugins", None), list):
        return "adk"
    if callable(getattr(target, "ainvoke", None)) or callable(getattr(target, "compile", None)):
        return "langgraph"
    raise TypeError(
        f"Expected a Harnest Agent/Graph, ADK App/Runner/BaseAgent, or LangGraph StateGraph/CompiledStateGraph, got {type(target).__name__}"
    )


def govern(
    target: Any,
    *,
    pack: str | os.PathLike[str] | list[str | os.PathLike[str]] | None = None,
    approval_handler: ApprovalHandler | None = None,
    expose_pack_tools: bool = True,
    binary: str | None = None,
) -> Any:
    """Attach Fused Pack governance via `harnest sidecar` to an existing ADK or LangGraph object."""
    framework = detect_target_framework(target)
    if framework == "adk":
        from . import adk as _adk_mod

        return _adk_mod.govern(
            target,
            pack=pack,
            approval_handler=approval_handler,
            expose_pack_tools=expose_pack_tools,
            binary=binary,
        )
    if framework == "langgraph":
        from . import langgraph as _lg_mod

        return _lg_mod.govern(
            target,
            pack=pack,
            approval_handler=approval_handler,
            expose_pack_tools=expose_pack_tools,
            binary=binary,
        )
    raise TypeError("Use Runtime(agent, pack=...) for native Harnest Agents and Graphs.")


async def run_governed(
    ctx: UnitContext,
    factory: Callable[[], Any],
    prompt: str,
    *,
    pack: str | os.PathLike[str] | list[str | os.PathLike[str]] | None = None,
    approval_handler: ApprovalHandler | None = None,
    binary: str | None = None,
) -> str:
    """Run an ADK or LangGraph turn inside a Python unit under any SDK root.

    The factory must return a fresh runner or graph. Policy settings come
    from the application and session ownership comes from the host.
    """
    target = factory()
    # Never recursively start a native app through the external framework bridge.
    if detect_target_framework(target) == "harnest":
        raise TypeError("run_governed requires an ADK runner or LangGraph graph")
    runtime = Runtime(target, pack=pack, approval_handler=approval_handler, binary=binary)
    try:
        result = await runtime.run(prompt, session_id=ctx.session_id, user_id=ctx.principal or "")
        return result.text
    finally:
        # A failed handshake or policy denial still owns its sidecar.
        await runtime.close()


def _extract_adk_event_text(event: Any) -> str:
    """Extract visible non-thought text from an ADK Event."""
    parts = getattr(getattr(event, "content", None), "parts", None) or []
    chunks = [str(p.text) for p in parts if getattr(p, "text", None) and not bool(getattr(p, "thought", False))]
    if chunks:
        return "".join(chunks)
    return str(getattr(event, "text", "") or "")


def _extract_langgraph_text(output: Any) -> str:
    """Extract final assistant message text from a LangGraph invoke output dict when present."""
    if isinstance(output, str):
        return output
    if isinstance(output, dict):
        messages = output.get("messages")
        if isinstance(messages, list) and messages:
            last = messages[-1]
            content = getattr(last, "content", None)
            if isinstance(content, str):
                return content
            if isinstance(last, dict) and isinstance(last.get("content"), str):
                return last["content"]
    return ""


@dataclass(frozen=True)
class _Bundle:
    """Identify an explicit compiled root independently of framework detection."""

    directory: str


class Runtime:
    """Unified runtime for native Harnest Agents/Graphs and governed existing ADK/LangGraph apps."""

    def __init__(
        self,
        app_root: Any,
        *,
        workspace: str | os.PathLike[str] | None = None,
        editable: bool = False,
        units: list[UnitDefinition] | tuple[UnitDefinition, ...] = (),
        pack: str | os.PathLike[str] | list[str | os.PathLike[str]] | None = None,
        approval_handler: ApprovalHandler | None = None,
        expose_pack_tools: bool = True,
        binary: str | None = None,
        cwd: str | os.PathLike[str] | None = None,
        env: dict[str, str] | None = None,
    ) -> None:
        """Keep task registrations and private scheduled callbacks local to this instance."""
        self._units = tuple(units)
        self._cron_callbacks: dict[str, Any] = {}
        self._workspace = {"directory": os.fspath(workspace or ""), "editable": editable}
        # Only an explicit bundle wrapper permits loading executable artifacts.
        self._bundle = app_root.directory if isinstance(app_root, _Bundle) else None
        framework = "harnest" if self._bundle is not None else detect_target_framework(app_root)
        self._framework = framework
        self._app_root = app_root
        self._handlers: dict[str, UnitDefinition] = {}
        self._initialized = False
        self._init_loop: asyncio.AbstractEventLoop | None = None
        self._governed: Any = None
        self._core: GovernanceCore | None = None
        self._adk_runner: Any = None
        self._owned_adk_runner = False
        self._compiled_graph: Any = None
        self._adk_sessions: set[tuple[str, str]] = set()

        # Delegate existing ADK/LangGraph targets directly to govern() so Runtime and govern share one code path.
        if framework in ("adk", "langgraph"):
            self._governed = govern(
                app_root,
                pack=pack,
                approval_handler=approval_handler,
                expose_pack_tools=expose_pack_tools,
                binary=binary,
            )
            if framework == "adk":
                from . import adk as _adk_mod

                self._core = _adk_mod.extract_core(self._governed)
            else:
                self._core = getattr(self._governed, "core", None)
            if self._core is None:
                raise RuntimeError(f"govern() did not attach GovernanceCore to {framework} target")
            self._client = self._core.client
            return

        self._client = SidecarClient(pack=pack, binary=binary, cwd=cwd, env=env, on_call=self._handle_reverse_call)

    @property
    def framework(self) -> str:
        """Return 'harnest', 'adk', or 'langgraph'."""
        return self._framework

    @property
    def governed(self) -> Any:
        """Return the governed ADK/LangGraph target (or the native Agent/Graph for Harnest)."""
        return self._governed if self._governed is not None else self._app_root

    @property
    def target(self) -> Any:
        """Alias for governed."""
        return self.governed

    @property
    def app(self) -> Any:
        """Alias for governed (ergonomic for ADK callers)."""
        return self.governed

    @property
    def graph(self) -> Any:
        """Alias for governed (ergonomic for LangGraph callers)."""
        return self.governed

    @property
    def core(self) -> GovernanceCore | None:
        """Return the attached GovernanceCore when governing an existing ADK or LangGraph object."""
        return self._core

    @property
    def client(self) -> SidecarClient:
        """Return the underlying SidecarClient."""
        return self._client

    async def __aenter__(self) -> Runtime:
        await self.start()
        return self

    async def __aexit__(self, _exc_type: Any, _exc: Any, _tb: Any) -> None:
        await self.close()

    @classmethod
    def from_bundle(cls, directory: str | os.PathLike[str], **options: Any) -> Runtime:
        """Embed a trusted compiled project and all its worker declarations."""
        return cls(_Bundle(os.fspath(directory)), **options)

    async def start(self) -> dict[str, Any]:
        """Start the sidecar subprocess and initialize the embedded Go loop or framework governance handshake."""
        loop = asyncio.get_running_loop()
        if self._initialized and self._init_loop is loop:
            return {}
        if self._framework in ("adk", "langgraph"):
            assert self._core is not None
            hello = await self._core.hello(refresh=True)
            # Eagerly apply packs that only the sidecar was given on start() so package checks fail fast before first user turn.
            if self._framework == "adk":
                from . import adk as _adk_mod

                new_plugins = _adk_mod._load_unseen_sidecar_adk_plugins(self._core, hello)
                if new_plugins and isinstance(getattr(self._governed, "plugins", None), list):
                    existing = list(self._governed.plugins)
                    harnest_plugin = next((p for p in existing if isinstance(p, _adk_mod.HarnestPlugin)), None)
                    if harnest_plugin is not None:
                        harnest_plugin.register_pinned_plugins(new_plugins)
                        pinned = harnest_plugin.pinned_plugins
                        pinned_ids = {id(p) for p in pinned}
                        self._governed.plugins = [*pinned, *[p for p in existing if id(p) not in pinned_ids]]
            else:
                await self._governed._ensure_sidecar_packs_applied()
            self._initialized = True
            self._init_loop = loop
            return hello if isinstance(hello, dict) else {}
        params: dict[str, Any] = {"workspace": self._workspace}
        # The bundle's private workers must never mix with ambient handlers.
        if self._bundle is not None:
            if not self._bundle or self._units:
                raise ValueError("a bundle needs a directory and its own units")
            params["bundle"] = self._bundle
        else:
            descriptors, self._handlers = _collect_units_and_handlers(self._units)
            params.update(app=build_app_description(self._app_root), units=descriptors)
        await self._client.start()
        try:
            hello = await self._client.request("loop.init", params)
        except BaseException:
            # Invalid IR and cancellation must not leave a sidecar behind.
            await self._client.close()
            raise
        self._initialized = True
        self._init_loop = loop
        return hello if isinstance(hello, dict) else {}

    async def serve(self, host: str = "127.0.0.1", port: int = 0, *, allow_remote: bool = False) -> str:
        """Start this native agent's HTTP server and return its URL until close()."""
        # External framework runners have their own transport and authentication.
        if self._framework != "harnest":
            raise ValueError("serve requires a native Harnest app")
        await self.start()
        return await self._client.request("loop.serve", {"host": host, "port": port, "allow_remote": allow_remote})

    async def _cron_callback(self, ctx: UnitContext, data: dict[str, Any]) -> Any:
        """Share the scheduler's creator and session checks with compiled agents."""
        return await invoke_cron_callback(self._cron_callbacks, ctx, data)

    async def evaluate(
        self, eval_set: dict[str, Any], *, user_id: str = "", config: dict[str, Any] | None = None,
    ) -> dict[str, Any]:
        """Replay an EvalSet and return the CLI-compatible EvalRunResult document."""
        # Third-party framework objects own their own test runners.
        if self._framework != "harnest":
            raise TypeError("evaluation requires a Harnest root")
        await self.start()
        return await self._client.request("loop.evaluate", {"set": eval_set, "config": config or {}, "user_id": user_id})

    async def run_to(
        self, input: Any, write: Callable[[str], Any], *, format: str = "text",
        session_id: str = "", run_id: str = "", user_id: str = "", claims: dict[str, Any] | None = None,
        state: dict[str, Any] | None = None, metadata: dict[str, Any] | None = None,
    ) -> None:
        """Write text, JSON or NDJSON lines in the same format as harnest run."""
        # A missing sink or unsupported format cannot safely execute tools.
        if self._framework != "harnest" or not callable(write) or format not in ("text", "json", "ndjson"):
            raise ValueError("expected a Harnest root, output writer and supported format")
        errors: list[Exception] = []

        async def receive(event: dict[str, Any]) -> None:
            """Keep writer errors local to the run without disrupting the protocol reader."""
            # Do not append output after a failed write.
            if errors:
                return
            try:
                result = write(event["data"]["line"])
                # Support asynchronous sinks in addition to file.write.
                if asyncio.iscoroutine(result):
                    await result
            except Exception as exc:
                errors.append(exc)

        await self.start()
        await self._client.request("loop.run", {
            "input": input, "format": format, "state": state, "metadata": metadata,
            "principal": {"user_id": user_id, "claims": claims}, "session_id": session_id, "run_id": run_id,
        }, on_event=receive)
        # Report the first sink error to the caller after the sidecar replies.
        if errors:
            raise errors[0]

    async def run(
        self,
        input: Any,
        *,
        session_id: str = "",
        run_id: str = "",
        user_id: str = "",
        claims: dict[str, Any] | None = None,
        state: dict[str, Any] | None = None,
        metadata: dict[str, Any] | None = None,
        config: dict[str, Any] | None = None,
        on_event: EventCallback | None = None,
    ) -> RunResult:
        """Execute one turn on the embedded Go loop, governed ADK app/runner, or governed LangGraph graph."""
        await self.start()
        if self._framework == "adk":
            return await self._run_adk(input, session_id=session_id, user_id=user_id or "user", on_event=on_event)
        if self._framework == "langgraph":
            return await self._run_langgraph(input, session_id=session_id, config=config)
        raw = await self._client.request(
            "loop.run",
            {
                "input": input,
                "state": state,
                "metadata": metadata,
                "principal": {"user_id": user_id, "claims": claims},
                "session_id": session_id,
                "run_id": run_id,
                "stream": on_event is not None,
            },
            on_event=on_event,
        )
        return RunResult.from_wire(raw)

    async def _run_adk(
        self,
        input: Any,
        *,
        session_id: str = "",
        user_id: str = "user",
        on_event: EventCallback | None = None,
    ) -> RunResult:
        """Execute one governed ADK turn through the caller's Runner or a cached InMemoryRunner."""
        from google.adk.runners import InMemoryRunner  # type: ignore[import-not-found]
        from google.genai import types as genai_types  # type: ignore[import-not-found]

        if self._adk_runner is None:
            if hasattr(self._governed, "run_async") and hasattr(self._governed, "session_service"):
                self._adk_runner = self._governed
                self._owned_adk_runner = False
            else:
                self._adk_runner = InMemoryRunner(app=self._governed)
                self._owned_adk_runner = True
        sid = session_id or "default"
        sess_key = (user_id, sid)
        if sess_key not in self._adk_sessions:
            app_name = str(getattr(self._adk_runner, "app_name", "") or getattr(self._governed, "name", "") or "adk-app")
            existing = await self._adk_runner.session_service.get_session(app_name=app_name, user_id=user_id, session_id=sid)
            if existing is None:
                await self._adk_runner.session_service.create_session(app_name=app_name, user_id=user_id, session_id=sid)
            self._adk_sessions.add(sess_key)
        msg = genai_types.Content(role="user", parts=[genai_types.Part(text=str(input))]) if isinstance(input, str) else input
        text_parts: list[str] = []
        async for ev in self._adk_runner.run_async(user_id=user_id, session_id=sid, new_message=msg):
            if on_event is not None:
                res = on_event(ev)
                if asyncio.iscoroutine(res):
                    await res
            chunk = _extract_adk_event_text(ev)
            if chunk:
                text_parts.append(chunk)
        return RunResult(status="done", text="".join(text_parts))

    async def _run_langgraph(
        self,
        input: Any,
        *,
        session_id: str = "",
        config: dict[str, Any] | None = None,
    ) -> RunResult:
        """Execute one governed LangGraph turn on the compiled graph."""
        if self._compiled_graph is None:
            self._compiled_graph = (
                self._governed.compile()
                if hasattr(self._governed, "compile") and not hasattr(self._governed, "ainvoke")
                else self._governed
            )
        merged_cfg = dict(config or {})
        if session_id:
            configurable = dict(merged_cfg.get("configurable") or {})
            configurable.setdefault("thread_id", session_id)
            merged_cfg["configurable"] = configurable
        payload = {"messages": [("user", input)]} if isinstance(input, str) else input
        output = await self._compiled_graph.ainvoke(payload, config=merged_cfg or None)
        return RunResult(status="done", text=_extract_langgraph_text(output), output=output)

    async def stream(
        self,
        input: Any,
        *,
        session_id: str = "",
        run_id: str = "",
        user_id: str = "",
        claims: dict[str, Any] | None = None,
        state: dict[str, Any] | None = None,
        metadata: dict[str, Any] | None = None,
    ) -> AsyncIterator[dict[str, Any]]:
        """Yield live SidecarProtocol event frames followed by a terminal `turn.done` event."""
        queue: asyncio.Queue[dict[str, Any] | None] = asyncio.Queue()

        async def _on_event(ev: dict[str, Any]) -> None:
            await queue.put(ev)

        async def _runner() -> RunResult:
            try:
                return await self.run(
                    input, session_id=session_id, run_id=run_id, user_id=user_id,
                    claims=claims, state=state, metadata=metadata, on_event=_on_event,
                )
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
        user_id: str = "",
        claims: dict[str, Any] | None = None,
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
            "principal": {"user_id": user_id, "claims": claims},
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
        """Close the embedded sidecar runtime and any owned ADK runner."""
        # Drain jobs and private callbacks before disconnecting the host.
        if self._initialized and self._framework == "harnest":
            try:
                await self._client.request("loop.close", {})
            finally:
                self._initialized = False
                self._init_loop = None
                self._cron_callbacks.clear()
                await self._client.close()
            return
        self._initialized = False
        self._init_loop = None
        if self._owned_adk_runner and self._adk_runner is not None and hasattr(self._adk_runner, "close"):
            try:
                res = self._adk_runner.close()
                if asyncio.iscoroutine(res):
                    await res
            except Exception:
                pass
        await self._client.close()

    async def _handle_reverse_call(self, call: dict[str, Any]) -> dict[str, Any]:
        """Dispatch a Go sidecar reverse unit.invoke or unit.resume call to the live in-memory Python closure."""
        unit_name = str(call.get("unit") or "")
        unit_def = self._handlers.get(unit_name)
        # Resolve private handles only on scheduler invocations, never through describe.
        if unit_name == "__harnest_cron_callback__" and call.get("op") == "unit.invoke":
            unit_def = UnitDefinition(name=unit_name, kind="task", description="Cron callback", run=self._cron_callback)
        if unit_def is None or unit_def.run is None:
            return {"ok": False, "error": {"message": f"unknown embedded unit {unit_name!r}"}}
        meta = call.get("context") if isinstance(call.get("context"), dict) else {}
        run_id = str(meta.get("run_id") or "")
        call_id = str(meta.get("call_id") or "")
        session_id = str(meta.get("session_id") or "")
        # Keep the user-facing call ID independent of host correlation for concurrent steps.
        host_id = str(meta.get("host_call_id") or call_id)
        host = _EmbeddedHostInvoker(self._client, run_id=run_id, call_id=host_id, session_id=session_id)
        ctx = UnitContext(
            unit=unit_name,
            request_id=run_id or call_id or "embedded",
            invocation_id=run_id,
            call_id=call_id,
            session_id=session_id,
            framework=meta.get("framework") or "harnest",
            agent_name=meta.get("agent_name", ""),
            parent_agent_name=meta.get("parent_agent_name", ""),
            depth=meta.get("depth", 0),
            is_root=meta.get("is_root"),
            idempotency_key=meta.get("idempotency_key", ""),
            metadata=meta.get("metadata"),
            principal=meta.get("principal"),
            host=host,
            loop=asyncio.get_running_loop(),
        )
        ctx.cron._callbacks = self._cron_callbacks
        raw_input = call.get("input") if isinstance(call.get("input"), dict) else {}
        try:
            if call.get("op") == "unit.resume":
                decision = ResumeDecision(
                    approved=bool(raw_input.get("approved")),
                    reason=str(raw_input.get("reason") or ""),
                    state=raw_input.get("state"),
                )
                # Invoke the author's on_resume handler when declared; otherwise apply default approval/denial semantics.
                if unit_def.on_resume is not None:
                    out = await _call_maybe_async(unit_def.on_resume, ctx, decision)
                elif decision.approved:
                    out = {"approved": True, "state": decision.state}
                else:
                    return {"ok": False, "error": {"message": decision.reason or "tool approval denied"}}
            else:
                out = await _call_maybe_async(unit_def.run, ctx, raw_input)
        except RetryableError as exc:
            return {"ok": False, "error": {"message": str(exc), "retryable": True}}
        except Exception as exc:
            return {"ok": False, "error": {"message": str(exc) or type(exc).__name__}}
        # Suspension is a return value. Raised handler errors retain their original type and message.
        if isinstance(out, Suspension):
            return _wrap_suspended(out)
        reply: dict[str, Any] = {"ok": True, "output": out}
        # Forward deferred task effects recorded during execution or resume.
        if ctx.effects:
            reply["effects"] = list(ctx.effects)
        return reply

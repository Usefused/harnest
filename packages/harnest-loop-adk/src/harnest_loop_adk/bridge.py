"""Google ADK to LoopProtocol v1 bridge with proxy tool injection and event translation."""

from __future__ import annotations

import asyncio
from collections.abc import AsyncIterator, Mapping
from contextvars import ContextVar
import importlib
import importlib.util
import inspect
from pathlib import Path
import sys
from typing import Any
import uuid

from .protocol import HarnessClient, LoopFailure, SuspendLoop


_CURRENT_CLIENT: ContextVar[HarnessClient | None] = ContextVar("harnest_adk_client", default=None)
_CURRENT_TOOLS: ContextVar[dict[str, Any]] = ContextVar("harnest_adk_tools", default={})


def get_harness_client() -> HarnessClient | None:
    """Return the active turn's HarnessClient for reverse Fused callbacks."""
    return _CURRENT_CLIENT.get()


def get_harness_tools() -> dict[str, Any]:
    """Return the active turn's injected Fused proxy tools keyed by tool name."""
    return _CURRENT_TOOLS.get()


def load_entrypoint(spec: str) -> Any:
    """Load an ADK App, BaseAgent, or Runner target from a 'module:symbol' specification."""
    # Require the canonical module:symbol separator before attempting dynamic import.
    if ":" not in spec:
        raise ValueError(f"entrypoint {spec!r} must use 'module:symbol' format")
    module_ref, symbol_name = spec.split(":", 1)
    # Support direct Python file paths alongside dotted module names.
    if module_ref.endswith(".py") or "/" in module_ref or "\\" in module_ref:
        module = _load_module_from_path(Path(module_ref))
    else:
        module = importlib.import_module(module_ref)
    target = getattr(module, symbol_name, None)
    # Fail explicitly if the requested attribute does not exist on the loaded module.
    if target is None:
        raise AttributeError(f"entrypoint symbol {symbol_name!r} not found in {module_ref!r}")
    return target


def _load_module_from_path(path: Path) -> Any:
    """Import a Python file path as a module for local --entrypoint targets."""
    resolved = path.resolve()
    parent_dir = str(resolved.parent)
    # Ensure sibling imports resolve cleanly when loading from an arbitrary file path.
    if parent_dir not in sys.path:
        sys.path.insert(0, parent_dir)
    spec = importlib.util.spec_from_file_location(f"_harnest_ep_{resolved.stem}", resolved)
    # Guard against unreadable or non-Python files before executing module code.
    if spec is None or spec.loader is None:
        raise ImportError(f"cannot load Python module from {resolved}")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _try_import_adk() -> tuple[Any, Any, Any, Any, Any]:
    """Import optional google.adk and google.genai types, returning Nones when absent."""
    try:
        from google.adk.agents import BaseAgent
        from google.adk.apps import App
        from google.adk.runners import Runner
        from google.adk.sessions import InMemorySessionService
        from google.adk.tools import BaseTool

        return BaseAgent, App, Runner, InMemorySessionService, BaseTool
    except ImportError:
        return None, None, None, None, None


def _build_proxy_tool(tool_spec: dict[str, Any], client: HarnessClient) -> Any:
    """Create an ADK-compatible and callable proxy tool that delegates to reverse tool.call."""
    name = str(tool_spec.get("name") or "")
    description = str(tool_spec.get("description") or f"Fused tool {name}")
    input_schema = dict(tool_spec.get("input_schema") or {"type": "object", "properties": {}})
    _, _, _, _, BaseTool = _try_import_adk()

    if BaseTool is not None:
        return _ADKProxyTool(
            base_tool_cls=BaseTool,
            name=name,
            description=description,
            input_schema=input_schema,
            client=client,
        )
    return _DuckProxyTool(name=name, description=description, input_schema=input_schema, client=client)


class _DuckProxyTool:
    """Lightweight async proxy tool used when google-adk is not installed."""

    def __init__(
        self,
        *,
        name: str,
        description: str,
        input_schema: dict[str, Any],
        client: HarnessClient,
    ) -> None:
        """Bind tool metadata and reverse callback client."""
        self.name = name
        self.__name__ = name
        self.description = description
        self.input_schema = input_schema
        self._client = client

    async def run_async(self, *, args: dict[str, Any], tool_context: Any = None) -> Any:
        """Invoke the Fused-owned tool via reverse tool.call."""
        call_id = str(getattr(tool_context, "function_call_id", "") or "")
        return await self._client.call_tool(self.name, dict(args), call_id=call_id)

    async def __call__(self, **kwargs: Any) -> Any:
        """Allow direct async invocation by duck-typed agents."""
        return await self._client.call_tool(self.name, kwargs)


def _ADKProxyTool(
    *,
    base_tool_cls: type[Any],
    name: str,
    description: str,
    input_schema: dict[str, Any],
    client: HarnessClient,
) -> Any:
    """Instantiate a real google.adk.tools.BaseTool subclass backed by HarnessClient."""

    class _Proxy(base_tool_cls):  # type: ignore[valid-type, misc]
        """Proxy BaseTool forwarding ADK invocations to Fused's reverse tool.call."""

        def __init__(self) -> None:
            """Initialize BaseTool metadata without requiring a Python callable."""
            super().__init__(name=name, description=description)
            self._input_schema = input_schema
            self._client = client

        def _get_declaration(self) -> Any:
            """Expose JSON Schema parameters to ADK LLM requests via FunctionDeclaration."""
            from google.genai import types

            return types.FunctionDeclaration(
                name=self.name,
                description=self.description,
                parameters_json_schema=self._input_schema,
            )

        async def run_async(self, *, args: dict[str, Any], tool_context: Any) -> Any:
            """Execute the Fused tool over the active LoopProtocol connection."""
            call_id = str(getattr(tool_context, "function_call_id", "") or "")
            return await self._client.call_tool(self.name, dict(args), call_id=call_id)

        async def __call__(self, **kwargs: Any) -> Any:
            """Allow direct keyword invocation when used outside LlmAgent function calling."""
            return await self._client.call_tool(self.name, kwargs)

    return _Proxy()


class ADKLoopBridge:
    """Wraps a Google ADK App, BaseAgent, or Runner as a LoopProtocol v1 service."""

    def __init__(self, target: Any, *, name: str = "") -> None:
        """Inspect target identity and prepare shared ADK session state."""
        self._target = target
        self._name = name or str(getattr(target, "name", "") or "adk_loop")
        _, _, _, session_svc_cls, _ = _try_import_adk()
        self._session_service = session_svc_cls() if session_svc_cls is not None else None
        self._checkpoints: dict[str, dict[str, Any]] = {}

    def describe(self) -> dict[str, Any]:
        """Return the LoopProtocol v1 initialized payload for this ADK target."""
        return {
            "name": self._name,
            "framework": "adk",
            "capabilities": {
                "streaming": True,
                "resume": True,
                "cancel": True,
                "external_tools": True,
                "state_delta": True,
                "reasoning": True,
                "multimodal": False,
            },
            "input_schema": None,
            "output_schema": None,
        }

    async def run_turn(
        self, run_req: dict[str, Any], client: HarnessClient, abort_event: asyncio.Event
    ) -> dict[str, Any]:
        """Execute a fresh ADK turn and emit canonical LoopProtocol events."""
        return await self._execute(is_resume=False, payload=run_req, client=client, abort_event=abort_event)

    async def resume_turn(
        self, resume_req: dict[str, Any], client: HarnessClient, abort_event: asyncio.Event
    ) -> dict[str, Any]:
        """Resume a suspended ADK turn using stored continuation state and resume payload."""
        return await self._execute(is_resume=True, payload=resume_req, client=client, abort_event=abort_event)

    async def _execute(
        self,
        *,
        is_resume: bool,
        payload: dict[str, Any],
        client: HarnessClient,
        abort_event: asyncio.Event,
    ) -> dict[str, Any]:
        """Bind contextvars, invoke the ADK or duck-typed target, and aggregate terminal output."""
        tools_spec = payload.get("tools") or []
        proxy_tools = {
            str(spec.get("name")): _build_proxy_tool(spec, client)
            for spec in tools_spec
            if isinstance(spec, Mapping) and spec.get("name")
        }
        token_client = _CURRENT_CLIENT.set(client)
        token_tools = _CURRENT_TOOLS.set(proxy_tools)
        text_parts: list[str] = []
        state: dict[str, Any] = {"result": None, "metadata": {}}
        try:
            events = self._open_event_stream(
                is_resume=is_resume, payload=payload, proxy_tools=proxy_tools, client=client, abort_event=abort_event
            )
            async for event in events:
                # Honor active cancellation immediately between streamed events.
                if abort_event.is_set():
                    raise asyncio.CancelledError()
                await self._translate_event(event, client, state, text_parts, payload)
            # Propagate abort_signal-driven early generator exit as cancellation.
            if abort_event.is_set():
                raise asyncio.CancelledError()
        finally:
            _CURRENT_TOOLS.reset(token_tools)
            _CURRENT_CLIENT.reset(token_client)
        return {"text": "".join(text_parts), "result": state["result"], "metadata": state["metadata"]}

    async def _open_event_stream(
        self,
        *,
        is_resume: bool,
        payload: dict[str, Any],
        proxy_tools: dict[str, Any],
        client: HarnessClient,
        abort_event: asyncio.Event,
    ) -> AsyncIterator[Any]:
        """Invoke either a real ADK Runner/App/BaseAgent or a duck-typed target as an async event stream."""
        BaseAgent, App, Runner, _, _ = _try_import_adk()
        is_real_app = App is not None and isinstance(self._target, App)
        is_real_agent = BaseAgent is not None and isinstance(self._target, BaseAgent)
        is_real_runner = Runner is not None and isinstance(self._target, Runner)

        # Wrap real ADK App/BaseAgent in a per-run Runner with cloned tools to avoid mutating globals.
        if is_real_app or is_real_agent or is_real_runner:
            async for ev in self._run_real_adk(
                payload=payload, is_resume=is_resume, proxy_tools=list(proxy_tools.values()), abort_event=abort_event
            ):
                yield ev
            return

        async for ev in self._run_duck_target(
            payload=payload, is_resume=is_resume, proxy_tools=proxy_tools, client=client, abort_event=abort_event
        ):
            yield ev

    async def _run_real_adk(
        self,
        *,
        payload: dict[str, Any],
        is_resume: bool,
        proxy_tools: list[Any],
        abort_event: asyncio.Event,
    ) -> AsyncIterator[Any]:
        """Execute a genuine google.adk Runner, App, or BaseAgent with isolated tools."""
        _, App, Runner, _, _ = _try_import_adk()
        runner = self._build_real_runner(App, Runner, proxy_tools)
        user_id, session_id, state_delta, inv_id = _resolve_adk_run_params(payload, is_resume=is_resume)
        content = _build_genai_content(payload, is_resume=is_resume)
        async for ev in runner.run_async(
            user_id=user_id,
            session_id=session_id,
            invocation_id=inv_id,
            new_message=content,
            state_delta=state_delta,
            abort_signal=abort_event,
        ):
            yield ev

    def _build_real_runner(self, app_cls: Any, runner_cls: Any, proxy_tools: list[Any]) -> Any:
        """Create or reuse a Runner with proxy_tools attached via model_copy when possible."""
        if runner_cls is not None and isinstance(self._target, runner_cls):
            return self._target
        if app_cls is not None and isinstance(self._target, app_cls):
            root = _clone_agent_with_tools(self._target.root_agent, proxy_tools)
            copied_app = self._target.model_copy(update={"root_agent": root}) if root is not None else self._target
            return runner_cls(app=copied_app, session_service=self._session_service, auto_create_session=True)
        agent = _clone_agent_with_tools(self._target, proxy_tools) or self._target
        return runner_cls(
            agent=agent,
            app_name=self._name,
            session_service=self._session_service,
            auto_create_session=True,
        )

    async def _run_duck_target(
        self,
        *,
        payload: dict[str, Any],
        is_resume: bool,
        proxy_tools: dict[str, Any],
        client: HarnessClient,
        abort_event: asyncio.Event,
    ) -> AsyncIterator[Any]:
        """Invoke a duck-typed ADK agent or runner supporting async generators or coroutines."""
        target = self._target
        # Unwrap duck-typed App wrappers that expose a root_agent attribute.
        if not hasattr(target, "run_async") and hasattr(target, "root_agent"):
            target = target.root_agent
        fn = getattr(target, "resume_async", None) if is_resume and hasattr(target, "resume_async") else getattr(target, "run_async")
        kwargs = _bind_duck_kwargs(
            fn, payload=payload, is_resume=is_resume, proxy_tools=proxy_tools, client=client, abort_event=abort_event
        )
        out = fn(**kwargs)
        # Iterate async generators directly; normalize awaited single results into a one-item stream.
        if inspect.isasyncgen(out) or hasattr(out, "__aiter__"):
            async for item in out:
                yield item
            return
        resolved = await out if inspect.isawaitable(out) else out
        if resolved is not None:
            yield resolved

    async def _translate_event(
        self,
        event: Any,
        client: HarnessClient,
        state: dict[str, Any],
        text_parts: list[str],
        payload: dict[str, Any],
    ) -> None:
        """Convert one ADK Event or dict into LoopProtocol streaming events or terminal signals."""
        if isinstance(event, Mapping):
            await _handle_dict_event(event, client, state, text_parts, payload)
            return
        # Surface explicit ADK error fields as structured LoopFailure.
        if getattr(event, "error_code", None) or getattr(event, "error_message", None):
            raise LoopFailure(
                str(getattr(event, "error_code", None) or "adk_error"),
                str(getattr(event, "error_message", None) or "ADK invocation failed"),
                retryable=False,
            )
        await _emit_adk_actions(event, client, payload)
        await _emit_adk_content(event, client, text_parts)
        await _emit_adk_usage(event, client)


async def _handle_dict_event(
    event: Mapping[str, Any],
    client: HarnessClient,
    state: dict[str, Any],
    text_parts: list[str],
    payload: dict[str, Any],
) -> None:
    """Handle duck-typed dict events representing LoopProtocol events, text, suspend, or failure."""
    _raise_if_dict_terminal(event, payload)
    if "result" in event:
        state["result"] = event["result"]
    if "metadata" in event and isinstance(event["metadata"], Mapping):
        state["metadata"].update(event["metadata"])
    await _emit_dict_payload(event, client, text_parts)


def _raise_if_dict_terminal(event: Mapping[str, Any], payload: dict[str, Any]) -> None:
    """Raise SuspendLoop or LoopFailure when a duck-typed event signals a terminal control transition."""
    # Allow duck-typed agents to signal suspension directly via a suspend dictionary.
    if isinstance(event.get("suspend"), Mapping):
        _raise_dict_suspend(event["suspend"], payload)
    # Allow duck-typed agents to report structured failure payloads.
    if isinstance(event.get("failed"), Mapping):
        _raise_dict_failed(event["failed"])


def _raise_dict_suspend(susp: Mapping[str, Any], payload: dict[str, Any]) -> None:
    """Convert a duck-typed suspend dictionary into a SuspendLoop exception."""
    raise SuspendLoop(
        reason=str(susp.get("reason") or "approval"),
        continuation_id=str(susp.get("continuation_id") or f"cont_{uuid.uuid4().hex[:8]}"),
        message=str(susp.get("message") or ""),
        payload=dict(susp.get("payload") or {}),
        state=dict(susp.get("state") or {"run_id": payload.get("run_id")}),
    )


def _raise_dict_failed(fail: Mapping[str, Any]) -> None:
    """Convert a duck-typed failed dictionary into a LoopFailure exception."""
    raise LoopFailure(
        str(fail.get("code") or "agent_error"),
        str(fail.get("message") or "agent failed"),
        retryable=bool(fail.get("retryable", False)),
    )


async def _emit_dict_payload(
    event: Mapping[str, Any], client: HarnessClient, text_parts: list[str]
) -> None:
    """Emit canonical LoopProtocol event frames from a duck-typed dictionary event."""
    if "type" in event:
        ev = dict(event)
        if ev["type"] == "text.delta" and isinstance(ev.get("text"), str):
            text_parts.append(ev["text"])
        await client.emit(ev)
        return
    if isinstance(event.get("text"), str):
        text_parts.append(event["text"])
        await client.emit({"type": "text.delta", "text": event["text"]})


async def _emit_adk_actions(event: Any, client: HarnessClient, payload: dict[str, Any]) -> None:
    """Emit state.delta events and raise SuspendLoop on ADK confirmations or long-running tools."""
    actions = getattr(event, "actions", None)
    # Skip action inspection when the event carries no EventActions object.
    if actions is None:
        long_ids = getattr(event, "long_running_tool_ids", None)
        if long_ids:
            raise SuspendLoop(
                reason="tool",
                continuation_id=f"adk_{uuid.uuid4().hex[:8]}",
                message="waiting for long-running ADK tool",
                payload={"long_running_tool_ids": list(long_ids)},
                state={"run_id": payload.get("run_id")},
            )
        return
    state_delta = getattr(actions, "state_delta", None)
    if state_delta:
        await client.emit({"type": "state.delta", "delta": dict(state_delta)})
    confirmations = getattr(actions, "requested_tool_confirmations", None)
    if confirmations:
        first_id = next(iter(confirmations))
        conf = confirmations[first_id]
        hint = getattr(conf, "hint", None) or "Approval required"
        conf_payload = getattr(conf, "payload", None)
        raise SuspendLoop(
            reason="approval",
            continuation_id=str(first_id),
            message=str(hint),
            payload=dict(conf_payload) if isinstance(conf_payload, Mapping) else {},
            state={
                "run_id": payload.get("run_id"),
                "session_id": payload.get("session_id"),
                "user_id": _extract_user_id(payload),
                "confirmation_id": str(first_id),
            },
        )


async def _emit_adk_content(event: Any, client: HarnessClient, text_parts: list[str]) -> None:
    """Translate ADK Content parts into reasoning.delta, text.delta, tool.call, and tool.result events."""
    content = getattr(event, "content", None)
    parts = getattr(content, "parts", None) if content is not None else None
    # Ignore events that carry no content parts (e.g., pure state updates).
    if not parts:
        return
    for part in parts:
        await _emit_adk_part(part, client, text_parts)


async def _emit_adk_part(part: Any, client: HarnessClient, text_parts: list[str]) -> None:
    """Translate one ADK Part into canonical LoopProtocol events."""
    text = getattr(part, "text", None)
    if text:
        if getattr(part, "thought", False):
            await client.emit({"type": "reasoning.delta", "text": text})
        else:
            text_parts.append(text)
            await client.emit({"type": "text.delta", "text": text})
    fc = getattr(part, "function_call", None)
    if fc is not None:
        await client.emit({
            "type": "tool.call",
            "call_id": str(getattr(fc, "id", "") or f"tc_{uuid.uuid4().hex[:8]}"),
            "name": str(getattr(fc, "name", "")),
            "input": dict(getattr(fc, "args", None) or {}),
        })
    fr = getattr(part, "function_response", None)
    if fr is not None:
        await client.emit({
            "type": "tool.result",
            "call_id": str(getattr(fr, "id", "") or ""),
            "name": str(getattr(fr, "name", "")),
            "output": getattr(fr, "response", None),
        })


async def _emit_adk_usage(event: Any, client: HarnessClient) -> None:
    """Emit a canonical usage event when ADK attaches token usage metadata."""
    usage = getattr(event, "usage_metadata", None)
    # Skip emission when the ADK event reports no token counts.
    if usage is None:
        return
    in_tok = int(getattr(usage, "prompt_token_count", 0) or 0)
    out_tok = int(getattr(usage, "candidates_token_count", 0) or 0)
    cached_tok = int(getattr(usage, "cached_content_token_count", 0) or 0)
    await client.emit({
        "type": "usage",
        "input_tokens": in_tok,
        "output_tokens": out_tok,
        "cached_tokens": cached_tok,
    })


def _clone_agent_with_tools(agent: Any, proxy_tools: list[Any]) -> Any:
    """Return a shallow copy of a Pydantic ADK agent with Fused proxy tools appended."""
    # Skip cloning when no Fused proxy tools were supplied or the agent lacks model_copy.
    if not proxy_tools or not hasattr(agent, "model_copy") or not hasattr(agent, "tools"):
        return agent
    existing = list(getattr(agent, "tools", ()) or ())
    existing_names = {getattr(t, "name", getattr(t, "__name__", None)) for t in existing}
    additions = [tool for tool in proxy_tools if tool.name not in existing_names]
    return agent.model_copy(update={"tools": [*existing, *additions]})


def _bind_duck_kwargs(
    fn: Any,
    *,
    payload: dict[str, Any],
    is_resume: bool,
    proxy_tools: dict[str, Any],
    client: HarnessClient,
    abort_event: asyncio.Event,
) -> dict[str, Any]:
    """Bind only the parameters accepted by a duck-typed ADK agent or runner signature."""
    sig = inspect.signature(fn)
    accepts_var_kw = any(p.kind == inspect.Parameter.VAR_KEYWORD for p in sig.parameters.values())
    candidates: dict[str, Any] = {
        "run": None if is_resume else payload,
        "resume": payload if is_resume else None,
        "request": payload,
        "input": payload.get("input"),
        "payload": payload.get("payload") if is_resume else payload,
        "state": payload.get("state"),
        "tools": proxy_tools,
        "harness": client,
        "client": client,
        "abort_signal": abort_event,
        "abort_event": abort_event,
        "session_id": payload.get("session_id"),
        "user_id": _extract_user_id(payload),
    }
    allowed = candidates.keys() if accepts_var_kw else sig.parameters.keys()
    return {k: v for k, v in candidates.items() if k in allowed and v is not None}


def _resolve_adk_run_params(
    payload: dict[str, Any], *, is_resume: bool
) -> tuple[str, str, dict[str, Any] | None, str | None]:
    """Extract user_id, session_id, state_delta, and invocation_id for ADK Runner.run_async."""
    raw_state = payload.get("state")
    saved_state: Mapping[str, Any] = raw_state if isinstance(raw_state, Mapping) else {}
    user_id = str(saved_state.get("user_id") or _extract_user_id(payload))
    session_id = _first_non_empty(
        payload.get("session_id"), saved_state.get("session_id"), payload.get("run_id")
    ) or f"sess_{uuid.uuid4().hex[:8]}"
    # Resume runs continue the existing session without overwriting state_delta or invocation_id.
    if is_resume:
        return user_id, session_id, None, None
    state_delta = dict(saved_state) if saved_state else None
    inv_id = str(payload["run_id"]) if payload.get("run_id") else None
    return user_id, session_id, state_delta, inv_id


def _first_non_empty(*values: Any) -> str:
    """Return the first truthy value converted to str, or empty string."""
    for value in values:
        if value:
            return str(value)
    return ""


def _extract_user_id(payload: dict[str, Any]) -> str:
    """Resolve user_id from LoopProtocol ctx.principal or default to anonymous."""
    ctx = payload.get("ctx") or {}
    principal = ctx.get("principal") or {}
    return str(principal.get("user_id") or "user")


def _build_genai_content(payload: dict[str, Any], *, is_resume: bool) -> Any:
    """Convert LoopProtocol input or resume payload into google.genai.types.Content."""
    from google.genai import types

    # Format resume payload as JSON text so ADK Runners receive structured continuation context.
    if is_resume:
        text = str(payload.get("payload") or payload.get("reason") or "resume")
        return types.Content(role="user", parts=[types.Part.from_text(text=text)])
    raw_input = payload.get("input")
    if isinstance(raw_input, Mapping):
        text = str(raw_input.get("text") or raw_input)
    else:
        text = str(raw_input or "")
    return types.Content(role="user", parts=[types.Part.from_text(text=text)])

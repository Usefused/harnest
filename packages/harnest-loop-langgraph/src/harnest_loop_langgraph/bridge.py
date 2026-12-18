"""LangGraph StateGraph/Pregel to LoopProtocol v1 bridge with interrupt/resume and proxy tools."""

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


_CURRENT_CLIENT: ContextVar[HarnessClient | None] = ContextVar("harnest_langgraph_client", default=None)
_CURRENT_TOOLS: ContextVar[dict[str, Any]] = ContextVar("harnest_langgraph_tools", default={})


def get_harness_client() -> HarnessClient | None:
    """Return the active turn's HarnessClient for reverse Fused callbacks."""
    return _CURRENT_CLIENT.get()


def get_harness_tools() -> dict[str, Any]:
    """Return the active turn's injected Fused proxy tools keyed by tool name."""
    return _CURRENT_TOOLS.get()


def load_entrypoint(spec: str) -> Any:
    """Load a LangGraph StateGraph or compiled Pregel from a 'module:symbol' specification."""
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
    # Fail explicitly if the requested symbol is missing on the loaded module.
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
    spec = importlib.util.spec_from_file_location(f"_harnest_lg_ep_{resolved.stem}", resolved)
    # Guard against unreadable or non-Python files before executing module code.
    if spec is None or spec.loader is None:
        raise ImportError(f"cannot load Python module from {resolved}")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _try_import_langgraph() -> tuple[Any, Any, Any]:
    """Import optional langgraph types, returning Nones when unavailable."""
    try:
        from langgraph.checkpoint.memory import InMemorySaver
        from langgraph.pregel import Pregel
        from langgraph.types import Command

        return Pregel, Command, InMemorySaver
    except ImportError:
        return None, None, None


def _try_import_base_tool() -> type[Any] | None:
    """Import optional langchain_core BaseTool class when available."""
    try:
        from langchain_core.tools import BaseTool

        return BaseTool
    except ImportError:
        return None


def _build_langgraph_proxy_tool(spec: Mapping[str, Any], client: HarnessClient) -> Any:
    """Wrap a Fused tool schema as a LangChain BaseTool subclass when available, else duck proxy."""
    base_tool_cls = _try_import_base_tool()
    if base_tool_cls is not None:
        return _make_langchain_proxy_tool(base_tool_cls, spec, client)
    return _LangGraphProxyTool(spec, client)


def _make_langchain_proxy_tool(
    base_tool_cls: type[Any], spec: Mapping[str, Any], client: HarnessClient
) -> Any:
    """Instantiate a langchain_core BaseTool subclass backed by LoopProtocol reverse tool.call."""
    tool_name = str(spec.get("name") or "")
    tool_desc = str(spec.get("description") or f"Fused tool {tool_name}")
    tool_schema = dict(spec.get("input_schema") or {"type": "object", "properties": {}})

    class _LCProxy(base_tool_cls):  # type: ignore[valid-type, misc]
        """BaseTool proxy carrying JSON Schema args_schema and delegating calls to Fused."""

        name: str = tool_name
        description: str = tool_desc
        args_schema: dict[str, Any] = tool_schema

        def _run(self, **kwargs: Any) -> Any:
            """Execute synchronously when no event loop is active; otherwise fail explicitly."""
            try:
                asyncio.get_running_loop()
            except RuntimeError:
                return asyncio.run(client.call_tool(tool_name, kwargs))
            raise RuntimeError(f"proxy tool {tool_name!r} requires async invocation inside a running event loop")

        async def _arun(self, **kwargs: Any) -> Any:
            """Execute the Fused-owned tool asynchronously via reverse tool.call."""
            return await client.call_tool(tool_name, kwargs)

        async def __call__(self, **kwargs: Any) -> Any:
            """Allow direct async keyword calls alongside LangChain ainvoke."""
            return await client.call_tool(tool_name, kwargs)

    return _LCProxy()


class _LangGraphProxyTool:
    """Callable async proxy tool delegating LangGraph tool invocations to reverse tool.call."""

    def __init__(self, spec: Mapping[str, Any], client: HarnessClient) -> None:
        """Bind tool schema metadata and the active turn's HarnessClient."""
        self.name = str(spec.get("name") or "")
        self.__name__ = self.name
        self.description = str(spec.get("description") or f"Fused tool {self.name}")
        self.input_schema = dict(spec.get("input_schema") or {"type": "object", "properties": {}})
        self._client = client

    async def ainvoke(self, tool_input: dict[str, Any], config: Any = None) -> Any:
        """Invoke the Fused-owned tool asynchronously via LangChain-style ainvoke."""
        del config
        return await self._client.call_tool(self.name, dict(tool_input))

    async def __call__(self, **kwargs: Any) -> Any:
        """Invoke the Fused-owned tool directly with keyword arguments."""
        return await self._client.call_tool(self.name, kwargs)


class LangGraphLoopBridge:
    """Wraps any LangGraph StateGraph or Pregel as a LoopProtocol v1 service."""

    def __init__(self, target: Any, *, name: str = "") -> None:
        """Compile uncompiled StateGraph targets with InMemorySaver and cache loop identity."""
        self._graph = _compile_if_needed(target)
        self._name = name or str(getattr(self._graph, "name", "") or "langgraph_loop")
        self._cached_tools: dict[str, list[dict[str, Any]]] = {}

    def describe(self) -> dict[str, Any]:
        """Return the LoopProtocol v1 initialized payload for this LangGraph target."""
        return {
            "name": self._name,
            "framework": "langgraph",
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
        """Execute a new LangGraph run and translate streamed chunks into LoopProtocol events."""
        return await self._execute(is_resume=False, payload=run_req, client=client, abort_event=abort_event)

    async def resume_turn(
        self, resume_req: dict[str, Any], client: HarnessClient, abort_event: asyncio.Event
    ) -> dict[str, Any]:
        """Resume an interrupted LangGraph thread using Command(resume=...) or resume state."""
        return await self._execute(is_resume=True, payload=resume_req, client=client, abort_event=abort_event)

    async def _execute(
        self,
        *,
        is_resume: bool,
        payload: dict[str, Any],
        client: HarnessClient,
        abort_event: asyncio.Event,
    ) -> dict[str, Any]:
        """Bind tools and contextvars, stream graph chunks, and inspect post-run interrupts."""
        tools_spec = self._resolve_tools_spec(payload, is_resume=is_resume)
        self._cache_tools_for_turn(payload, tools_spec)
        proxy_tools = _instantiate_proxy_tools(tools_spec, client)
        thread_id = _resolve_thread_id(payload, is_resume=is_resume)
        ctx: dict[str, Any] = {
            "text_parts": [],
            "step": 0,
            "result": None,
            "metadata": {},
            "saw_message_text": False,
            "explicit_text": False,
        }
        turn_client = _TrackingHarnessClient(client, ctx)
        config = _build_langgraph_config(thread_id, proxy_tools, turn_client, payload)
        graph_input = await _prepare_graph_input(self._graph, payload, config, is_resume=is_resume)
        token_client = _CURRENT_CLIENT.set(turn_client)
        token_tools = _CURRENT_TOOLS.set(proxy_tools)
        try:
            async for chunk in _stream_graph(self._graph, graph_input, config):
                # Abort immediately between chunks when a cancel request arrived.
                if abort_event.is_set():
                    raise asyncio.CancelledError()
                await _translate_chunk(chunk, turn_client, ctx, thread_id)
            await _check_pending_interrupts(self._graph, config, thread_id)
        except SuspendLoop as susp:
            self._cache_suspended_tools(susp, tools_spec)
            raise
        finally:
            _CURRENT_TOOLS.reset(token_tools)
            _CURRENT_CLIENT.reset(token_client)
        self._clear_continuation_tools(payload, is_resume=is_resume)
        return {"text": "".join(ctx["text_parts"]), "result": ctx["result"], "metadata": ctx["metadata"]}

    def _cache_suspended_tools(self, susp: SuspendLoop, tools_spec: list[dict[str, Any]]) -> None:
        """Persist tool schemas under continuation_id when a turn suspends."""
        if susp.continuation_id and tools_spec:
            self._cached_tools[f"cont:{susp.continuation_id}"] = list(tools_spec)

    def _resolve_tools_spec(self, payload: dict[str, Any], *, is_resume: bool) -> list[dict[str, Any]]:
        """Use explicit payload tools or recover cached schemas on resume turns."""
        raw_tools = payload.get("tools")
        if isinstance(raw_tools, list) and raw_tools:
            return [dict(spec) for spec in raw_tools if isinstance(spec, Mapping)]
        if is_resume:
            for key in _tool_cache_keys(payload):
                cached = self._cached_tools.get(key)
                if cached:
                    return list(cached)
        return []

    def _cache_tools_for_turn(self, payload: dict[str, Any], tools_spec: list[dict[str, Any]]) -> None:
        """Store tool schemas keyed by continuation, run, and session identifiers."""
        if not tools_spec:
            return
        for key in _tool_cache_keys(payload):
            self._cached_tools[key] = list(tools_spec)

    def _clear_continuation_tools(self, payload: dict[str, Any], *, is_resume: bool) -> None:
        """Evict continuation-scoped cached tools after a resume finishes."""
        if not is_resume:
            return
        cont_id = str(payload.get("continuation_id") or "")
        if cont_id:
            self._cached_tools.pop(f"cont:{cont_id}", None)


def _tool_cache_keys(payload: Mapping[str, Any]) -> list[str]:
    """Compute cache keys for storing/restoring tool schemas across suspended resume turns."""
    keys: list[str] = []
    cont_id = str(payload.get("continuation_id") or "")
    run_id = str(payload.get("run_id") or "")
    sess_id = str(payload.get("session_id") or "")
    if cont_id:
        keys.append(f"cont:{cont_id}")
    if run_id:
        keys.append(f"run:{run_id}")
    if sess_id:
        keys.append(f"sess:{sess_id}")
    return keys


class _TrackingHarnessClient(HarnessClient):
    """Wraps HarnessClient to record text.delta emissions into final done.text."""

    def __init__(self, inner: HarnessClient, ctx: dict[str, Any]) -> None:
        """Delegate calls to inner while tracking caller-emitted text deltas."""
        super().__init__(req_id=inner.req_id, emit_fn=inner._emit_fn, call_fn=inner._call_fn)
        self._ctx = ctx

    async def emit(self, event: dict[str, Any]) -> None:
        """Forward event and capture text.delta fragments for done.text aggregation."""
        if event.get("type") == "text.delta" and isinstance(event.get("text"), str):
            self._ctx["text_parts"].append(event["text"])
            self._ctx["explicit_text"] = True
        await super().emit(event)

    async def emit_synthetic_text(self, text: str) -> None:
        """Emit bridge-synthesized text.delta without marking explicit caller emission."""
        self._ctx["text_parts"].append(text)
        await super().emit({"type": "text.delta", "text": text})


def _compile_if_needed(target: Any) -> Any:
    """Compile an uncompiled StateGraph with an InMemorySaver checkpointer for interrupt support."""
    # Return already-compiled Pregel or duck-typed streamable targets untouched.
    if hasattr(target, "astream") or not hasattr(target, "compile"):
        return target
    _, _, InMemorySaver = _try_import_langgraph()
    checkpointer = InMemorySaver() if InMemorySaver is not None else None
    return target.compile(checkpointer=checkpointer)


def _resolve_thread_id(payload: dict[str, Any], *, is_resume: bool) -> str:
    """Determine the LangGraph thread_id from resume state, session_id, or run_id."""
    if is_resume:
        state = payload.get("state") or {}
        if isinstance(state, Mapping) and state.get("thread_id"):
            return str(state["thread_id"])
    return str(payload.get("session_id") or payload.get("run_id") or f"thread_{uuid.uuid4().hex[:8]}")


async def _thread_has_checkpoint(graph: Any, config: dict[str, Any]) -> bool:
    """Return True when the graph already stores checkpoint state for the configured thread."""
    if not hasattr(graph, "aget_state") or getattr(graph, "checkpointer", None) is None:
        return False
    snapshot = await graph.aget_state(config)
    return bool(getattr(snapshot, "values", None) or getattr(snapshot, "next", None))


def _instantiate_proxy_tools(
    tools_spec: list[dict[str, Any]], client: HarnessClient
) -> dict[str, Any]:
    """Instantiate proxy tools keyed by tool name from validated schema mappings."""
    return {
        str(spec.get("name")): _build_langgraph_proxy_tool(spec, client)
        for spec in tools_spec
        if isinstance(spec, Mapping) and spec.get("name")
    }


def _build_langgraph_config(
    thread_id: str,
    proxy_tools: dict[str, Any],
    turn_client: HarnessClient,
    payload: dict[str, Any],
) -> dict[str, Any]:
    """Assemble the LangGraph RunnableConfig carrying thread and Fused runtime handles."""
    return {
        "configurable": {
            "thread_id": thread_id,
            "harnest_tools": proxy_tools,
            "harnest_client": turn_client,
            "harnest_run": payload,
        }
    }


async def _prepare_graph_input(
    graph: Any, payload: dict[str, Any], config: dict[str, Any], *, is_resume: bool
) -> Any:
    """Build resume Command or initial run state while checking for existing thread checkpoints."""
    if is_resume:
        return _build_resume_input(graph, payload)
    has_checkpoint = await _thread_has_checkpoint(graph, config)
    return _build_run_input(graph, payload, has_checkpoint=has_checkpoint)


def _build_run_input(
    graph: Any, payload: dict[str, Any], *, has_checkpoint: bool = False
) -> dict[str, Any]:
    """Adapt LoopProtocol run input/messages/state to the target graph's state schema."""
    base_state = dict(payload.get("state") or {})
    raw_input = payload.get("input")
    channels = getattr(graph, "channels", None)
    # Merge non-envelope dictionary inputs onto state, filtering to declared channels when present.
    if isinstance(raw_input, Mapping) and raw_input.get("type") != "text":
        return _merge_dict_input(base_state, raw_input, channels)
    text = _extract_text_input(raw_input)
    # Restrict injected keys to declared Pregel channels so strict StateGraphs do not fail.
    if isinstance(channels, Mapping):
        return _filter_to_channels(channels, base_state, payload, raw_input, text, has_checkpoint=has_checkpoint)
    return {
        **base_state,
        "input": raw_input,
        "text": text,
        "messages": _collect_messages(payload, text, has_checkpoint=has_checkpoint),
    }


def _merge_dict_input(
    base_state: dict[str, Any], raw_input: Mapping[str, Any], channels: Any
) -> dict[str, Any]:
    """Merge non-text dict input onto base state and restrict keys when Pregel channels are known."""
    merged = {**base_state, **raw_input}
    if isinstance(channels, Mapping):
        return {k: v for k, v in merged.items() if k in channels}
    return merged


def _extract_text_input(raw_input: Any) -> str:
    """Normalize text-envelope mappings or scalar inputs to plain text."""
    if isinstance(raw_input, Mapping):
        return str(raw_input.get("text") or "")
    return str(raw_input or "")


def _filter_to_channels(
    channels: Mapping[str, Any],
    base_state: dict[str, Any],
    payload: dict[str, Any],
    raw_input: Any,
    text: str,
    *,
    has_checkpoint: bool = False,
) -> dict[str, Any]:
    """Populate only keys declared on a compiled Pregel graph's channels mapping."""
    out = {k: v for k, v in base_state.items() if k in channels}
    if "messages" in channels and "messages" not in out:
        out["messages"] = _collect_messages(payload, text, has_checkpoint=has_checkpoint)
    if "text" in channels and "text" not in out:
        out["text"] = text
    if "input" in channels and "input" not in out:
        out["input"] = raw_input
    return out


def _collect_messages(
    payload: dict[str, Any], text: str, *, has_checkpoint: bool = False
) -> list[dict[str, Any]]:
    """Convert LoopProtocol messages plus final user text, avoiding history duplication on checkpointed threads."""
    msgs: list[dict[str, Any]] = []
    # Skip re-appending full history when the LangGraph checkpointer already persisted the thread.
    if not has_checkpoint:
        for msg in payload.get("messages") or []:
            if isinstance(msg, Mapping):
                msgs.append(_normalize_message(msg))
    if text:
        msgs.append({"role": "user", "content": text})
    return msgs


def _normalize_message(msg: Mapping[str, Any]) -> dict[str, Any]:
    """Normalize one LoopProtocol message with ContentPart list into a plain role/content dict."""
    content = msg.get("content")
    # Flatten canonical ContentPart lists into plain text strings when needed.
    if isinstance(content, list):
        text = "".join(str(part.get("text") or "") for part in content if isinstance(part, Mapping))
    else:
        text = str(content or "")
    return {"role": str(msg.get("role") or "user"), "content": text}


def _build_resume_input(graph: Any, payload: dict[str, Any]) -> Any:
    """Build LangGraph Command(resume=...) for Pregel graphs or resume payload dict for duck targets."""
    Pregel, Command, _ = _try_import_langgraph()
    resume_payload = payload.get("payload")
    if Pregel is not None and Command is not None and isinstance(graph, Pregel):
        return Command(resume=resume_payload)
    return {
        "__resume__": resume_payload,
        "payload": resume_payload,
        "state": payload.get("state"),
        "continuation_id": payload.get("continuation_id"),
        "reason": payload.get("reason"),
    }


async def _stream_graph(graph: Any, graph_input: Any, config: dict[str, Any]) -> AsyncIterator[Any]:
    """Stream chunks from Pregel or duck-typed graphs supporting astream or ainvoke."""
    Pregel, _, _ = _try_import_langgraph()
    if Pregel is not None and isinstance(graph, Pregel):
        async for chunk in graph.astream(graph_input, config, stream_mode=["updates", "messages"]):
            yield chunk
        return
    if hasattr(graph, "astream"):
        sig = inspect.signature(graph.astream)
        kwargs: dict[str, Any] = {}
        if "stream_mode" in sig.parameters:
            kwargs["stream_mode"] = ["updates", "messages"]
        async for chunk in graph.astream(graph_input, config, **kwargs):
            yield chunk
        return
    result = await graph.ainvoke(graph_input, config)
    if result is not None:
        yield result


async def _translate_chunk(
    chunk: Any, client: HarnessClient, ctx: dict[str, Any], thread_id: str
) -> None:
    """Route a LangGraph stream chunk (tuple mode or dict) to canonical LoopProtocol events."""
    # Unpack (stream_mode, payload) tuples emitted by stream_mode=['updates', 'messages'].
    if isinstance(chunk, tuple) and len(chunk) == 2 and isinstance(chunk[0], str):
        mode, data = chunk
        if mode == "updates" and isinstance(data, Mapping):
            await _handle_updates(data, client, ctx, thread_id)
            return
        if mode == "messages" and isinstance(data, tuple) and len(data) >= 1:
            await _handle_message_chunk(data[0], client, ctx)
            return
    if isinstance(chunk, Mapping):
        await _handle_dict_chunk(chunk, client, ctx, thread_id)


async def _handle_updates(
    updates: Mapping[str, Any], client: HarnessClient, ctx: dict[str, Any], thread_id: str
) -> None:
    """Emit sibling node updates first, then raise SuspendLoop if __interrupt__ is present."""
    for node_name, delta in updates.items():
        if node_name == "__interrupt__":
            continue
        await _emit_node_update(str(node_name), delta, client, ctx)
    # Process all non-interrupt sibling outputs before raising SuspendLoop.
    interrupts = updates.get("__interrupt__")
    if interrupts:
        _raise_from_interrupt(interrupts[0], thread_id)


async def _emit_node_update(
    node_name: str, delta: Any, client: HarnessClient, ctx: dict[str, Any]
) -> None:
    """Translate one LangGraph node update dict into step.started, state.delta, and fallback text."""
    ctx["step"] += 1
    await client.emit({"type": "step.started", "step": ctx["step"], "node": node_name})
    if isinstance(delta, Mapping):
        clean = {k: v for k, v in delta.items() if k != "messages"}
        if clean:
            await client.emit({"type": "state.delta", "delta": clean})
        await _emit_fallback_update_text(delta, client, ctx)
    # Reset per-node explicit emission guard so subsequent silent nodes can still surface text/output.
    ctx["explicit_text"] = False


async def _emit_fallback_update_text(
    delta: Mapping[str, Any], client: HarnessClient, ctx: dict[str, Any]
) -> None:
    """Emit text or output from a node update when neither message chunks nor explicit emits provided it."""
    if ctx.get("saw_message_text") or ctx.get("explicit_text"):
        return
    candidate = delta.get("text")
    if not isinstance(candidate, str) or not candidate:
        candidate = delta.get("output")
    if not isinstance(candidate, str) or not candidate:
        return
    if isinstance(client, _TrackingHarnessClient):
        await client.emit_synthetic_text(candidate)
    else:
        await client.emit({"type": "text.delta", "text": candidate})


def _is_ai_message(msg: Any) -> bool:
    """Return True only for assistant/AI messages and AIMessageChunk objects."""
    msg_type = str(getattr(msg, "type", "") or "").lower()
    if msg_type in {"ai", "aimessagechunk"}:
        return True
    return type(msg).__name__ in {"AIMessage", "AIMessageChunk"}


async def _handle_message_chunk(msg: Any, client: HarnessClient, ctx: dict[str, Any]) -> None:
    """Translate LangChain/LangGraph message chunks into reasoning, text, tool, and usage events."""
    msg_type = str(getattr(msg, "type", "") or "").lower()
    # Emit tool.result when LangGraph streams a ToolMessage output.
    if msg_type == "tool":
        await client.emit({
            "type": "tool.result",
            "call_id": str(getattr(msg, "tool_call_id", "") or ""),
            "name": str(getattr(msg, "name", "") or ""),
            "output": getattr(msg, "content", None),
        })
        return
    # Skip human/system/other non-assistant messages so user prompts are never echoed as output.
    if not _is_ai_message(msg):
        return
    await _emit_message_reasoning(msg, client)
    await _emit_message_text(msg, client, ctx)
    await _emit_message_tool_calls(msg, client)
    await _emit_message_usage(msg, client)


async def _emit_message_reasoning(msg: Any, client: HarnessClient) -> None:
    """Emit reasoning.delta when a message carries thinking blocks or reasoning_content."""
    extra = getattr(msg, "additional_kwargs", None)
    if isinstance(extra, Mapping) and isinstance(extra.get("reasoning_content"), str):
        await client.emit({"type": "reasoning.delta", "text": extra["reasoning_content"]})
    content = getattr(msg, "content", None)
    if isinstance(content, list):
        for block in content:
            if isinstance(block, Mapping) and block.get("type") == "thinking" and block.get("thinking"):
                await client.emit({"type": "reasoning.delta", "text": str(block["thinking"])})


async def _emit_message_text(msg: Any, client: HarnessClient, ctx: dict[str, Any]) -> None:
    """Emit text.delta for assistant text content and mark message streaming active."""
    content = getattr(msg, "content", None)
    if isinstance(content, str) and content:
        ctx["saw_message_text"] = True
        await client.emit({"type": "text.delta", "text": content})
        return
    if isinstance(content, list):
        for block in content:
            if isinstance(block, Mapping) and block.get("type") == "text" and block.get("text"):
                ctx["saw_message_text"] = True
                await client.emit({"type": "text.delta", "text": str(block["text"])})


async def _emit_message_tool_calls(msg: Any, client: HarnessClient) -> None:
    """Emit tool.call events for complete structured tool_calls attached to an AI message."""
    for tc in getattr(msg, "tool_calls", ()) or ():
        if not isinstance(tc, Mapping):
            continue
        name = str(tc.get("name") or "")
        # Skip partial streaming tool-call fragments that have not yet received a tool name.
        if not name:
            continue
        await client.emit({
            "type": "tool.call",
            "call_id": str(tc.get("id") or f"tc_{uuid.uuid4().hex[:8]}"),
            "name": name,
            "input": dict(tc.get("args") or {}),
        })


async def _emit_message_usage(msg: Any, client: HarnessClient) -> None:
    """Emit usage events when LangGraph attaches usage_metadata to an AI message."""
    usage = getattr(msg, "usage_metadata", None)
    # Skip emission when the message carries no token counts.
    if not isinstance(usage, Mapping):
        return
    await client.emit({
        "type": "usage",
        "input_tokens": int(usage.get("input_tokens") or 0),
        "output_tokens": int(usage.get("output_tokens") or 0),
    })


async def _handle_dict_chunk(
    chunk: Mapping[str, Any], client: HarnessClient, ctx: dict[str, Any], thread_id: str
) -> None:
    """Handle duck-typed dictionary chunks representing events, suspend, or failure."""
    _raise_if_chunk_terminal(chunk, thread_id)
    if "result" in chunk:
        ctx["result"] = chunk["result"]
    if "metadata" in chunk and isinstance(chunk["metadata"], Mapping):
        ctx["metadata"].update(chunk["metadata"])
    await _emit_chunk_payload(chunk, client, ctx)


def _raise_if_chunk_terminal(chunk: Mapping[str, Any], thread_id: str) -> None:
    """Raise SuspendLoop or LoopFailure when a duck-typed graph chunk signals terminal control."""
    # Support direct suspend dict emission from lightweight test graphs.
    if isinstance(chunk.get("suspend"), Mapping):
        _raise_chunk_suspend(chunk["suspend"], thread_id)
    # Support structured error dicts from duck-typed graphs.
    if isinstance(chunk.get("failed"), Mapping):
        _raise_chunk_failed(chunk["failed"])


def _raise_chunk_suspend(susp: Mapping[str, Any], thread_id: str) -> None:
    """Convert a duck-typed suspend chunk dictionary into a SuspendLoop exception."""
    raise SuspendLoop(
        reason=str(susp.get("reason") or "approval"),
        continuation_id=str(susp.get("continuation_id") or f"cont_{uuid.uuid4().hex[:8]}"),
        message=str(susp.get("message") or ""),
        payload=dict(susp.get("payload") or {}),
        state=dict(susp.get("state") or {"thread_id": thread_id}),
    )


def _raise_chunk_failed(fail: Mapping[str, Any]) -> None:
    """Convert a duck-typed failed chunk dictionary into a LoopFailure exception."""
    raise LoopFailure(
        str(fail.get("code") or "graph_error"),
        str(fail.get("message") or "graph failed"),
        retryable=bool(fail.get("retryable", False)),
    )


async def _emit_chunk_payload(
    chunk: Mapping[str, Any], client: HarnessClient, ctx: dict[str, Any]
) -> None:
    """Emit canonical LoopProtocol event frames from a duck-typed graph dictionary chunk."""
    del ctx
    if "type" in chunk:
        await client.emit(dict(chunk))
        return
    if isinstance(chunk.get("text"), str):
        await client.emit({"type": "text.delta", "text": chunk["text"]})


async def _check_pending_interrupts(graph: Any, config: dict[str, Any], thread_id: str) -> None:
    """Inspect Pregel checkpoint state after streaming in case interrupts were not yielded in updates."""
    # Skip state inspection for stateless graphs or duck-typed targets without aget_state.
    if not hasattr(graph, "aget_state") or getattr(graph, "checkpointer", None) is None:
        return
    snapshot = await graph.aget_state(config)
    for task in getattr(snapshot, "tasks", ()) or ():
        interrupts = getattr(task, "interrupts", ()) or ()
        if interrupts:
            _raise_from_interrupt(interrupts[0], thread_id)


def _raise_from_interrupt(intr: Any, thread_id: str) -> None:
    """Convert a LangGraph Interrupt object into a LoopProtocol SuspendLoop exception."""
    val = getattr(intr, "value", intr)
    intr_id = str(getattr(intr, "id", "") or f"lg_{uuid.uuid4().hex[:8]}")
    if isinstance(val, Mapping):
        reason = str(val.get("reason") or "approval")
        message = str(val.get("message") or "Execution interrupted")
        payload = {k: v for k, v in val.items() if k not in {"reason", "message"}}
    else:
        reason = "approval"
        message = str(val or "Execution interrupted")
        payload = {"value": val} if val is not None else {}
    raise SuspendLoop(
        reason=reason,
        continuation_id=intr_id,
        message=message,
        payload=payload,
        state={"thread_id": thread_id, "interrupt_id": intr_id},
    )

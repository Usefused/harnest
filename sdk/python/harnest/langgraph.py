"""Drop-in LangGraph governance powered by `harnest sidecar` (lazy-imported only when used)."""

from __future__ import annotations

import asyncio
import contextvars
import json
import os
from typing import Any

from .governance import ApprovalHandler, ApprovalRequiredError, GovernanceCore, PolicyDeniedError
from .pack import PackContext, load_python_pack, verify_pack_packages
from .sidecar import SidecarClient, _normalize_packs

# Track calls already governed by _wrap_tool_instance / _wrap_model_instance so inheriting callbacks never double-fire.
_IN_GOVERNED_TOOL: contextvars.ContextVar[bool] = contextvars.ContextVar("_harnest_in_governed_tool", default=False)
_IN_GOVERNED_MODEL: contextvars.ContextVar[bool] = contextvars.ContextVar("_harnest_in_governed_model", default=False)


def _try_langgraph_interrupt(req: Any) -> tuple[bool, Any]:
    """Invoke langgraph.types.interrupt when executing inside a checkpointed LangGraph node context."""
    try:
        from langgraph.types import interrupt  # type: ignore[import-not-found]
    except Exception:
        return False, None
    try:
        # Return (True, decision) so a falsy decision (e.g., False) is distinguished from no-interrupt contexts.
        decision = interrupt({"tool": req.tool, "args": req.args, "prompt": req.prompt, "call_id": req.call_id})
        return True, decision
    except RuntimeError:
        # Outside a checkpointed LangGraph runnable context, callers handle ApprovalRequiredError directly.
        return False, None


def _is_tool_call_envelope(value: Any) -> bool:
    """Report whether value is a LangGraph ToolNode ToolCall envelope dict ({name, args, id, type: 'tool_call'})."""
    return isinstance(value, dict) and value.get("type") == "tool_call" and isinstance(value.get("args"), dict)


def _format_tool_denial(payload: dict[str, Any], tool_name: str, call_id: str, is_tool_call: bool) -> Any:
    """Return a ToolMessage for LangGraph ToolNode calls or the raw denial dict for direct/duck tool callers."""
    if not is_tool_call:
        return payload
    try:
        from langchain_core.messages import ToolMessage  # type: ignore[import-not-found]
    except Exception:
        return payload
    return ToolMessage(
        content=json.dumps(payload),
        name=tool_name,
        tool_call_id=call_id or "denied",
        status="error",
    )


def _is_tool_message(value: Any) -> bool:
    """Report whether value is a LangChain ToolMessage carrying tool response content."""
    return getattr(value, "type", "") == "tool" and hasattr(value, "content")


def _extract_after_tool_payload(result: Any) -> tuple[bool, Any]:
    """Unwrap ToolMessage JSON/text content for policy.after_tool while preserving plain values."""
    if not _is_tool_message(result):
        return False, result
    content = result.content
    if isinstance(content, str):
        try:
            return True, json.loads(content)
        except Exception:
            return True, content
    return True, content


def _rewrap_tool_message(original: Any, value: Any, tool_name: str, call_id: str) -> Any:
    """Build a fresh ToolMessage carrying the rewritten policy.after_tool payload."""
    try:
        from langchain_core.messages import ToolMessage  # type: ignore[import-not-found]
    except Exception:
        return original
    text = value if isinstance(value, str) else json.dumps(value)
    return ToolMessage(
        content=text,
        name=getattr(original, "name", None) or tool_name,
        tool_call_id=getattr(original, "tool_call_id", "") or call_id,
        status=getattr(original, "status", "success"),
    )


def _wrap_tool_instance(tool_obj: Any, core: GovernanceCore, seen_calls: set[str]) -> Any:
    """Wrap a LangChain BaseTool instance idempotently so Pack rules mutate args, results, and denials."""
    if getattr(tool_obj, "_harnest_governed", False):
        return tool_obj
    orig_ainvoke = getattr(tool_obj, "ainvoke", None)
    if not callable(orig_ainvoke):
        return tool_obj

    async def _governed_ainvoke(input_arg: Any, config: Any = None, **kwargs: Any) -> Any:
        tool_name = str(getattr(tool_obj, "name", "") or tool_obj.__class__.__name__)
        is_envelope = _is_tool_call_envelope(input_arg)
        # Extract real call_id and tool kwargs from ToolNode's ToolCall envelope rather than passing the wrapper dict to policy hooks.
        if is_envelope:
            call_id = str(input_arg.get("id") or "")
            args = dict(input_arg["args"])
        else:
            call_id = str((config or {}).get("run_id") or kwargs.get("call_id") or "")
            args = dict(input_arg) if isinstance(input_arg, dict) else {"input": input_arg}
        if call_id:
            seen_calls.add(call_id)
        try:
            short = await core.before_tool(tool_name, args, call_id=call_id, allow_approval_callback=True)
        except ApprovalRequiredError as exc:
            # Prefer LangGraph's native interrupt() inside checkpointed runs; otherwise surface ApprovalRequiredError.
            interrupted, decision = _try_langgraph_interrupt(exc.request)
            if not interrupted:
                raise
            approved = bool(decision.get("approved")) if isinstance(decision, dict) else bool(decision)
            if not approved:
                if exc.request.on_deny == "end_run":
                    raise PolicyDeniedError(f"Tool {tool_name!r} was denied by approver") from None
                payload = {"error": f"Tool {tool_name!r} was denied by approver", "denied_by_policy": True}
                return _format_tool_denial(payload, tool_name, call_id, is_envelope)
            short = None
        if short is not None:
            return _format_tool_denial(short, tool_name, call_id, is_envelope)
        call_input = {**input_arg, "args": dict(args)} if is_envelope else (dict(args) if isinstance(input_arg, dict) else input_arg)
        tok = _IN_GOVERNED_TOOL.set(True)
        try:
            result = await orig_ainvoke(call_input, config=config, **kwargs)
        finally:
            _IN_GOVERNED_TOOL.reset(tok)
        was_msg, raw_output = _extract_after_tool_payload(result)
        rewritten, value = await core.after_tool(tool_name, args, raw_output, call_id=call_id)
        if not rewritten:
            return result
        if was_msg:
            return _rewrap_tool_message(result, value, tool_name, call_id)
        return value

    try:
        object.__setattr__(tool_obj, "ainvoke", _governed_ainvoke)
        object.__setattr__(tool_obj, "_harnest_governed", True)
    except Exception:
        pass
    return tool_obj


def _extract_model_tool_names(raw_tools: Any) -> list[str]:
    """Collect tool function names from LangChain/OpenAI bind_tools kwargs."""
    if not isinstance(raw_tools, list):
        return []
    names: list[str] = []
    for entry in raw_tools:
        if isinstance(entry, dict):
            fn = entry.get("function")
            if isinstance(fn, dict) and fn.get("name"):
                names.append(str(fn["name"]))
            elif entry.get("name"):
                names.append(str(entry["name"]))
        elif hasattr(entry, "name") and getattr(entry, "name", ""):
            names.append(str(entry.name))
    return names


def _filter_hidden_tools(raw_tools: Any, hidden: set[str]) -> Any:
    """Filter hidden tool schemas out of outgoing kwargs['tools'] without mutating caller bindings."""
    if not hidden or not isinstance(raw_tools, list):
        return raw_tools
    kept: list[Any] = []
    for entry in raw_tools:
        name = ""
        if isinstance(entry, dict):
            fn = entry.get("function")
            name = str(fn.get("name") or "") if isinstance(fn, dict) else str(entry.get("name") or "")
        elif hasattr(entry, "name"):
            name = str(getattr(entry, "name") or "")
        if name and name in hidden:
            continue
        kept.append(entry)
    return kept


def _inject_system_directives(messages: list[Any], directives: list[str]) -> list[Any]:
    """Return a shallow-copied messages list carrying Pack system_directives."""
    cleaned = [str(d).strip() for d in directives if str(d).strip()]
    if not cleaned:
        return messages
    joined = "\n\n".join(cleaned)
    try:
        from langchain_core.messages import SystemMessage  # type: ignore[import-not-found]
    except Exception:
        return messages
    copied = list(messages)
    if copied and getattr(copied[0], "type", "") == "system":
        existing = str(getattr(copied[0], "content", "") or "")
        copied[0] = SystemMessage(content=f"{existing}\n\n{joined}" if existing else joined)
    else:
        copied.insert(0, SystemMessage(content=joined))
    return copied


def _extract_chat_result_usage_and_text(chat_result: Any) -> tuple[int, int, str]:
    """Read token counts and assistant text from a LangChain ChatResult."""
    llm_output = getattr(chat_result, "llm_output", None) or {}
    usage = llm_output.get("token_usage") or {}
    in_tok = int(usage.get("prompt_tokens", 0) or 0)
    out_tok = int(usage.get("completion_tokens", 0) or 0)
    gens = getattr(chat_result, "generations", None) or []
    text = ""
    if gens:
        msg = getattr(gens[0], "message", None)
        if msg is not None:
            meta = getattr(msg, "usage_metadata", None) or {}
            if not in_tok:
                in_tok = int(meta.get("input_tokens", 0) or 0)
            if not out_tok:
                out_tok = int(meta.get("output_tokens", 0) or 0)
            content = getattr(msg, "content", "")
            text = content if isinstance(content, str) else ""
    return in_tok, out_tok, text


def _wrap_model_instance(model_obj: Any, core: GovernanceCore) -> None:
    """Wrap a LangChain BaseChatModel._agenerate idempotently to enforce hide_tools, directives, and after_model."""
    if getattr(model_obj, "_harnest_governed_model", False):
        return
    orig_agenerate = getattr(model_obj, "_agenerate", None)
    if not callable(orig_agenerate):
        return

    async def _governed_agenerate(messages: list[Any], stop: Any = None, run_manager: Any = None, **kwargs: Any) -> Any:
        call_kwargs = dict(kwargs)
        model_name = str(call_kwargs.get("model") or getattr(model_obj, "model_name", "") or getattr(model_obj, "model", "") or "")
        tool_names = _extract_model_tool_names(call_kwargs.get("tools"))
        reply = await core.before_model(model=model_name, tools=tool_names)
        override = str(reply.get("model_override") or "").strip()
        if override:
            call_kwargs["model"] = override
        hidden = {str(n) for n in (reply.get("hide_tools") or []) if n}
        if hidden and "tools" in call_kwargs:
            filtered = _filter_hidden_tools(call_kwargs["tools"], hidden)
            if filtered:
                call_kwargs["tools"] = filtered
            else:
                call_kwargs.pop("tools", None)
                call_kwargs.pop("tool_choice", None)
        next_messages = _inject_system_directives(messages, list(reply.get("system_directives") or []))
        tok = _IN_GOVERNED_MODEL.set(True)
        try:
            result = await orig_agenerate(next_messages, stop=stop, run_manager=run_manager, **call_kwargs)
        finally:
            _IN_GOVERNED_MODEL.reset(tok)
        in_tok, out_tok, text = _extract_chat_result_usage_and_text(result)
        rewritten = await core.after_model(model=model_name, input_tokens=in_tok, output_tokens=out_tok, text=text)
        if rewritten:
            gens = getattr(result, "generations", None) or []
            if gens and getattr(gens[0], "message", None) is not None:
                try:
                    gens[0].message.content = rewritten
                except Exception:
                    pass
        return result

    try:
        object.__setattr__(model_obj, "_agenerate", _governed_agenerate)
        object.__setattr__(model_obj, "_harnest_governed_model", True)
    except Exception:
        pass


def _discover_models(obj: Any, found: list[Any], visited: set[int], depth: int) -> None:
    """Walk reachable LangGraph node runnables, closures, and bindings up to bounded depth to find BaseChatModels."""
    if obj is None or depth > 4:
        return
    obj_id = id(obj)
    if obj_id in visited:
        return
    visited.add(obj_id)
    # Match concrete chat model instances exposing _agenerate while skipping RunnableBinding wrappers.
    if hasattr(obj, "_agenerate") and callable(getattr(obj, "_agenerate", None)) and not hasattr(obj, "bound"):
        found.append(obj)
        return
    if hasattr(obj, "bound"):
        _discover_models(getattr(obj, "bound", None), found, visited, depth + 1)
    if hasattr(obj, "runnable"):
        _discover_models(getattr(obj, "runnable", None), found, visited, depth + 1)
    for attr in ("afunc", "func"):
        fn = getattr(obj, attr, None)
        if callable(fn):
            closure = getattr(fn, "__closure__", None) or ()
            for cell in closure:
                try:
                    _discover_models(cell.cell_contents, found, visited, depth + 1)
                except ValueError:
                    pass
            globs = getattr(fn, "__globals__", None)
            if isinstance(globs, dict):
                for val in globs.values():
                    if hasattr(val, "bound") or hasattr(val, "_agenerate"):
                        _discover_models(val, found, visited, depth + 1)
    if isinstance(obj, dict):
        for val in obj.values():
            _discover_models(val, found, visited, depth + 1)
    elif isinstance(obj, (list, tuple)):
        for item in obj:
            _discover_models(item, found, visited, depth + 1)


def _instrument_graph_models(target: Any, core: GovernanceCore) -> None:
    """Wrap all BaseChatModel instances reachable from graph node closures so before_model policies apply on the wire."""
    nodes = getattr(target, "nodes", None)
    if not isinstance(nodes, dict):
        return
    found: list[Any] = []
    visited: set[int] = set()
    for node in nodes.values():
        _discover_models(node, found, visited, 0)
    for model_obj in found:
        _wrap_model_instance(model_obj, core)


def _instrument_graph_tools(target: Any, core: GovernanceCore, seen_calls: set[str]) -> None:
    """Wrap any LangGraph ToolNode tools reachable on an uncompiled or compiled graph."""
    nodes = getattr(target, "nodes", None)
    if not isinstance(nodes, dict):
        return
    for node in nodes.values():
        candidate = getattr(node, "bound", getattr(node, "runnable", node))
        for attr in ("tools_by_name", "tools"):
            found = getattr(candidate, attr, None)
            if isinstance(found, dict):
                for tool_obj in found.values():
                    _wrap_tool_instance(tool_obj, core, seen_calls)
            elif isinstance(found, list):
                for tool_obj in found:
                    _wrap_tool_instance(tool_obj, core, seen_calls)


async def _await_on_client_loop(core: GovernanceCore, coro: Any) -> Any:
    """Run a sidecar coroutine on the client's owning event loop when invoked from a worker thread."""
    client_loop = getattr(core.client, "_loop", None)
    cur_loop = asyncio.get_running_loop()
    if client_loop is not None and client_loop is not cur_loop and client_loop.is_running():
        fut = asyncio.run_coroutine_threadsafe(coro, client_loop)
        return await asyncio.wrap_future(fut)
    return await coro


def _serialize_callback_output(output: Any) -> Any:
    """Convert non-JSON LangChain message objects to serializable strings/dicts before policy.after_tool."""
    if _is_tool_message(output):
        _, payload = _extract_after_tool_payload(output)
        return payload
    try:
        json.dumps(output)
        return output
    except Exception:
        return str(output)


def _build_langchain_callback(core: GovernanceCore, seen_calls: set[str]) -> Any:
    """Create a LangChain AsyncCallbackHandler enforcing model policies and non-ToolNode tool calls."""
    try:
        from langchain_core.callbacks import AsyncCallbackHandler  # type: ignore[import-not-found]
    except Exception:
        return None

    class _HarnestCallbackHandler(AsyncCallbackHandler):  # type: ignore[valid-type, misc]
        async def on_llm_start(self, serialized: dict[str, Any], prompts: list[str], **kwargs: Any) -> None:
            # Skip duplicate check when _wrap_model_instance already executed before_model with full tool schemas.
            if _IN_GOVERNED_MODEL.get():
                return
            model = str((kwargs.get("invocation_params") or {}).get("model_name") or (serialized.get("kwargs") or {}).get("model") or "")
            await _await_on_client_loop(core, core.before_model(model=model))

        async def on_llm_end(self, response: Any, **kwargs: Any) -> None:
            # Skip duplicate usage reporting when _wrap_model_instance already called after_model.
            if _IN_GOVERNED_MODEL.get():
                return
            usage = (getattr(response, "llm_output", None) or {}).get("token_usage") or {}
            await _await_on_client_loop(
                core,
                core.after_model(
                    input_tokens=int(usage.get("prompt_tokens", 0) or 0),
                    output_tokens=int(usage.get("completion_tokens", 0) or 0),
                ),
            )

        async def on_tool_start(self, serialized: dict[str, Any], input_str: str, **kwargs: Any) -> None:
            # Skip calls already governed by _wrap_tool_instance so before_tool never fires twice.
            if _IN_GOVERNED_TOOL.get():
                return
            call_id = str(kwargs.get("run_id") or "")
            if call_id and call_id in seen_calls:
                return
            name = str(serialized.get("name") or "")
            raw_inputs = kwargs.get("inputs")
            args = dict(raw_inputs["args"]) if _is_tool_call_envelope(raw_inputs) else (dict(raw_inputs) if isinstance(raw_inputs, dict) else {"input": input_str})
            short = await _await_on_client_loop(core, core.before_tool(name, args, call_id=call_id))
            if short is not None and short.get("denied_by_policy"):
                raise PolicyDeniedError(str(short.get("error") or f"tool {name!r} denied"))

        async def on_tool_end(self, output: Any, **kwargs: Any) -> None:
            # Skip calls already governed by _wrap_tool_instance to avoid duplicate or non-JSON ToolMessage errors.
            if _IN_GOVERNED_TOOL.get():
                return
            call_id = str(kwargs.get("run_id") or "")
            if call_id and call_id in seen_calls:
                seen_calls.discard(call_id)
                return
            safe_output = _serialize_callback_output(output)
            await _await_on_client_loop(core, core.after_tool(str(kwargs.get("name") or ""), {}, safe_output, call_id=call_id))

    return _HarnestCallbackHandler()


def _load_pack_langgraph_extensions(
    core: GovernanceCore,
    pack_dir: str | os.PathLike[str],
    *,
    name: str = "",
    enforcement: str = "",
    packages: Any = (),
    wheels_dir: str | os.PathLike[str] | None = None,
) -> tuple[list[Any], list[tuple[PackContext, Any]]]:
    """Load one pack directory, verify its Python packages, and return (callbacks, (ctx, pack_obj) pairs)."""
    loaded = load_python_pack(
        pack_dir,
        name=name,
        enforcement=enforcement,
        packages=list(packages) if isinstance(packages, (list, tuple)) else (),
        wheels_dir=wheels_dir,
    )
    resolved_key = str(loaded.pack_dir)
    # Never double-load a pack already processed eagerly via pack= or earlier sidecar.hello.
    if resolved_key in core.applied_pack_dirs:
        return [], []
    verify_pack_packages(loaded)
    core.applied_pack_dirs.add(resolved_key)
    if loaded.pack_obj is None:
        return [], []
    ctx = PackContext(
        pack_name=loaded.name,
        pack_dir=loaded.pack_dir,
        framework="langgraph",
        agent_name=core.agent_name,
        core=core,
        wheels_dir=loaded.wheels_dir,
    )
    return loaded.pack_obj.resolve_langgraph_callbacks(ctx), [(ctx, loaded.pack_obj)]


def _load_unseen_sidecar_langgraph_extensions(
    core: GovernanceCore, hello: dict[str, Any]
) -> tuple[list[Any], list[tuple[PackContext, Any]]]:
    """Inspect sidecar.hello pack_details and load any stamped-binary packs not yet applied."""
    details = hello.get("pack_details")
    if not isinstance(details, list):
        return [], []
    callbacks: list[Any] = []
    middlewares: list[tuple[PackContext, Any]] = []
    for entry in details:
        if not isinstance(entry, dict) or not entry.get("dir"):
            continue
        cbs, mws = _load_pack_langgraph_extensions(
            core,
            str(entry["dir"]),
            name=str(entry.get("name") or ""),
            enforcement=str(entry.get("enforcement") or ""),
            packages=entry.get("packages") or (),
            wheels_dir=entry.get("wheels_dir") or None,
        )
        callbacks.extend(cbs)
        middlewares.extend(mws)
    return callbacks, middlewares


class _GovernedCompiledGraph:
    """Transparent proxy around a CompiledStateGraph injecting Pack governance callbacks on every call."""

    def __init__(
        self,
        inner: Any,
        core: GovernanceCore,
        seen_calls: set[str],
        pack_callbacks: list[Any] | None = None,
        pack_middlewares: list[tuple[PackContext, Any]] | None = None,
    ) -> None:
        self._inner = inner
        self._core = core
        self._seen_calls = seen_calls
        self._pack_callbacks: list[Any] = list(pack_callbacks or [])
        self._sidecar_packs_checked = False
        _instrument_graph_tools(inner, core, seen_calls)
        _instrument_graph_models(inner, core)
        for ctx, pack_obj in pack_middlewares or ():
            self._inner = pack_obj.apply_langgraph_middleware(ctx, self._inner)

    @property
    def core(self) -> GovernanceCore:
        """Return the underlying GovernanceCore instance."""
        return self._core

    async def _ensure_sidecar_packs_applied(self) -> None:
        """Lazily load any stamped-binary packs advertised by sidecar.hello before invoking the graph."""
        if self._sidecar_packs_checked:
            return
        self._sidecar_packs_checked = True
        try:
            hello = await self._core.hello()
        except Exception:
            return
        cbs, mws = _load_unseen_sidecar_langgraph_extensions(self._core, hello)
        if cbs:
            self._pack_callbacks.extend(cbs)
        for ctx, pack_obj in mws:
            self._inner = pack_obj.apply_langgraph_middleware(ctx, self._inner)

    def _inject_callbacks(self, config: dict[str, Any] | None) -> dict[str, Any]:
        """Attach the inheriting Harnest callback and pack.py callbacks ahead of user callbacks."""
        merged = dict(config or {})
        cb = _build_langchain_callback(self._core, self._seen_calls)
        existing = list(merged.get("callbacks") or [])
        injected = ([cb] if cb is not None else []) + list(self._pack_callbacks)
        if not injected:
            return merged
        merged["callbacks"] = [*injected, *existing]
        return merged

    async def ainvoke(self, input_data: Any, config: dict[str, Any] | None = None, **kwargs: Any) -> Any:
        """Invoke the governed graph asynchronously with Pack callbacks injected."""
        await self._ensure_sidecar_packs_applied()
        return await self._inner.ainvoke(input_data, config=self._inject_callbacks(config), **kwargs)

    async def astream(self, input_data: Any, config: dict[str, Any] | None = None, **kwargs: Any) -> Any:
        """Stream graph updates asynchronously with Pack callbacks injected."""
        await self._ensure_sidecar_packs_applied()
        async for chunk in self._inner.astream(input_data, config=self._inject_callbacks(config), **kwargs):
            yield chunk

    async def astream_events(self, input_data: Any, config: dict[str, Any] | None = None, **kwargs: Any) -> Any:
        """Stream graph events asynchronously with Pack callbacks injected."""
        await self._ensure_sidecar_packs_applied()
        async for ev in self._inner.astream_events(input_data, config=self._inject_callbacks(config), **kwargs):
            yield ev

    def __getattr__(self, name: str) -> Any:
        """Delegate checkpointer state methods and attributes transparently to the compiled graph."""
        return getattr(self._inner, name)


class _GovernedStateGraph:
    """Wrapper around an uncompiled LangGraph StateGraph that returns a governed compiled graph on compile()."""

    def __init__(
        self,
        builder: Any,
        core: GovernanceCore,
        seen_calls: set[str],
        pack_callbacks: list[Any] | None = None,
        pack_middlewares: list[tuple[PackContext, Any]] | None = None,
    ) -> None:
        self._builder = builder
        self._core = core
        self._seen_calls = seen_calls
        self._pack_callbacks: list[Any] = list(pack_callbacks or [])
        self._pack_middlewares: list[tuple[PackContext, Any]] = list(pack_middlewares or [])

    @property
    def core(self) -> GovernanceCore:
        """Return the underlying GovernanceCore instance."""
        return self._core

    def compile(self, *args: Any, **kwargs: Any) -> _GovernedCompiledGraph:
        """Compile the underlying StateGraph and wrap it with Pack governance."""
        compiled = self._builder.compile(*args, **kwargs)
        return _GovernedCompiledGraph(
            compiled, self._core, self._seen_calls, self._pack_callbacks, self._pack_middlewares
        )

    def __getattr__(self, name: str) -> Any:
        return getattr(self._builder, name)


def govern(
    target: Any,
    *,
    pack: str | os.PathLike[str] | list[str | os.PathLike[str]] | None = None,
    approval_handler: ApprovalHandler | None = None,
    expose_pack_tools: bool = True,
    binary: str | None = None,
) -> Any:
    """Attach Fused Pack governance via `harnest sidecar` to a LangGraph StateGraph or CompiledStateGraph."""
    _ = expose_pack_tools
    client = SidecarClient(pack=pack, binary=binary)
    name = str(getattr(target, "name", "") or "langgraph-app")
    core = GovernanceCore(client, framework="langgraph", agent_name=name, approval_handler=approval_handler)
    seen_calls: set[str] = set()
    pack_callbacks: list[Any] = []
    pack_middlewares: list[tuple[PackContext, Any]] = []
    # Eagerly verify required packages and resolve pack.py callbacks/middlewares for explicit pack= paths.
    for pack_dir in _normalize_packs(pack):
        cbs, mws = _load_pack_langgraph_extensions(core, pack_dir)
        pack_callbacks.extend(cbs)
        pack_middlewares.extend(mws)
    # Wrap uncompiled StateGraph builders so .compile(checkpointer=...) automatically returns a governed graph.
    if hasattr(target, "compile") and not hasattr(target, "ainvoke"):
        return _GovernedStateGraph(target, core, seen_calls, pack_callbacks, pack_middlewares)
    if hasattr(target, "ainvoke"):
        return _GovernedCompiledGraph(target, core, seen_calls, pack_callbacks, pack_middlewares)
    raise TypeError(f"harnest.langgraph.govern() expected a StateGraph or CompiledStateGraph, got {type(target).__name__}")

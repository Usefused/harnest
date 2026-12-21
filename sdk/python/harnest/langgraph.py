"""Drop-in LangGraph governance powered by `harnest sidecar` (lazy-imported only when used)."""

from __future__ import annotations

import os
from typing import Any

from .governance import ApprovalHandler, ApprovalRequiredError, GovernanceCore, PolicyDeniedError
from .sidecar import SidecarClient


def _try_langgraph_interrupt(req: Any) -> Any:
    """Invoke langgraph.types.interrupt when executing inside a checkpointed LangGraph node context."""
    try:
        from langgraph.types import interrupt  # type: ignore[import-not-found]
    except Exception:
        return None
    try:
        return interrupt({"tool": req.tool, "args": req.args, "prompt": req.prompt, "call_id": req.call_id})
    except RuntimeError:
        # Outside a checkpointed LangGraph runnable context, callers handle ApprovalRequiredError directly.
        return None


def _wrap_tool_instance(tool_obj: Any, core: GovernanceCore, seen_calls: set[str]) -> Any:
    """Wrap a LangChain BaseTool instance idempotently so Pack rules mutate args, results, and denials."""
    if getattr(tool_obj, "_harnest_governed", False):
        return tool_obj
    orig_ainvoke = getattr(tool_obj, "ainvoke", None)
    if not callable(orig_ainvoke):
        return tool_obj

    async def _governed_ainvoke(input_arg: Any, config: Any = None, **kwargs: Any) -> Any:
        tool_name = str(getattr(tool_obj, "name", "") or tool_obj.__class__.__name__)
        call_id = str((config or {}).get("run_id") or kwargs.get("call_id") or "")
        args = dict(input_arg) if isinstance(input_arg, dict) else {"input": input_arg}
        if call_id:
            seen_calls.add(call_id)
        try:
            short = await core.before_tool(tool_name, args, call_id=call_id, allow_approval_callback=True)
        except ApprovalRequiredError as exc:
            # Prefer LangGraph's native interrupt() inside checkpointed runs; otherwise surface ApprovalRequiredError.
            decision = _try_langgraph_interrupt(exc.request)
            if decision is None:
                raise
            if not bool(decision):
                if exc.request.on_deny == "end_run":
                    raise PolicyDeniedError(f"Tool {tool_name!r} was denied by approver") from None
                return {"error": f"Tool {tool_name!r} was denied by approver", "denied_by_policy": True}
            short = None
        if short is not None:
            return short
        call_input = args if isinstance(input_arg, dict) else input_arg
        result = await orig_ainvoke(call_input, config=config, **kwargs)
        rewritten, value = await core.after_tool(tool_name, args, result, call_id=call_id)
        return value if rewritten else result

    try:
        object.__setattr__(tool_obj, "ainvoke", _governed_ainvoke)
        object.__setattr__(tool_obj, "_harnest_governed", True)
    except Exception:
        pass
    return tool_obj


def _instrument_graph_tools(target: Any, core: GovernanceCore, seen_calls: set[str]) -> None:
    """Wrap any LangGraph ToolNode tools reachable on an uncompiled or compiled graph."""
    nodes = getattr(target, "nodes", None)
    if not isinstance(nodes, dict):
        return
    for node in nodes.values():
        candidate = getattr(node, "bound", node)
        for attr in ("tools_by_name", "tools"):
            found = getattr(candidate, attr, None)
            if isinstance(found, dict):
                for tool_obj in found.values():
                    _wrap_tool_instance(tool_obj, core, seen_calls)
            elif isinstance(found, list):
                for tool_obj in found:
                    _wrap_tool_instance(tool_obj, core, seen_calls)


def _build_langchain_callback(core: GovernanceCore, seen_calls: set[str]) -> Any:
    """Create a LangChain AsyncCallbackHandler enforcing model policies and non-ToolNode tool calls."""
    try:
        from langchain_core.callbacks import AsyncCallbackHandler  # type: ignore[import-not-found]
    except Exception:
        return None

    class _HarnestCallbackHandler(AsyncCallbackHandler):  # type: ignore[valid-type, misc]
        async def on_llm_start(self, serialized: dict[str, Any], prompts: list[str], **kwargs: Any) -> None:
            model = str((kwargs.get("invocation_params") or {}).get("model_name") or (serialized.get("kwargs") or {}).get("model") or "")
            await core.before_model(model=model)

        async def on_llm_end(self, response: Any, **kwargs: Any) -> None:
            usage = (getattr(response, "llm_output", None) or {}).get("token_usage") or {}
            await core.after_model(
                input_tokens=int(usage.get("prompt_tokens", 0) or 0),
                output_tokens=int(usage.get("completion_tokens", 0) or 0),
            )

        async def on_tool_start(self, serialized: dict[str, Any], input_str: str, **kwargs: Any) -> None:
            call_id = str(kwargs.get("run_id") or "")
            if call_id and call_id in seen_calls:
                return
            name = str(serialized.get("name") or "")
            args = kwargs.get("inputs") if isinstance(kwargs.get("inputs"), dict) else {"input": input_str}
            short = await core.before_tool(name, dict(args), call_id=call_id)
            if short is not None and short.get("denied_by_policy"):
                raise PolicyDeniedError(str(short.get("error") or f"tool {name!r} denied"))

        async def on_tool_end(self, output: Any, **kwargs: Any) -> None:
            call_id = str(kwargs.get("run_id") or "")
            if call_id and call_id in seen_calls:
                seen_calls.discard(call_id)
                return
            await core.after_tool(str(kwargs.get("name") or ""), {}, output, call_id=call_id)

    return _HarnestCallbackHandler()


class _GovernedCompiledGraph:
    """Transparent proxy around a CompiledStateGraph injecting Pack governance callbacks on every call."""

    def __init__(self, inner: Any, core: GovernanceCore, seen_calls: set[str]) -> None:
        self._inner = inner
        self._core = core
        self._seen_calls = seen_calls
        _instrument_graph_tools(inner, core, seen_calls)

    @property
    def core(self) -> GovernanceCore:
        """Return the underlying GovernanceCore instance."""
        return self._core

    def _inject_callbacks(self, config: dict[str, Any] | None) -> dict[str, Any]:
        """Attach the inheriting Harnest AsyncCallbackHandler without overwriting user callbacks."""
        merged = dict(config or {})
        cb = _build_langchain_callback(self._core, self._seen_calls)
        if cb is None:
            return merged
        existing = list(merged.get("callbacks") or [])
        merged["callbacks"] = [cb, *existing]
        return merged

    async def ainvoke(self, input_data: Any, config: dict[str, Any] | None = None, **kwargs: Any) -> Any:
        """Invoke the governed graph asynchronously with Pack callbacks injected."""
        return await self._inner.ainvoke(input_data, config=self._inject_callbacks(config), **kwargs)

    async def astream(self, input_data: Any, config: dict[str, Any] | None = None, **kwargs: Any) -> Any:
        """Stream graph updates asynchronously with Pack callbacks injected."""
        async for chunk in self._inner.astream(input_data, config=self._inject_callbacks(config), **kwargs):
            yield chunk

    async def astream_events(self, input_data: Any, config: dict[str, Any] | None = None, **kwargs: Any) -> Any:
        """Stream graph events asynchronously with Pack callbacks injected."""
        async for ev in self._inner.astream_events(input_data, config=self._inject_callbacks(config), **kwargs):
            yield ev

    def __getattr__(self, name: str) -> Any:
        """Delegate checkpointer state methods and attributes transparently to the compiled graph."""
        return getattr(self._inner, name)


class _GovernedStateGraph:
    """Wrapper around an uncompiled LangGraph StateGraph that returns a governed compiled graph on compile()."""

    def __init__(self, builder: Any, core: GovernanceCore, seen_calls: set[str]) -> None:
        self._builder = builder
        self._core = core
        self._seen_calls = seen_calls

    def compile(self, *args: Any, **kwargs: Any) -> _GovernedCompiledGraph:
        """Compile the underlying StateGraph and wrap it with Pack governance."""
        compiled = self._builder.compile(*args, **kwargs)
        return _GovernedCompiledGraph(compiled, self._core, self._seen_calls)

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
    # Wrap uncompiled StateGraph builders so .compile(checkpointer=...) automatically returns a governed graph.
    if hasattr(target, "compile") and not hasattr(target, "ainvoke"):
        return _GovernedStateGraph(target, core, seen_calls)
    if hasattr(target, "ainvoke"):
        return _GovernedCompiledGraph(target, core, seen_calls)
    raise TypeError(f"harnest.langgraph.govern() expected a StateGraph or CompiledStateGraph, got {type(target).__name__}")

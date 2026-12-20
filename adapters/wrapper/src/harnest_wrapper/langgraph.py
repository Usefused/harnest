"""Thin LangGraph shim delegating LangChain async callbacks and graph runs to GovernanceCore."""

from __future__ import annotations

from typing import Any

from .governance import BaseGovernanceWrapper, EmitFn, GovernanceCore
from .protocol import PolicyDeniedError


def _build_langchain_callback(core: GovernanceCore) -> Any:
    """Create a LangChain AsyncCallbackHandler bridging LLM/tool events when langchain_core is installed."""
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
            name = str(serialized.get("name") or "")
            args = kwargs.get("inputs") if isinstance(kwargs.get("inputs"), dict) else {"input": input_str}
            short = await core.before_tool(name, dict(args), call_id=str(kwargs.get("run_id") or ""))
            # Convert tell_model denial dicts into raised errors inside passive LangChain callbacks.
            if short is not None and short.get("denied_by_policy"):
                raise PolicyDeniedError(str(short.get("error") or f"tool {name!r} denied"))

        async def on_tool_end(self, output: Any, **kwargs: Any) -> None:
            await core.after_tool(str(kwargs.get("name") or ""), {}, output, call_id=str(kwargs.get("run_id") or ""))

    return _HarnestCallbackHandler()


def _extract_graph_text(result: Any) -> str:
    """Extract display text from a string, dict, or messages list returned by LangGraph."""
    if isinstance(result, str):
        return result
    if isinstance(result, dict):
        if isinstance(result.get("text"), str):
            return result["text"]
        msgs = result.get("messages")
        if isinstance(msgs, list) and msgs:
            last = msgs[-1]
            return str(last.get("content", "")) if isinstance(last, dict) else str(getattr(last, "content", ""))
    return str(result) if result is not None else ""


class LangGraphGovernanceWrapper(BaseGovernanceWrapper):
    """Wraps a LangGraph StateGraph, compiled graph, or duck target under GovernanceCore."""

    framework = "langgraph"
    supports_reasoning = False

    async def _run_target(self, payload: dict[str, Any], core: GovernanceCore, emit: EmitFn) -> dict[str, Any]:
        """Compile StateGraph targets if needed and invoke with governance callbacks attached."""
        target = self._target.compile() if hasattr(self._target, "compile") and not hasattr(self._target, "ainvoke") else self._target
        if not (hasattr(target, "ainvoke") and not hasattr(target, "run_turn")):
            return await self._run_duck_target(payload, core, emit)
        config: dict[str, Any] = {"configurable": {"thread_id": str(payload.get("session_id") or "default")}}
        cb = _build_langchain_callback(core)
        if cb is not None:
            config["callbacks"] = [cb]
        graph_input = payload.get("input")
        if isinstance(graph_input, str):
            graph_input = {"messages": [{"role": "user", "content": graph_input}]}
        result = await target.ainvoke(graph_input, config=config)
        text = _extract_graph_text(result)
        if text:
            await emit({"type": "message.delta", "text": text})
        return {"text": text, "result": result}

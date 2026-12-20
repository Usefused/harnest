"""Thin Google ADK shim delegating native plugin callbacks to GovernanceCore."""

from __future__ import annotations

from typing import Any

from .governance import BaseGovernanceWrapper, EmitFn, GovernanceCore


def _try_import_adk() -> tuple[Any, Any, Any, Any, Any]:
    """Lazily import google.adk classes so tests run without google-adk installed."""
    try:
        from google.adk.agents import BaseAgent
        from google.adk.apps import App
        from google.adk.runners import Runner
        from google.adk.sessions import InMemorySessionService
        try:
            from google.adk.plugins import BasePlugin
        except Exception:
            BasePlugin = object
        return BaseAgent, App, Runner, InMemorySessionService, BasePlugin
    except Exception:
        return None, None, None, None, object


def _extract_adk_tools(llm_request: Any) -> list[str]:
    """Extract declared tool names from an ADK LlmRequest object."""
    tools = getattr(llm_request, "tools_dict", None)
    if isinstance(tools, dict):
        return list(tools.keys())
    raw = getattr(llm_request, "tools", None)
    return [getattr(t, "name", str(t)) for t in raw] if isinstance(raw, list) else []


def _extract_adk_text(llm_response: Any) -> str:
    """Concatenate text parts from an ADK event or LlmResponse."""
    parts = getattr(getattr(llm_response, "content", None), "parts", None)
    if not parts:
        return str(getattr(llm_response, "text", "") or "")
    return "".join(str(getattr(p, "text", "") or "") for p in parts)


class HarnestGovernancePlugin:
    """ADK callback adapter forwarding before/after tool and model hooks to GovernanceCore."""

    def __init__(self, core: GovernanceCore) -> None:
        self.name = "harnest_governance"
        self._core = core

    async def before_tool_callback(
        self, *, tool: Any, tool_args: dict[str, Any], tool_context: Any = None
    ) -> dict[str, Any] | None:
        """Delegate native ADK tool pre-checks to GovernanceCore."""
        name = getattr(tool, "name", str(tool))
        call_id = str(getattr(tool_context, "function_call_id", "") or "")
        return await self._core.before_tool(name, tool_args, call_id=call_id)

    async def after_tool_callback(
        self, *, tool: Any, tool_args: dict[str, Any], tool_context: Any = None, tool_response: Any = None
    ) -> Any:
        """Delegate native ADK tool post-checks and return rewritten output only when modified."""
        name = getattr(tool, "name", str(tool))
        call_id = str(getattr(tool_context, "function_call_id", "") or "")
        rewritten, value = await self._core.after_tool(name, tool_args, tool_response, call_id=call_id)
        return value if rewritten else None

    async def before_model_callback(self, *, callback_context: Any = None, llm_request: Any = None) -> Any:
        """Delegate native ADK model allowlist and budget checks to GovernanceCore."""
        await self._core.before_model(
            provider=str(getattr(llm_request, "provider", "") or ""),
            model=str(getattr(llm_request, "model", "") or ""),
            tools=_extract_adk_tools(llm_request),
        )
        return None

    async def after_model_callback(self, *, callback_context: Any = None, llm_response: Any = None) -> Any:
        """Extract ADK token usage metadata and delegate post-model checks to GovernanceCore."""
        usage = getattr(llm_response, "usage_metadata", None)
        return await self._core.after_model(
            input_tokens=int(getattr(usage, "prompt_token_count", 0) or 0),
            output_tokens=int(getattr(usage, "candidates_token_count", 0) or 0),
            text=_extract_adk_text(llm_response),
        )


def _as_real_adk_plugin(plugin: HarnestGovernancePlugin, base_plugin_cls: Any) -> Any:
    """Subclass google.adk.plugins.BasePlugin when available so ADK Runner accepts the hook plugin."""
    if base_plugin_cls is object:
        return plugin

    class _ADKPluginAdapter(base_plugin_cls):  # type: ignore[valid-type, misc]
        def __init__(self) -> None:
            super().__init__(name="harnest_governance")

        async def before_tool_callback(self, **kwargs: Any) -> Any:
            return await plugin.before_tool_callback(**kwargs)

        async def after_tool_callback(self, **kwargs: Any) -> Any:
            return await plugin.after_tool_callback(**kwargs)

        async def before_model_callback(self, **kwargs: Any) -> Any:
            return await plugin.before_model_callback(**kwargs)

        async def after_model_callback(self, **kwargs: Any) -> Any:
            return await plugin.after_model_callback(**kwargs)

    return _ADKPluginAdapter()


class ADKGovernanceWrapper(BaseGovernanceWrapper):
    """Wraps a Google ADK App, BaseAgent, Runner, or duck target under GovernanceCore."""

    framework = "adk"
    supports_reasoning = True

    async def _run_target(self, payload: dict[str, Any], core: GovernanceCore, emit: EmitFn) -> dict[str, Any]:
        """Run a real ADK Runner/App/BaseAgent with HarnestGovernancePlugin or fall back to duck targets."""
        plugin = HarnestGovernancePlugin(core)
        base_agent, app_cls, runner_cls, sess_cls, base_plugin = _try_import_adk()
        is_real = (
            (runner_cls is not None and isinstance(self._target, runner_cls))
            or (app_cls is not None and isinstance(self._target, app_cls))
            or (base_agent is not None and isinstance(self._target, base_agent))
        )
        if not is_real:
            return await self._run_duck_target(payload, plugin, emit)
        adk_plugin = _as_real_adk_plugin(plugin, base_plugin)
        if isinstance(self._target, runner_cls):
            plugins = list(getattr(self._target, "plugins", None) or []) + [adk_plugin]
            runner = self._target.model_copy(update={"plugins": plugins}) if hasattr(self._target, "model_copy") else self._target
        else:
            key = "app" if isinstance(self._target, app_cls) else "agent"
            runner = runner_cls(app_name=self._name, session_service=sess_cls(), plugins=[adk_plugin], **{key: self._target})
        from google.genai import types as genai_types  # type: ignore[import-not-found]

        msg = genai_types.Content(role="user", parts=[genai_types.Part(text=str(payload.get("input")))])
        user_id = str(((payload.get("ctx") or {}).get("principal") or {}).get("user_id") or "user")
        final_text = ""
        async for ev in runner.run_async(user_id=user_id, session_id=str(payload.get("session_id") or "default"), new_message=msg):
            txt = _extract_adk_text(ev)
            if txt:
                final_text = txt
                await emit({"type": "message.delta", "text": txt})
        return {"text": final_text}

"""Drop-in Google ADK governance powered by `harnest sidecar` (lazy-imported only when used)."""

from __future__ import annotations

import functools
import os
from types import SimpleNamespace
from typing import Any

from .governance import ApprovalHandler, ApprovalRequiredError, GovernanceCore, PolicyDeniedError
from .sidecar import SidecarClient

try:
    from google.adk.plugins import BasePlugin as _ADKBasePlugin
except Exception:
    # Keep module importable even when optional google-adk is absent.
    _ADKBasePlugin = object  # type: ignore[assignment, misc]


@functools.lru_cache(maxsize=1)
def _load_adk() -> SimpleNamespace | None:
    """Import and cache google-adk and google-genai symbols once when installed."""
    try:
        from google.adk.agents import BaseAgent
        from google.adk.apps import App
        from google.adk.models import LlmResponse
        from google.adk.runners import Runner
        from google.adk.tools import BaseTool
        from google.genai import types as genai_types

        return SimpleNamespace(
            BaseAgent=BaseAgent,
            App=App,
            Runner=Runner,
            LlmResponse=LlmResponse,
            BaseTool=BaseTool,
            genai_types=genai_types,
        )
    except Exception:
        return None


def _unwrap_control_exception(exc: BaseException) -> ApprovalRequiredError | PolicyDeniedError | None:
    """Recover ApprovalRequiredError or PolicyDeniedError from ADK PluginManager RuntimeError cause chains."""
    seen: set[int] = set()
    cur: BaseException | None = exc
    while cur is not None and id(cur) not in seen:
        seen.add(id(cur))
        if isinstance(cur, (ApprovalRequiredError, PolicyDeniedError)):
            return cur
        cur = cur.__cause__ or cur.__context__
    return None


def _extract_adk_tools(llm_request: Any) -> list[str]:
    """Extract declared tool names from an ADK LlmRequest or duck request object."""
    tools = getattr(llm_request, "tools_dict", None)
    if isinstance(tools, dict):
        return list(tools.keys())
    raw = getattr(llm_request, "tools", None)
    return [getattr(t, "name", str(t)) for t in raw] if isinstance(raw, list) else []


def _extract_adk_text(llm_response: Any) -> str:
    """Concatenate non-thought assistant text parts from an ADK Event or LlmResponse."""
    parts = getattr(getattr(llm_response, "content", None), "parts", None)
    if not parts:
        return str(getattr(llm_response, "text", "") or "")
    return "".join(
        str(p.text)
        for p in parts
        # Exclude model thought parts from visible text sent to after_model hooks.
        if getattr(p, "text", None) and not bool(getattr(p, "thought", False))
    )


def _apply_before_model_policy(llm_request: Any, reply: dict[str, Any], adk: SimpleNamespace | None) -> None:
    """Apply model_override, hide_tools, and system_directives returned by policy.before_model."""
    override = str(reply.get("model_override") or "").strip()
    if override:
        llm_request.model = override

    hidden = {str(name) for name in (reply.get("hide_tools") or []) if name}
    cfg = getattr(llm_request, "config", None)
    # Strip hidden FunctionDeclarations from config.tools while keeping tools_dict intact so hallucinated
    # calls still hit before_tool_callback for structured policy denial instead of crashing ADK.
    if hidden and isinstance(getattr(cfg, "tools", None), list):
        kept: list[Any] = []
        for entry in cfg.tools:
            decls = getattr(entry, "function_declarations", None)
            if decls is None:
                kept.append(entry)
                continue
            entry.function_declarations = [fd for fd in decls if getattr(fd, "name", "") not in hidden]
            if entry.function_declarations:
                kept.append(entry)
        cfg.tools = kept

    directives = [str(d).strip() for d in (reply.get("system_directives") or []) if str(d).strip()]
    if not directives:
        return
    sys_inst = getattr(cfg, "system_instruction", None) if cfg is not None else None
    if hasattr(llm_request, "append_instructions") and (sys_inst is None or isinstance(sys_inst, str)):
        llm_request.append_instructions(directives)
    elif hasattr(sys_inst, "parts") and isinstance(sys_inst.parts, list):
        joined = "\n\n".join(directives)
        sys_inst.parts.append(adk.genai_types.Part(text=joined) if adk else joined)
    elif cfg is not None and hasattr(cfg, "system_instruction"):
        joined = "\n\n".join(directives)
        cfg.system_instruction = f"{sys_inst}\n\n{joined}" if sys_inst else joined


def _build_pack_proxy_tools(tool_specs: list[dict[str, Any]], core: GovernanceCore, adk: SimpleNamespace) -> list[Any]:
    """Create ADK BaseTool proxies forwarding invocations to Fused Pack tools over pack.tool_call."""

    class _PackProxyTool(adk.BaseTool):  # type: ignore[valid-type, misc]
        def __init__(self, spec: dict[str, Any]) -> None:
            super().__init__(name=str(spec["name"]).strip(), description=str(spec.get("description") or ""))
            self._schema = spec.get("input_schema") if isinstance(spec.get("input_schema"), dict) else None

        def _get_declaration(self) -> Any:
            kw: dict[str, Any] = {"name": self.name, "description": self.description}
            if self._schema:
                kw["parameters_json_schema"] = self._schema
            return adk.genai_types.FunctionDeclaration(**kw)

        async def run_async(self, *, args: dict[str, Any], tool_context: Any) -> dict[str, Any]:
            call_id = str(getattr(tool_context, "function_call_id", "") or "")
            out = await core.call_pack_tool(self.name, dict(args or {}), call_id=call_id)
            return out if isinstance(out, dict) else {"result": out}

    return [_PackProxyTool(s) for s in tool_specs if isinstance(s, dict) and str(s.get("name") or "").strip()]


class HarnestPlugin(_ADKBasePlugin):  # type: ignore[valid-type, misc]
    """ADK BasePlugin enforcing Fused Pack policies over `harnest sidecar` ahead of user plugins."""

    def __init__(self, core: GovernanceCore, *, real_adk: bool = True, expose_pack_tools: bool = True) -> None:
        if _ADKBasePlugin is not object:
            super().__init__(name="harnest_governance")
        else:
            self.name = "harnest_governance"
        self._core = core
        self._real_adk = real_adk
        self._expose_pack_tools = expose_pack_tools
        self._pack_tools_attached = False

    @property
    def core(self) -> GovernanceCore:
        """Return the underlying GovernanceCore instance."""
        return self._core

    async def before_tool_callback(
        self, *, tool: Any, tool_args: dict[str, Any], tool_context: Any = None
    ) -> dict[str, Any] | None:
        """Evaluate policy.before_tool ahead of user ADK plugins and tool execution."""
        call_id = str(getattr(tool_context, "function_call_id", "") or "")
        return await self._core.before_tool(getattr(tool, "name", str(tool)), tool_args, call_id=call_id)

    async def after_tool_callback(
        self,
        *,
        tool: Any,
        tool_args: dict[str, Any],
        tool_context: Any = None,
        result: Any = None,
        tool_response: Any = None,
    ) -> Any:
        """Evaluate policy.after_tool, supporting both ADK 2.x 'result' and legacy 'tool_response' kwargs."""
        call_id = str(getattr(tool_context, "function_call_id", "") or "")
        raw = result if result is not None else tool_response
        rewritten, value = await self._core.after_tool(getattr(tool, "name", str(tool)), tool_args, raw, call_id=call_id)
        if not rewritten:
            return None
        # Mutate ADK dict results in place and return None so user plugins and LlmAgent after_tool_callbacks still execute on the redacted payload.
        if self._real_adk and isinstance(raw, dict) and isinstance(value, dict):
            raw.clear()
            raw.update(value)
            return None
        # ADK 2.x expects dict payloads from after_tool_callback when replacing non-dict values.
        if self._real_adk and not isinstance(value, dict):
            return {"result": value}
        return value

    async def before_model_callback(self, *, callback_context: Any = None, llm_request: Any = None) -> Any:
        """Evaluate policy.before_model and apply model_override, hide_tools, and system_directives."""
        if self._expose_pack_tools and not self._pack_tools_attached:
            await self._attach_pack_tools_if_supported(callback_context)
        reply = await self._core.before_model(
            provider=str(getattr(llm_request, "provider", "") or ""),
            model=str(getattr(llm_request, "model", "") or ""),
            tools=_extract_adk_tools(llm_request),
        )
        if llm_request is not None and isinstance(reply, dict):
            _apply_before_model_policy(llm_request, reply, _load_adk() if self._real_adk else None)
        return None

    async def after_model_callback(self, *, callback_context: Any = None, llm_response: Any = None) -> Any:
        """Report token usage and text to policy.after_model and return rewritten LlmResponse when modified."""
        usage = getattr(llm_response, "usage_metadata", None)
        rewritten = await self._core.after_model(
            model=str(getattr(llm_response, "model_version", "") or ""),
            input_tokens=int(getattr(usage, "prompt_token_count", 0) or 0),
            output_tokens=int(getattr(usage, "candidates_token_count", 0) or 0),
            text=_extract_adk_text(llm_response),
        )
        if not rewritten:
            return None
        adk = _load_adk() if self._real_adk else None
        if adk is not None and isinstance(llm_response, adk.LlmResponse):
            return adk.LlmResponse(
                content=adk.genai_types.Content(role="model", parts=[adk.genai_types.Part(text=rewritten)]),
                model_version=getattr(llm_response, "model_version", None),
                usage_metadata=usage,
            )
        return rewritten

    async def _attach_pack_tools_if_supported(self, callback_context: Any) -> None:
        """Lazily attach Pack-contributed BaseTool proxies once on the first model call."""
        self._pack_tools_attached = True
        adk = _load_adk() if self._real_adk else None
        if adk is None or callback_context is None:
            return
        specs = await self._core.list_pack_tools()
        if not specs:
            return
        proxies = _build_pack_proxy_tools(specs, self._core, adk)
        inv = getattr(callback_context, "_invocation_context", None)
        agent = getattr(inv, "agent", None) if inv is not None else None
        if agent is not None and hasattr(agent, "tools") and isinstance(agent.tools, list):
            existing = {getattr(t, "name", getattr(t, "__name__", "")) for t in agent.tools}
            agent.tools.extend([p for p in proxies if p.name not in existing])


def _lock_plugin_first(plugin_manager: Any, plugin: HarnestPlugin) -> None:
    """Keep HarnestPlugin pinned at index 0 even if user code calls register_plugin() later."""
    plugins = list(getattr(plugin_manager, "plugins", None) or [])
    filtered = [p for p in plugins if getattr(p, "name", "") != plugin.name]
    ordered = [plugin, *filtered]
    if hasattr(plugin_manager, "plugins"):
        plugin_manager.plugins = ordered
    orig_register = getattr(plugin_manager, "register_plugin", None)
    if callable(orig_register) and not getattr(orig_register, "_harnest_locked", False):
        def _locked_register(new_plugin: Any, *args: Any, **kwargs: Any) -> Any:
            out = orig_register(new_plugin, *args, **kwargs)
            cur = list(getattr(plugin_manager, "plugins", None) or [])
            others = [p for p in cur if getattr(p, "name", "") != plugin.name]
            plugin_manager.plugins = [plugin, *others]
            return out

        _locked_register._harnest_locked = True  # type: ignore[attr-defined]
        plugin_manager.register_plugin = _locked_register


def _wrap_runner_run_async(runner: Any) -> None:
    """Unwrap ApprovalRequiredError and PolicyDeniedError from ADK PluginManager RuntimeError chains."""
    orig_run_async = getattr(runner, "run_async", None)
    if not callable(orig_run_async) or getattr(orig_run_async, "_harnest_unwrapped", False):
        return

    async def _governed_run_async(*args: Any, **kwargs: Any) -> Any:
        try:
            async for ev in orig_run_async(*args, **kwargs):
                yield ev
        except Exception as exc:
            ctrl = _unwrap_control_exception(exc)
            if ctrl is not None:
                raise ctrl from None
            raise

    _governed_run_async._harnest_unwrapped = True  # type: ignore[attr-defined]
    runner.run_async = _governed_run_async


def govern(
    target: Any,
    *,
    pack: str | os.PathLike[str] | list[str | os.PathLike[str]] | None = None,
    approval_handler: ApprovalHandler | None = None,
    expose_pack_tools: bool = True,
    binary: str | None = None,
) -> Any:
    """Attach Fused Pack governance via `harnest sidecar` to an ADK App, Runner, or BaseAgent."""
    adk = _load_adk()
    client = SidecarClient(pack=pack, binary=binary)
    agent_name = str(getattr(target, "name", "") or getattr(target, "app_name", "") or "adk-app")
    core = GovernanceCore(client, framework="adk", agent_name=agent_name, approval_handler=approval_handler)
    is_real = adk is not None and isinstance(target, (adk.App, adk.Runner, adk.BaseAgent))
    plugin = HarnestPlugin(core, real_adk=is_real, expose_pack_tools=expose_pack_tools)

    # Primary path: govern an ADK App in place by pinning HarnestPlugin at plugins[0].
    if adk is not None and isinstance(target, adk.App):
        existing = [p for p in (getattr(target, "plugins", None) or []) if getattr(p, "name", "") != plugin.name]
        target.plugins = [plugin, *existing]
        return target

    # Convenience path: govern an existing Runner by pinning plugins[0] and unwrapping control exceptions.
    if adk is not None and isinstance(target, adk.Runner):
        pm = getattr(target, "plugin_manager", None)
        if pm is not None:
            _lock_plugin_first(pm, plugin)
        _wrap_runner_run_async(target)
        return target

    # Convenience path: promote a bare BaseAgent / LlmAgent into a governed App.
    if adk is not None and isinstance(target, adk.BaseAgent):
        return adk.App(name=agent_name, root_agent=target, plugins=[plugin])

    # Duck-typed targets with a plugins list (useful in unit tests without google-adk).
    if hasattr(target, "plugins") and isinstance(target.plugins, list):
        existing = [p for p in target.plugins if getattr(p, "name", "") != plugin.name]
        target.plugins = [plugin, *existing]
        return target

    raise TypeError(f"harnest.adk.govern() expected an ADK App, Runner, or BaseAgent, got {type(target).__name__}")

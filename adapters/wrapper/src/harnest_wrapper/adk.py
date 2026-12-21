"""Google ADK governance shim bridging native BasePlugin hooks, sessions, and proxy tools to GovernanceCore."""

from __future__ import annotations

import functools
from types import SimpleNamespace
from typing import Any

from .governance import BaseGovernanceWrapper, EmitFn, GovernanceCore
from .protocol import PolicyDeniedError, SuspendLoop

try:
    from google.adk.plugins import BasePlugin as _ADKBasePlugin
except Exception:
    # Fall back to plain object so HarnestGovernancePlugin remains usable without google-adk installed.
    _ADKBasePlugin = object  # type: ignore[assignment, misc]


@functools.lru_cache(maxsize=1)
def _load_adk() -> SimpleNamespace | None:
    """Import and cache google-adk and google-genai symbols once when installed."""
    try:
        from google.adk.agents import BaseAgent
        from google.adk.apps import App
        from google.adk.models import LlmResponse
        from google.adk.runners import Runner
        from google.adk.sessions import InMemorySessionService
        from google.adk.tools import BaseTool
        from google.genai import types as genai_types

        return SimpleNamespace(
            BaseAgent=BaseAgent,
            App=App,
            Runner=Runner,
            InMemorySessionService=InMemorySessionService,
            LlmResponse=LlmResponse,
            BaseTool=BaseTool,
            genai_types=genai_types,
        )
    except Exception:
        # Return None in non-ADK environments so duck-typed unit tests still execute.
        return None


def _unwrap_control_exception(exc: BaseException) -> SuspendLoop | PolicyDeniedError | None:
    """Recover SuspendLoop or PolicyDeniedError from ADK PluginManager's RuntimeError cause chain."""
    seen: set[int] = set()
    cur: BaseException | None = exc
    while cur is not None and id(cur) not in seen:
        seen.add(id(cur))
        # Preserve LoopProtocol control-flow exceptions wrapped by ADK callback execution.
        if isinstance(cur, (SuspendLoop, PolicyDeniedError)):
            return cur
        cur = cur.__cause__ or cur.__context__
    return None


def _extract_adk_tools(llm_request: Any) -> list[str]:
    """Extract declared tool names from an ADK LlmRequest or duck request object."""
    tools = getattr(llm_request, "tools_dict", None)
    # Real ADK LlmRequest indexes tools by name in tools_dict.
    if isinstance(tools, dict):
        return list(tools.keys())
    raw = getattr(llm_request, "tools", None)
    return [getattr(t, "name", str(t)) for t in raw] if isinstance(raw, list) else []


def _extract_adk_text(llm_response: Any) -> str:
    """Concatenate non-thought assistant text parts from an ADK Event or LlmResponse."""
    parts = getattr(getattr(llm_response, "content", None), "parts", None)
    # Fall back to .text for duck-typed response stubs without content.parts.
    if not parts:
        return str(getattr(llm_response, "text", "") or "")
    return "".join(
        str(p.text)
        for p in parts
        # Exclude thought parts so model reasoning never leaks into final assistant text.
        if getattr(p, "text", None) and not bool(getattr(p, "thought", False))
    )


def _apply_before_model_policy(llm_request: Any, reply: dict[str, Any], adk: SimpleNamespace | None) -> None:
    """Apply model_override, hide_tools, and system_directives returned by policy.before_model."""
    override = str(reply.get("model_override") or "").strip()
    # Route to the policy-selected model when an override is present.
    if override:
        llm_request.model = override

    hidden = {str(name) for name in (reply.get("hide_tools") or []) if name}
    cfg = getattr(llm_request, "config", None)
    # Strip hidden FunctionDeclarations from config.tools while keeping tools_dict intact so hallucinated
    # calls still reach before_tool_callback for structured policy denial instead of crashing ADK.
    if hidden and isinstance(getattr(cfg, "tools", None), list):
        kept: list[Any] = []
        for entry in cfg.tools:
            decls = getattr(entry, "function_declarations", None)
            if decls is None:
                kept.append(entry)
                continue
            entry.function_declarations = [fd for fd in decls if getattr(fd, "name", "") not in hidden]
            # Drop function-only tool containers once all of their declarations are hidden.
            if entry.function_declarations:
                kept.append(entry)
        cfg.tools = kept

    directives = [str(d).strip() for d in (reply.get("system_directives") or []) if str(d).strip()]
    if not directives:
        return
    sys_inst = getattr(cfg, "system_instruction", None) if cfg is not None else None
    # Prefer ADK's built-in append_instructions when system_instruction is empty or plain string.
    if hasattr(llm_request, "append_instructions") and (sys_inst is None or isinstance(sys_inst, str)):
        llm_request.append_instructions(directives)
    elif hasattr(sys_inst, "parts") and isinstance(sys_inst.parts, list):
        joined = "\n\n".join(directives)
        sys_inst.parts.append(adk.genai_types.Part(text=joined) if adk else joined)
    elif cfg is not None and hasattr(cfg, "system_instruction"):
        joined = "\n\n".join(directives)
        cfg.system_instruction = f"{sys_inst}\n\n{joined}" if sys_inst else joined


def _build_proxy_tools(tool_specs: list[Any], client: Any, adk: SimpleNamespace) -> list[Any]:
    """Create ADK BaseTool proxies that route Fused-owned tool calls back over reverse tool.call."""

    class _ADKProxyTool(adk.BaseTool):  # type: ignore[valid-type, misc]
        """ADK BaseTool forwarding invocations to a Fused-owned tool over LoopProtocol reverse RPC."""

        def __init__(self, spec: dict[str, Any]) -> None:
            super().__init__(name=str(spec["name"]).strip(), description=str(spec.get("description") or ""))
            self._schema = spec.get("input_schema") if isinstance(spec.get("input_schema"), dict) else None

        def _get_declaration(self) -> Any:
            """Expose the Fused tool JSON Schema as a google.genai FunctionDeclaration."""
            kw: dict[str, Any] = {"name": self.name, "description": self.description}
            # Attach parameters_json_schema only when the Fused tool declared an input object schema.
            if self._schema:
                kw["parameters_json_schema"] = self._schema
            return adk.genai_types.FunctionDeclaration(**kw)

        async def run_async(self, *, args: dict[str, Any], tool_context: Any) -> dict[str, Any]:
            """Execute the Fused tool via reverse tool.call and normalize scalars into an ADK response dict."""
            call_id = str(getattr(tool_context, "function_call_id", "") or "")
            out = await client.call_tool(name=self.name, input=dict(args or {}), call_id=call_id)
            return out if isinstance(out, dict) else {"result": out}

    # Build proxies only for well-formed tool specs with a non-empty name.
    return [_ADKProxyTool(s) for s in tool_specs if isinstance(s, dict) and str(s.get("name") or "").strip()]


def _clone_agent_with_tools(agent: Any, proxy_tools: list[Any]) -> Any:
    """Return a shallow copy of an ADK agent with non-duplicate Fused proxy tools appended."""
    # Leave non-tool agents or empty proxy lists untouched so user globals are never mutated.
    if not proxy_tools or not hasattr(agent, "tools") or not hasattr(agent, "model_copy"):
        return agent
    existing = list(getattr(agent, "tools", None) or [])
    seen = {getattr(t, "name", getattr(t, "__name__", "")) for t in existing}
    extra = [t for t in proxy_tools if t.name not in seen]
    return agent.model_copy(update={"tools": [*existing, *extra]}) if extra else agent


class HarnestGovernancePlugin(_ADKBasePlugin):  # type: ignore[valid-type, misc]
    """ADK BasePlugin forwarding before/after tool and model callbacks directly to GovernanceCore."""

    def __init__(self, core: GovernanceCore, *, real_adk: bool = False) -> None:
        # Initialize ADK's BasePlugin when google-adk is present; otherwise set self.name directly.
        if _ADKBasePlugin is not object:
            super().__init__(name="harnest_governance")
        else:
            self.name = "harnest_governance"
        self._core = core
        self._real_adk = real_adk

    async def before_tool_callback(
        self, *, tool: Any, tool_args: dict[str, Any], tool_context: Any = None
    ) -> dict[str, Any] | None:
        """Delegate native ADK tool pre-checks to GovernanceCore."""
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
        """Delegate tool post-checks, accepting both ADK 2.x 'result' and legacy 'tool_response'."""
        call_id = str(getattr(tool_context, "function_call_id", "") or "")
        # Prefer ADK 2.x's 'result' keyword argument while preserving 'tool_response' for duck callers.
        raw = result if result is not None else tool_response
        rewritten, value = await self._core.after_tool(getattr(tool, "name", str(tool)), tool_args, raw, call_id=call_id)
        if not rewritten:
            return None
        # Real ADK FunctionResponse requires dict payloads, whereas duck callers expect raw values.
        if self._real_adk and not isinstance(value, dict):
            return {"result": value}
        return value

    async def before_model_callback(self, *, callback_context: Any = None, llm_request: Any = None) -> Any:
        """Check model allowlists/budgets and apply model_override, hide_tools, and system_directives."""
        reply = await self._core.before_model(
            provider=str(getattr(llm_request, "provider", "") or ""),
            model=str(getattr(llm_request, "model", "") or ""),
            tools=_extract_adk_tools(llm_request),
        )
        # Mutate the outbound LlmRequest in place when policy returned overrides or directives.
        if llm_request is not None and isinstance(reply, dict):
            _apply_before_model_policy(llm_request, reply, _load_adk() if self._real_adk else None)
        return None

    async def after_model_callback(self, *, callback_context: Any = None, llm_response: Any = None) -> Any:
        """Report token usage, run post-model checks, and wrap rewrites as LlmResponse for real ADK."""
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
        # Return a typed LlmResponse when running inside real ADK's BasePlugin pipeline.
        if adk is not None and isinstance(llm_response, adk.LlmResponse):
            return adk.LlmResponse(
                content=adk.genai_types.Content(role="model", parts=[adk.genai_types.Part(text=rewritten)]),
                model_version=getattr(llm_response, "model_version", None),
                usage_metadata=usage,
            )
        return rewritten


class ADKGovernanceWrapper(BaseGovernanceWrapper):
    """Wraps a Google ADK App, BaseAgent, Runner, or duck target under GovernanceCore with persistent sessions."""

    framework = "adk"
    supports_reasoning = True

    def __init__(self, target: Any, *, name: str = "") -> None:
        super().__init__(target, name=name)
        self._session_service: Any = None

    def _build_runner(self, adk: SimpleNamespace, plugin: HarnestGovernancePlugin, proxy_tools: list[Any]) -> tuple[Any, Any, str]:
        """Construct an isolated per-turn Runner, reusing persistent sessions without mutating user globals."""
        extra: dict[str, Any] = {}
        if isinstance(self._target, adk.Runner):
            base_app = getattr(self._target, "app", None)
            app_name = str(getattr(self._target, "app_name", "") or (base_app.name if base_app else self._name))
            raw_root = base_app.root_agent if base_app is not None else self._target.agent
            sessions = self._target.session_service
            extra = {
                k: getattr(self._target, k, None)
                for k in ("artifact_service", "memory_service", "credential_service")
            }
        elif isinstance(self._target, adk.App):
            base_app = self._target
            app_name = str(base_app.name or self._name)
            raw_root = base_app.root_agent
            sessions = self._ensure_session_service(adk)
        else:
            base_app = None
            app_name = self._name
            raw_root = self._target
            sessions = self._ensure_session_service(adk)

        root = _clone_agent_with_tools(raw_root, proxy_tools)
        existing = [p for p in (getattr(base_app, "plugins", None) or []) if getattr(p, "name", "") != plugin.name]
        # Register Fused governance first so early-exiting user plugins cannot bypass pack deny, approval, or redaction rules,
        # while returning None on allowed paths lets all user App plugins and LlmAgent callbacks run normally afterward.
        plugins = [plugin, *existing]
        # Attach plugins on a cloned App because ADK 2.x forbids passing both app= and plugins= to Runner.
        app = (
            base_app.model_copy(update={"root_agent": root, "plugins": plugins})
            if base_app is not None and hasattr(base_app, "model_copy")
            else adk.App.model_construct(name=app_name, root_agent=root, plugins=plugins)
        )
        return adk.Runner(app=app, app_name=app_name, session_service=sessions, **extra), sessions, app_name

    def _ensure_session_service(self, adk: SimpleNamespace) -> Any:
        """Lazily allocate one persistent InMemorySessionService so multi-turn memory survives across turns."""
        if self._session_service is None:
            self._session_service = adk.InMemorySessionService()
        return self._session_service

    async def _emit_adk_event(self, ev: Any, emit: EmitFn, state_delta: dict[str, Any]) -> tuple[str | None, bool]:
        """Translate one ADK Event into LoopProtocol tool, reasoning, message, and state.delta stream events."""
        chunks: list[str] = []
        for part in getattr(getattr(ev, "content", None), "parts", None) or []:
            fc = getattr(part, "function_call", None)
            if fc is not None:
                await emit({
                    "type": "tool.call",
                    "name": str(getattr(fc, "name", "") or ""),
                    "args": dict(getattr(fc, "args", None) or {}),
                    "call_id": str(getattr(fc, "id", "") or ""),
                })
            fr = getattr(part, "function_response", None)
            if fr is not None:
                await emit({
                    "type": "tool.result",
                    "name": str(getattr(fr, "name", "") or ""),
                    "result": getattr(fr, "response", None),
                    "call_id": str(getattr(fr, "id", "") or ""),
                })
            text = getattr(part, "text", None)
            if text:
                # Separate thought parts from assistant prose so OutputPolicy can govern thinking visibility.
                if bool(getattr(part, "thought", False)):
                    await emit({"type": "reasoning.delta", "text": str(text)})
                else:
                    chunks.append(str(text))
                    await emit({"type": "message.delta", "text": str(text)})
        delta = getattr(getattr(ev, "actions", None), "state_delta", None)
        if isinstance(delta, dict) and delta:
            state_delta.update(delta)
            await emit({"type": "state.delta", "delta": dict(delta)})
        return ("".join(chunks) if chunks else None), bool(getattr(ev, "partial", False))

    async def _run_target(self, payload: dict[str, Any], core: GovernanceCore, emit: EmitFn) -> dict[str, Any]:
        """Run a real ADK Runner/App/BaseAgent with HarnestGovernancePlugin or fall back to duck targets."""
        adk = _load_adk()
        is_real = adk is not None and isinstance(self._target, (adk.Runner, adk.App, adk.BaseAgent))
        plugin = HarnestGovernancePlugin(core, real_adk=is_real)
        # Use lightweight duck execution for callables and offline stubs when target is not a real ADK object.
        if not is_real or adk is None:
            return await self._run_duck_target(payload, plugin, emit)

        proxies = _build_proxy_tools(list(payload.get("tools") or []), core.client, adk)
        runner, sessions, app_name = self._build_runner(adk, plugin, proxies)
        user_id = str(((payload.get("ctx") or {}).get("principal") or {}).get("user_id") or "user")
        session_id = str(payload.get("session_id") or "default")
        # Seed the session once on first turn so subsequent turns retain conversation history and state.
        if await sessions.get_session(app_name=app_name, user_id=user_id, session_id=session_id) is None:
            init_state = dict(payload["state"]) if isinstance(payload.get("state"), dict) else {}
            await sessions.create_session(app_name=app_name, user_id=user_id, session_id=session_id, state=init_state)

        msg = adk.genai_types.Content(role="user", parts=[adk.genai_types.Part(text=str(payload.get("input", "")))])
        final_text = ""
        partials: list[str] = []
        state_delta: dict[str, Any] = {}
        inv_id = ""
        try:
            async for ev in runner.run_async(user_id=user_id, session_id=session_id, new_message=msg):
                inv_id = str(getattr(ev, "invocation_id", "") or inv_id)
                chunk, is_partial = await self._emit_adk_event(ev, emit, state_delta)
                if chunk is not None:
                    # Prefer final non-partial event text, keeping streaming chunks only as fallback.
                    if is_partial:
                        partials.append(chunk)
                    else:
                        final_text = chunk
        except Exception as exc:
            ctrl = _unwrap_control_exception(exc)
            if isinstance(ctrl, SuspendLoop):
                # Rewind the uncommitted invocation so resume_turn replays without dangling tool calls.
                if inv_id and hasattr(runner, "rewind_async"):
                    try:
                        await runner.rewind_async(
                            user_id=user_id, session_id=session_id, rewind_before_invocation_id=inv_id
                        )
                    except Exception:
                        pass
                raise ctrl from None
            if isinstance(ctrl, PolicyDeniedError):
                raise ctrl from None
            raise

        out: dict[str, Any] = {"text": final_text or "".join(partials)}
        if state_delta:
            out["state_delta"] = state_delta
        return out

"""Google ADK governance shim bridging native BasePlugin hooks, sessions, and proxy tools to GovernanceCore."""

from __future__ import annotations

from typing import Any, NamedTuple

from .governance import BaseGovernanceWrapper, EmitFn, GovernanceCore
from .protocol import PolicyDeniedError, SuspendLoop


class _ADKRuntime(NamedTuple):
    """Lazily imported google-adk and google-genai symbols used when running real ADK targets."""

    base_agent: Any
    app_cls: Any
    runner_cls: Any
    session_service_cls: Any
    base_plugin: Any
    llm_response_cls: Any
    base_tool: Any
    genai_types: Any


def _try_import_adk() -> _ADKRuntime | None:
    """Lazily import google.adk classes so offline tests run without google-adk installed."""
    try:
        from google.adk.agents import BaseAgent
        from google.adk.apps import App
        from google.adk.models import LlmResponse
        from google.adk.plugins import BasePlugin
        from google.adk.runners import Runner
        from google.adk.sessions import InMemorySessionService
        from google.adk.tools import BaseTool
        from google.genai import types as genai_types

        return _ADKRuntime(
            base_agent=BaseAgent,
            app_cls=App,
            runner_cls=Runner,
            session_service_cls=InMemorySessionService,
            base_plugin=BasePlugin,
            llm_response_cls=LlmResponse,
            base_tool=BaseTool,
            genai_types=genai_types,
        )
    except Exception:
        # Allow unit tests and non-ADK environments to import this module without google-adk.
        return None


def _unwrap_control_exception(exc: BaseException) -> SuspendLoop | PolicyDeniedError | None:
    """Walk an exception cause chain to recover SuspendLoop or PolicyDeniedError wrapped by ADK PluginManager."""
    seen: set[int] = set()
    cur: BaseException | None = exc
    while cur is not None and id(cur) not in seen:
        seen.add(id(cur))
        # Preserve LoopProtocol suspend and end_run policy denials through ADK's RuntimeError wrapper.
        if isinstance(cur, (SuspendLoop, PolicyDeniedError)):
            return cur
        cur = cur.__cause__ if cur.__cause__ is not None else cur.__context__
    return None


def _extract_adk_tools(llm_request: Any) -> list[str]:
    """Extract declared tool names from an ADK LlmRequest or duck request object."""
    tools = getattr(llm_request, "tools_dict", None)
    # Real ADK LlmRequest tracks active tools in tools_dict keyed by tool name.
    if isinstance(tools, dict):
        return list(tools.keys())
    raw = getattr(llm_request, "tools", None)
    return [getattr(t, "name", str(t)) for t in raw] if isinstance(raw, list) else []


def _extract_adk_text(llm_response: Any, *, include_thoughts: bool = False) -> str:
    """Concatenate assistant text parts from an ADK Event or LlmResponse, excluding thought parts by default."""
    parts = getattr(getattr(llm_response, "content", None), "parts", None)
    # Fall back to direct .text for duck-typed response stubs that omit content.parts.
    if not parts:
        return str(getattr(llm_response, "text", "") or "")
    chunks: list[str] = []
    for part in parts:
        # Keep model reasoning parts out of final assistant output unless explicitly requested.
        if not include_thoughts and bool(getattr(part, "thought", False)):
            continue
        text = getattr(part, "text", None)
        if text:
            chunks.append(str(text))
    return "".join(chunks)


def _filter_request_tools(llm_request: Any, hidden: set[str]) -> None:
    """Remove policy-hidden tools from GenerateContentConfig.tools declarations while preserving tools_dict for policy denial."""
    config = getattr(llm_request, "config", None)
    cfg_tools = getattr(config, "tools", None)
    # Filter matching FunctionDeclarations out of the model wire payload so the LLM cannot see denied tools.
    # Leave llm_request.tools_dict intact so hallucinated calls to hidden tools still reach before_tool_callback
    # and receive structured pack governance denial/audit instead of an ADK ValueError crash.
    if not isinstance(cfg_tools, list):
        return
    kept_tools: list[Any] = []
    for tool_entry in cfg_tools:
        decls = getattr(tool_entry, "function_declarations", None)
        if decls is None:
            kept_tools.append(tool_entry)
            continue
        remaining = [fd for fd in decls if getattr(fd, "name", "") not in hidden]
        # Drop function-only tool containers once all of their declarations are hidden.
        if remaining:
            tool_entry.function_declarations = remaining
            kept_tools.append(tool_entry)
    config.tools = kept_tools


def _append_system_directives(llm_request: Any, directives: list[str], genai_types: Any = None) -> None:
    """Inject policy.before_model system directives into an ADK LlmRequest system_instruction."""
    joined = "\n\n".join(directives)
    config = getattr(llm_request, "config", None)
    sys_inst = getattr(config, "system_instruction", None) if config is not None else None
    # Use ADK's native append_instructions when system_instruction is empty or plain string.
    if hasattr(llm_request, "append_instructions") and (sys_inst is None or isinstance(sys_inst, str)):
        llm_request.append_instructions(directives)
        return
    # Append a text Part directly when system_instruction is already a google.genai Content object.
    if sys_inst is not None and hasattr(sys_inst, "parts") and isinstance(sys_inst.parts, list):
        part = genai_types.Part(text=joined) if genai_types is not None else joined
        sys_inst.parts.append(part)
        return
    # Fall back to direct string mutation on duck request objects used in offline unit tests.
    if config is not None and hasattr(config, "system_instruction"):
        config.system_instruction = f"{sys_inst}\n\n{joined}" if sys_inst else joined


def _apply_before_model_policy(llm_request: Any, reply: dict[str, Any], genai_types: Any = None) -> None:
    """Apply model_override, hide_tools, and system_directives returned by policy.before_model."""
    model_override = reply.get("model_override")
    # Reroute the request to the policy-selected model when an override is provided.
    if isinstance(model_override, str) and model_override.strip():
        llm_request.model = model_override.strip()
    hide_tools = reply.get("hide_tools")
    if isinstance(hide_tools, list) and hide_tools:
        hidden = {str(name) for name in hide_tools if name}
        if hidden:
            _filter_request_tools(llm_request, hidden)
    raw_directives = reply.get("system_directives")
    if isinstance(raw_directives, list) and raw_directives:
        directives = [str(d).strip() for d in raw_directives if str(d).strip()]
        if directives:
            _append_system_directives(llm_request, directives, genai_types=genai_types)


def _build_proxy_tools(tool_specs: list[Any], client: Any, adk: _ADKRuntime) -> list[Any]:
    """Create real ADK BaseTool proxies that route Fused-owned tool calls back over reverse tool.call."""
    if not tool_specs:
        return []

    class _ADKProxyTool(adk.base_tool):  # type: ignore[valid-type, misc]
        """ADK BaseTool forwarding calls to a Fused-owned tool over LoopProtocol reverse RPC."""

        def __init__(self, *, name: str, description: str, input_schema: dict[str, Any] | None) -> None:
            super().__init__(name=name, description=description)
            self._input_schema = input_schema

        def _get_declaration(self) -> Any:
            """Expose the Fused tool's JSON Schema as a google.genai FunctionDeclaration."""
            kwargs: dict[str, Any] = {"name": self.name, "description": self.description}
            # Pass raw JSON Schema directly via parameters_json_schema supported by google-genai.
            if self._input_schema:
                kwargs["parameters_json_schema"] = self._input_schema
            return adk.genai_types.FunctionDeclaration(**kwargs)

        async def run_async(self, *, args: dict[str, Any], tool_context: Any) -> dict[str, Any]:
            """Invoke the Fused runtime tool over reverse tool.call and normalize to an ADK response dict."""
            call_id = str(getattr(tool_context, "function_call_id", "") or "")
            out = await client.call_tool(name=self.name, input=dict(args or {}), call_id=call_id)
            # ADK FunctionResponse expects a JSON object mapping rather than a bare scalar.
            return out if isinstance(out, dict) else {"result": out}

    proxies: list[Any] = []
    for spec in tool_specs:
        if not isinstance(spec, dict):
            continue
        name = str(spec.get("name") or "").strip()
        if not name:
            continue
        desc = str(spec.get("description") or "")
        schema = spec.get("input_schema") if isinstance(spec.get("input_schema"), dict) else None
        proxies.append(_ADKProxyTool(name=name, description=desc, input_schema=schema))
    return proxies


def _clone_agent_with_tools(agent: Any, proxy_tools: list[Any]) -> Any:
    """Return a shallow copy of an ADK agent with non-duplicate Fused proxy tools appended."""
    # Avoid copying or touching agent models that do not declare a tools collection.
    if not proxy_tools or agent is None or not hasattr(agent, "tools") or not hasattr(agent, "model_copy"):
        return agent
    existing = list(getattr(agent, "tools", None) or [])
    existing_names = {getattr(t, "name", getattr(t, "__name__", "")) for t in existing}
    additions = [tool for tool in proxy_tools if tool.name not in existing_names]
    if not additions:
        return agent
    return agent.model_copy(update={"tools": [*existing, *additions]})


class HarnestGovernancePlugin:
    """ADK callback adapter forwarding before/after tool and model hooks to GovernanceCore."""

    def __init__(self, core: GovernanceCore, *, adk: _ADKRuntime | None = None) -> None:
        self.name = "harnest_governance"
        self._core = core
        self._adk = adk

    async def before_tool_callback(
        self, *, tool: Any, tool_args: dict[str, Any], tool_context: Any = None
    ) -> dict[str, Any] | None:
        """Delegate native ADK tool pre-checks to GovernanceCore."""
        name = getattr(tool, "name", str(tool))
        call_id = str(getattr(tool_context, "function_call_id", "") or "")
        return await self._core.before_tool(name, tool_args, call_id=call_id)

    async def after_tool_callback(
        self,
        *,
        tool: Any,
        tool_args: dict[str, Any],
        tool_context: Any = None,
        result: Any = None,
        tool_response: Any = None,
    ) -> Any:
        """Delegate native ADK tool post-checks, accepting both ADK 2.x 'result' and legacy 'tool_response'."""
        name = getattr(tool, "name", str(tool))
        call_id = str(getattr(tool_context, "function_call_id", "") or "")
        # Real google-adk 2.x passes 'result'; older stubs and duck tests pass 'tool_response'.
        raw_result = result if result is not None else tool_response
        rewritten, value = await self._core.after_tool(name, tool_args, raw_result, call_id=call_id)
        return value if rewritten else None

    async def before_model_callback(self, *, callback_context: Any = None, llm_request: Any = None) -> Any:
        """Check model allowlists/budgets and apply model_override, hide_tools, and system_directives."""
        reply = await self._core.before_model(
            provider=str(getattr(llm_request, "provider", "") or ""),
            model=str(getattr(llm_request, "model", "") or ""),
            tools=_extract_adk_tools(llm_request),
        )
        # Mutate the outbound LlmRequest in place when policy returned overrides or directives.
        if llm_request is not None and isinstance(reply, dict):
            genai_types = self._adk.genai_types if self._adk is not None else None
            _apply_before_model_policy(llm_request, reply, genai_types=genai_types)
        return None

    async def after_model_callback(self, *, callback_context: Any = None, llm_response: Any = None) -> Any:
        """Extract ADK token usage metadata, run post-model checks, and wrap rewrites as LlmResponse for real ADK."""
        usage = getattr(llm_response, "usage_metadata", None)
        rewritten = await self._core.after_model(
            model=str(getattr(llm_response, "model_version", "") or ""),
            input_tokens=int(getattr(usage, "prompt_token_count", 0) or 0),
            output_tokens=int(getattr(usage, "candidates_token_count", 0) or 0),
            text=_extract_adk_text(llm_response),
        )
        if not rewritten:
            return None
        # Real ADK BasePlugin.after_model_callback must return an LlmResponse object rather than a bare str.
        if self._adk is not None and isinstance(llm_response, self._adk.llm_response_cls):
            return self._adk.llm_response_cls(
                content=self._adk.genai_types.Content(
                    role="model", parts=[self._adk.genai_types.Part(text=rewritten)]
                ),
                model_version=getattr(llm_response, "model_version", None),
                usage_metadata=usage,
            )
        return rewritten


def _as_real_adk_plugin(plugin: HarnestGovernancePlugin, adk: _ADKRuntime) -> Any:
    """Subclass google.adk.plugins.BasePlugin with ADK 2.x signatures and dict-safe tool rewrites."""

    class _ADKPluginAdapter(adk.base_plugin):  # type: ignore[valid-type, misc]
        """Concrete google.adk.plugins.BasePlugin forwarding callbacks to HarnestGovernancePlugin."""

        def __init__(self) -> None:
            super().__init__(name="harnest_governance")

        async def before_tool_callback(
            self, *, tool: Any, tool_args: dict[str, Any], tool_context: Any
        ) -> dict[str, Any] | None:
            """Forward real ADK before_tool_callback to HarnestGovernancePlugin."""
            return await plugin.before_tool_callback(tool=tool, tool_args=tool_args, tool_context=tool_context)

        async def after_tool_callback(
            self, *, tool: Any, tool_args: dict[str, Any], tool_context: Any, result: dict[str, Any]
        ) -> dict[str, Any] | None:
            """Forward real ADK after_tool_callback and ensure rewritten values conform to dict[str, Any]."""
            value = await plugin.after_tool_callback(
                tool=tool, tool_args=tool_args, tool_context=tool_context, result=result
            )
            if value is None:
                return None
            # Wrap scalar or list redactions into a dict so google-genai FunctionResponse accepts them.
            return value if isinstance(value, dict) else {"result": value}

        async def before_model_callback(self, *, callback_context: Any, llm_request: Any) -> Any:
            """Forward real ADK before_model_callback to HarnestGovernancePlugin."""
            return await plugin.before_model_callback(callback_context=callback_context, llm_request=llm_request)

        async def after_model_callback(self, *, callback_context: Any, llm_response: Any) -> Any:
            """Forward real ADK after_model_callback to HarnestGovernancePlugin."""
            return await plugin.after_model_callback(callback_context=callback_context, llm_response=llm_response)

    return _ADKPluginAdapter()


class ADKGovernanceWrapper(BaseGovernanceWrapper):
    """Wraps a Google ADK App, BaseAgent, Runner, or duck target under GovernanceCore with persistent sessions."""

    framework = "adk"
    supports_reasoning = True

    def __init__(self, target: Any, *, name: str = "") -> None:
        super().__init__(target, name=name)
        self._session_service: Any = None

    def _get_session_service(self, adk: _ADKRuntime) -> Any:
        """Reuse the target Runner's session_service or lazily allocate one persistent InMemorySessionService."""
        if isinstance(self._target, adk.runner_cls):
            return self._target.session_service
        # Persist one session service across turns so multi-turn memory survives consecutive run_turn calls.
        if self._session_service is None:
            self._session_service = adk.session_service_cls()
        return self._session_service

    def _build_runner(
        self, adk: _ADKRuntime, adk_plugin: Any, proxy_tools: list[Any], session_service: Any
    ) -> tuple[Any, str]:
        """Construct an isolated per-turn ADK Runner without mutating user App/Agent/Runner globals."""
        if isinstance(self._target, adk.runner_cls):
            base_app = getattr(self._target, "app", None)
            app_name = str(getattr(self._target, "app_name", "") or (base_app.name if base_app else self._name))
            root = _clone_agent_with_tools(
                base_app.root_agent if base_app is not None else self._target.agent, proxy_tools
            )
            existing_plugins = list(base_app.plugins or []) if base_app is not None else []
            plugins = [p for p in existing_plugins if getattr(p, "name", "") != adk_plugin.name] + [adk_plugin]
            # Clone the underlying App so concurrent turns never mutate the caller's Runner.plugin_manager.
            app = (
                base_app.model_copy(update={"root_agent": root, "plugins": plugins})
                if base_app is not None and hasattr(base_app, "model_copy")
                else adk.app_cls.model_construct(name=app_name, root_agent=root, plugins=plugins)
            )
            runner = adk.runner_cls(
                app=app,
                app_name=app_name,
                session_service=session_service,
                artifact_service=getattr(self._target, "artifact_service", None),
                memory_service=getattr(self._target, "memory_service", None),
                credential_service=getattr(self._target, "credential_service", None),
            )
            return runner, app_name

        if isinstance(self._target, adk.app_cls):
            app_name = str(self._target.name or self._name)
            root = _clone_agent_with_tools(self._target.root_agent, proxy_tools)
            plugins = [p for p in (self._target.plugins or []) if getattr(p, "name", "") != adk_plugin.name] + [
                adk_plugin
            ]
            # Pass plugins on the cloned App rather than Runner(app=..., plugins=...), which ADK 2.x forbids.
            app = self._target.model_copy(update={"root_agent": root, "plugins": plugins})
            return adk.runner_cls(app=app, session_service=session_service), app_name

        root = _clone_agent_with_tools(self._target, proxy_tools)
        # Use App.model_construct like Runner._resolve_app to allow hyphenated agent names without DeprecationWarning.
        app = adk.app_cls.model_construct(name=self._name, root_agent=root, plugins=[adk_plugin])
        return adk.runner_cls(app=app, session_service=session_service), self._name

    async def _ensure_session(
        self,
        session_service: Any,
        *,
        app_name: str,
        user_id: str,
        session_id: str,
        initial_state: Any,
    ) -> None:
        """Create the ADK session on first turn with initial state while preserving history on subsequent turns."""
        existing = await session_service.get_session(app_name=app_name, user_id=user_id, session_id=session_id)
        if existing is None:
            state = dict(initial_state) if isinstance(initial_state, dict) else {}
            await session_service.create_session(
                app_name=app_name, user_id=user_id, session_id=session_id, state=state
            )

    async def _rewind_suspended_invocation(
        self, runner: Any, *, user_id: str, session_id: str, invocation_id: str
    ) -> None:
        """Roll back an uncommitted invocation on SuspendLoop so resume_turn replays without dangling tool calls."""
        if not invocation_id or not hasattr(runner, "rewind_async"):
            return
        try:
            await runner.rewind_async(
                user_id=user_id, session_id=session_id, rewind_before_invocation_id=invocation_id
            )
        except Exception:
            # Never mask the SuspendLoop if a custom session backend does not support rewind.
            return

    async def _emit_adk_event(self, ev: Any, emit: EmitFn, state_delta: dict[str, Any]) -> tuple[str | None, bool]:
        """Translate one ADK Event into LoopProtocol tool, reasoning, message, and state.delta stream events."""
        parts = getattr(getattr(ev, "content", None), "parts", None) or []
        text_chunks: list[str] = []
        for part in parts:
            fn_call = getattr(part, "function_call", None)
            if fn_call is not None:
                await emit({
                    "type": "tool.call",
                    "name": str(getattr(fn_call, "name", "") or ""),
                    "args": dict(getattr(fn_call, "args", None) or {}),
                    "call_id": str(getattr(fn_call, "id", "") or ""),
                })
            fn_resp = getattr(part, "function_response", None)
            if fn_resp is not None:
                await emit({
                    "type": "tool.result",
                    "name": str(getattr(fn_resp, "name", "") or ""),
                    "result": getattr(fn_resp, "response", None),
                    "call_id": str(getattr(fn_resp, "id", "") or ""),
                })
            text = getattr(part, "text", None)
            if text:
                # Route thought parts to reasoning.delta so OutputPolicy can govern thinking separately from prose.
                if bool(getattr(part, "thought", False)):
                    await emit({"type": "reasoning.delta", "text": str(text)})
                else:
                    chunk = str(text)
                    text_chunks.append(chunk)
                    await emit({"type": "message.delta", "text": chunk})
        actions = getattr(ev, "actions", None)
        delta = getattr(actions, "state_delta", None)
        # Forward ADK state deltas incrementally and accumulate them for the terminal done envelope.
        if isinstance(delta, dict) and delta:
            state_delta.update(delta)
            await emit({"type": "state.delta", "delta": dict(delta)})
        combined = "".join(text_chunks) if text_chunks else None
        return combined, bool(getattr(ev, "partial", False))

    async def _run_target(self, payload: dict[str, Any], core: GovernanceCore, emit: EmitFn) -> dict[str, Any]:
        """Run a real ADK Runner/App/BaseAgent with HarnestGovernancePlugin or fall back to duck targets."""
        adk = _try_import_adk()
        plugin = HarnestGovernancePlugin(core, adk=adk)
        is_real = adk is not None and isinstance(self._target, (adk.runner_cls, adk.app_cls, adk.base_agent))
        # Fall back to lightweight duck execution for offline tests and non-ADK callables.
        if not is_real or adk is None:
            return await self._run_duck_target(payload, plugin, emit)

        adk_plugin = _as_real_adk_plugin(plugin, adk)
        proxy_tools = _build_proxy_tools(list(payload.get("tools") or []), core.client, adk)
        session_service = self._get_session_service(adk)
        runner, app_name = self._build_runner(adk, adk_plugin, proxy_tools, session_service)

        user_id = str(((payload.get("ctx") or {}).get("principal") or {}).get("user_id") or "user")
        session_id = str(payload.get("session_id") or "default")
        await self._ensure_session(
            session_service,
            app_name=app_name,
            user_id=user_id,
            session_id=session_id,
            initial_state=payload.get("state"),
        )
        msg = adk.genai_types.Content(role="user", parts=[adk.genai_types.Part(text=str(payload.get("input", "")))])

        final_text = ""
        partial_chunks: list[str] = []
        state_delta: dict[str, Any] = {}
        last_invocation_id = ""
        try:
            async for ev in runner.run_async(user_id=user_id, session_id=session_id, new_message=msg):
                inv_id = str(getattr(ev, "invocation_id", "") or "")
                if inv_id:
                    last_invocation_id = inv_id
                chunk, is_partial = await self._emit_adk_event(ev, emit, state_delta)
                if chunk is not None:
                    # Prefer authoritative non-partial turn text, falling back to concatenated streaming deltas.
                    if is_partial:
                        partial_chunks.append(chunk)
                    else:
                        final_text = chunk
        except Exception as exc:
            unwrapped = _unwrap_control_exception(exc)
            if isinstance(unwrapped, SuspendLoop):
                await self._rewind_suspended_invocation(
                    runner, user_id=user_id, session_id=session_id, invocation_id=last_invocation_id
                )
                raise unwrapped from None
            if isinstance(unwrapped, PolicyDeniedError):
                raise unwrapped from None
            raise

        result: dict[str, Any] = {"text": final_text or "".join(partial_chunks)}
        if state_delta:
            result["state_delta"] = state_delta
        return result

"""Adds a company's pack to a Google ADK app. Importing this module requires google-adk."""

from __future__ import annotations

import functools
import json
import os
from typing import Any

from google.adk.agents import BaseAgent, LlmAgent
from google.adk.apps import App
from google.adk.models import LlmResponse
from google.adk.plugins import BasePlugin
from google.adk.runners import Runner
from google.adk.tools import BaseTool
from google.adk.tools.agent_tool import AgentTool
from google.genai import types

from .governance import ApprovalHandler, ApprovalRequiredError, GovernanceCore, PolicyDeniedError, Turn, denied

# ADK's name for a client class, and the provider name that the rules use.
_PROVIDERS = {"claude": "anthropic", "anthropicllm": "anthropic"}


def _turn(context: Any) -> Turn:
    """Identify the ADK invocation behind a callback, tool or invocation context."""
    invocation = getattr(context, "_invocation_context", context)
    return Turn(invocation.invocation_id, invocation.session.id, invocation.user_id, getattr(invocation.agent, "name", "") or "")


def _as_text(value: Any) -> str:
    """Show a hook's replacement to the user."""
    return value if isinstance(value, str) else json.dumps(value)


def _content(value: Any) -> types.Content:
    """Wrap an answer that a hook supplied."""
    return types.Content(role="model", parts=[types.Part(text=_as_text(value))])


def _visible_text(content: types.Content | None) -> str:
    """Join the text of a message without the model's thoughts."""
    return "".join(part.text for part in (content.parts if content else None) or [] if part.text and not part.thought)


def _replace_text(content: types.Content, value: Any) -> types.Content:
    """Return the message with other text and the same files."""
    others = [part for part in content.parts or [] if not part.text]
    return types.Content(role=content.role, parts=[types.Part(text=_as_text(value)), *others])


def _model_names(agent: Any, model: str) -> tuple[str, str]:
    """Return the provider and model the way that rules name them."""
    prefix, slash, name = model.partition("/")
    # LiteLLM names contain the provider, such as openai/gpt-4o.
    if slash and "/" not in name:
        return prefix, name
    client = type(getattr(agent, "canonical_model", None)).__name__.lower()
    return _PROVIDERS.get(client, client), model


def _filter_tools(request: Any, hidden: set[str]) -> None:
    """Take tools out of a model request."""
    kept = []
    for entry in request.config.tools or []:
        declarations = getattr(entry, "function_declarations", None)
        if declarations:
            entry.function_declarations = [item for item in declarations if item.name not in hidden]
            if not entry.function_declarations:
                continue
        kept.append(entry)
    request.config.tools = kept


def _declared_tools(request: Any) -> list[str]:
    """List the names that a model request offers."""
    return [item.name for entry in request.config.tools or [] for item in getattr(entry, "function_declarations", None) or []]


class _PackTool(BaseTool):
    """Runs one of the pack's tools."""

    def __init__(self, spec: dict[str, Any], core: GovernanceCore) -> None:
        """Show the tool to the model exactly as the original agent does."""
        super().__init__(name=str(spec["name"]), description=str(spec.get("description") or ""))
        self._schema = spec.get("input_schema") or None
        self._core = core

    def _get_declaration(self) -> types.FunctionDeclaration:
        """Describe the arguments with the original's JSON schema."""
        return types.FunctionDeclaration(name=self.name, description=self.description, parameters_json_schema=self._schema)

    async def run_async(self, *, args: dict[str, Any], tool_context: Any) -> Any:
        """Send the call to the company CLI. The plugin has already checked it."""
        # The agent may also be part of another app, where nothing checks the pack's rules.
        if extract_core(tool_context._invocation_context) is not self._core:
            raise PolicyDeniedError(f"tool {self.name!r} belongs to a pack; run this agent in the app returned by govern()")
        return await self._core.call_pack_tool(self.name, args, _turn(tool_context), call_id=tool_context.function_call_id or "")


class HarnestPlugin(BasePlugin):
    """Applies the pack ahead of the app's own plugins and callbacks."""

    def __init__(self, core: GovernanceCore, root_name: str) -> None:
        """Prepare the pack for the agent that receives the user's messages."""
        super().__init__(name="harnest_pack")
        self.core = core
        self._root_name = root_name
        self.tools = [_PackTool(spec, core) for spec in core.tools]
        self._answers: dict[str, Any] = {}
        self._hidden: dict[tuple[str, str], set[str]] = {}

    async def on_user_message_callback(self, *, invocation_context: Any, user_message: types.Content) -> types.Content | None:
        """Check the user's message."""
        text = _visible_text(user_message)
        reply = await self.core.before_invoke(text, _turn(invocation_context))
        if reply.get("output") is not None:
            self._answers[invocation_context.invocation_id] = reply["output"]
        new = reply.get("input")
        return None if new is None or new == text else _replace_text(user_message, new)

    async def before_run_callback(self, *, invocation_context: Any) -> types.Content | None:
        """Answer without the agent when a hook already did."""
        if getattr(invocation_context, "live_request_queue", None) is not None:
            raise PolicyDeniedError("live audio and video sessions cannot be checked by a pack")
        answer = self._answers.pop(invocation_context.invocation_id, None)
        return None if answer is None else _content(answer)

    async def on_event_callback(self, *, invocation_context: Any, event: Any) -> Any:
        """Check the final answer before ADK stores it and shows it to the user."""
        text = _visible_text(event.content)
        if not text or event.partial or not event.is_final_response():
            return None
        answer = await self.core.after_invoke(text, _turn(invocation_context))
        return None if answer == text else event.model_copy(update={"content": _replace_text(event.content, answer)})

    async def after_run_callback(self, *, invocation_context: Any) -> None:
        """Finish a run."""
        await self._finish(invocation_context)

    async def on_run_error_callback(self, *, invocation_context: Any, error: Exception) -> None:
        """Finish a failed run."""
        await self._finish(invocation_context, error)

    async def _finish(self, invocation_context: Any, error: BaseException | None = None) -> None:
        """Forget everything about a run."""
        turn = _turn(invocation_context)
        self._answers.pop(turn.run_id, None)
        self._hidden = {key: value for key, value in self._hidden.items() if key[0] != turn.run_id}
        await self.core.end_run(turn, error)

    async def before_model_callback(self, *, callback_context: Any, llm_request: Any) -> LlmResponse | None:
        """Add the pack's instructions, check the call and apply what the hooks return."""
        agent, turn = callback_context._invocation_context.agent, _turn(callback_context)
        if turn.agent_name == self._root_name:
            self._add_instructions(llm_request)
        offered = _declared_tools(llm_request)
        provider, model = _model_names(agent, llm_request.model or "")
        messages = [
            {"role": "assistant" if item.role == "model" else item.role, "content": [{"type": "text", "text": _visible_text(item)}]}
            for item in llm_request.contents
        ]
        reply = await self.core.before_model(turn, provider=provider, model=model, tools=offered, messages=messages)
        hidden = set(reply.get("hide_tools") or [])
        if reply.get("allowed_tools") is not None:
            hidden |= set(offered) - set(reply["allowed_tools"])
        self._hidden[turn.run_id, turn.agent_name] = hidden
        if hidden:
            _filter_tools(llm_request, hidden)
        if reply.get("model_override"):
            llm_request.model = llm_request.model.removesuffix(model) + reply["model_override"]
        if reply.get("system_directives"):
            llm_request.append_instructions(list(reply["system_directives"]))
        return None if reply.get("output") is None else LlmResponse(content=_content(reply["output"]))

    def _add_instructions(self, request: Any) -> None:
        """Put the pack's instructions first, and refuse tools whose names became known only now."""
        offered = _declared_tools(request)
        # An MCP server or another toolset names its tools while the app runs.
        self.core.check_names([tool.name for tool in self.tools if offered.count(tool.name) > 1])
        if not self.core.instructions:
            return
        own = request.config.system_instruction
        if own is None or isinstance(own, str):
            request.config.system_instruction = "\n\n".join(filter(None, [self.core.instructions, own]))
        else:
            request.config.system_instruction = None
            request.append_instructions([self.core.instructions])
            request.append_instructions(own)

    async def after_model_callback(self, *, callback_context: Any, llm_response: Any) -> LlmResponse | None:
        """Count tokens and check the model's answer."""
        if not self.core.holds_answers:
            return None
        # Text that a hook has not seen yet must not reach the user.
        if llm_response.partial:
            return LlmResponse(partial=True)
        usage = llm_response.usage_metadata
        provider, model = _model_names(callback_context._invocation_context.agent, llm_response.model_version or "")
        output = await self.core.after_model(
            _turn(callback_context), provider=provider, model=model, text=_visible_text(llm_response.content),
            input_tokens=(usage.prompt_token_count or 0) if usage else 0, output_tokens=(usage.candidates_token_count or 0) if usage else 0,
            tool_calls=sum(1 for part in (llm_response.content.parts if llm_response.content else None) or [] if part.function_call),
        )
        return None if output is None else llm_response.model_copy(update={"content": _content(output)})

    async def before_tool_callback(self, *, tool: BaseTool, tool_args: dict[str, Any], tool_context: Any) -> dict[str, Any] | None:
        """Check a tool call. Without an approval handler, ADK's own confirmation asks the person."""
        turn = _turn(tool_context)
        # A model can call a tool that it was not offered. The rules still decide first whether that ends the run.
        refusal = None
        if tool.name in self._hidden.get((turn.run_id, turn.agent_name), ()):
            refusal = denied(f"tool {tool.name!r} is not available in this step", "tell_model")
        try:
            result = await self.core.before_tool(tool.name, tool_args, turn, call_id=tool_context.function_call_id or "")
            result = refusal if result is None else result
        except ApprovalRequiredError as error:
            result = refusal or _confirm(tool.name, tool_context, error)
        return result if result is None or isinstance(result, dict) else {"result": result}

    async def after_tool_callback(self, *, tool: BaseTool, tool_args: dict[str, Any], tool_context: Any, result: Any) -> Any:
        """Check a tool's result."""
        changed, value = await self.core.after_tool(tool.name, tool_args, result, _turn(tool_context), call_id=tool_context.function_call_id or "")
        if not changed:
            return None
        value = value if isinstance(value, dict) else {"result": value}
        # Changing the result in place lets the app's own plugins and callbacks run as well.
        if isinstance(result, dict):
            result.clear()
            result.update(value)
            return None
        return value

    async def on_tool_error_callback(self, *, tool: BaseTool, tool_args: dict[str, Any], tool_context: Any, error: Exception) -> None:
        """Report a tool that failed."""
        if _control_error(error) is None:
            await self.core.tool_failed(tool.name, error, _turn(tool_context), call_id=tool_context.function_call_id or "")

    async def close(self) -> None:
        """Stop the company CLI with the runner."""
        await self.core.close()


def _confirm(name: str, tool_context: Any, error: ApprovalRequiredError) -> dict[str, Any] | None:
    """Pause the run with ADK's tool confirmation, or apply the answer when it is there."""
    confirmation = tool_context.tool_confirmation
    if confirmation is not None:
        return None if confirmation.confirmed else denied(f"Tool {name!r} was denied by approver", error.request.on_deny)
    if not tool_context.function_call_id:
        raise error
    tool_context.request_confirmation(hint=error.request.prompt, payload={"tool": name, "args": error.request.args})
    return {"error": error.request.prompt, "approval_required": True}


def _control_error(error: BaseException | None) -> ApprovalRequiredError | PolicyDeniedError | None:
    """Find our error inside the RuntimeError that ADK's plugin manager raises."""
    seen: set[int] = set()
    while error is not None and id(error) not in seen:
        if isinstance(error, (ApprovalRequiredError, PolicyDeniedError)):
            return error
        seen.add(id(error))
        error = error.__cause__ or error.__context__
    return None


def _raise_own_errors() -> None:
    """Make every ADK runner raise PolicyDeniedError and ApprovalRequiredError themselves."""
    original = Runner.run_async
    if getattr(original, "_harnest", False):
        return

    @functools.wraps(original)
    async def run_async(self: Any, *args: Any, **kwargs: Any) -> Any:
        """Run the original and unwrap its error."""
        try:
            async for event in original(self, *args, **kwargs):
                yield event
        except Exception as error:
            own = _control_error(error)
            if own is None:
                raise
            raise own from None

    run_async._harnest = True  # type: ignore[attr-defined]
    Runner.run_async = run_async  # type: ignore[method-assign]


def _team_tools(agent: Any) -> list[str]:
    """Name the tools of an agent and everything below it, and keep the pack active inside agents used as tools."""
    names: list[str] = []
    for tool in getattr(agent, "tools", None) or []:
        names.append(str(getattr(tool, "name", None) or getattr(tool, "__name__", "")))
        if isinstance(tool, AgentTool):
            tool.include_plugins = True
            names += _team_tools(tool.agent)
    for child in getattr(agent, "sub_agents", None) or []:
        names += _team_tools(child)
    return names


def extract_core(target: Any) -> GovernanceCore | None:
    """Return the pack connection of an App or Runner."""
    plugins = getattr(getattr(target, "plugin_manager", target), "plugins", None) or []
    return next((plugin.core for plugin in plugins if isinstance(plugin, HarnestPlugin)), None)


def govern(target: Any, *, pack: str | os.PathLike[str], approval_handler: ApprovalHandler | None = None) -> Any:
    """Add a pack to an ADK App, Runner or agent. An agent is returned as an App, and the others are returned themselves."""
    if isinstance(target, BaseAgent):
        target = App(name=target.name, root_agent=target)
    if not isinstance(target, (App, Runner)):
        raise TypeError(f"harnest.adk.govern() expected an ADK App, Runner, or agent, got {type(target).__name__}")
    if extract_core(target) is not None:
        raise ValueError("this app already has a pack")
    root = target.root_agent if isinstance(target, App) else target.agent
    if not isinstance(root, LlmAgent):
        raise TypeError(f"the root agent receives the pack's instructions and tools, so it must be an LlmAgent and not {type(root).__name__}")
    core = GovernanceCore(pack, framework="adk", agent_name=root.name, approval_handler=approval_handler)
    try:
        core.check_names(_team_tools(root))
    except ValueError:
        core.close_now()
        raise
    plugin = HarnestPlugin(core, root.name)
    root.tools = [*root.tools, *plugin.tools]
    plugins = target.plugins if isinstance(target, App) else target.plugin_manager.plugins
    plugins.insert(0, plugin)
    _raise_own_errors()
    return target

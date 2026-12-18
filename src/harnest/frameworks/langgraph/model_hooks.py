"""Adapt portable model lifecycle hooks to one LangChain agent middleware."""

from __future__ import annotations

from collections.abc import Callable, Mapping, Sequence
from contextvars import ContextVar
from dataclasses import replace
from typing import Any

from ..._journal import model_key, model_read, model_write
from ...context import activate_agent_scope
from ...context_session import _selection_state
from ...lifecycle import (
    ModelCallRequest,
    ModelCallResponse,
    ModelLifecycleContext,
    ModelMessage,
)
from ...model import LiteLLMModel, ModelConnector
from ...model_hooks import (
    ModelLifecycleError,
    ModelLifecyclePipeline,
    active_hidden_model_tools,
    current_model_context,
    current_server_state,
    hidden_tools_for,
    record_hidden_model_tools,
)
from ...model_lifecycle import _lifecycle_resources, close_litellm_lifecycles
from ..base import sdk_isinstance
from ..context import framework_scope


def _langgraph_middleware(
    pipeline: ModelLifecyclePipeline, *, agent_name: str | None = None
) -> Any:
    """Build one LangChain AgentMiddleware implementing portable model hooks and tool hiding."""
    from langchain.agents.middleware import AgentMiddleware

    fallback_hidden: ContextVar[dict[str | None, frozenset[str]] | None] = ContextVar(
        "langgraph_hidden_tools", default=None
    )

    class PortableModelMiddleware(AgentMiddleware):
        """Translate LangGraph model and tool boundaries into portable Harnest lifecycle calls."""

        def _harnest_bind_agent(self, value: str) -> Any:
            """Bind this middleware instance to one named managed LangGraph agent."""
            return _langgraph_middleware(pipeline, agent_name=value)

        def _context(self, request: Any) -> ModelLifecycleContext:
            """Build a frozen ModelLifecycleContext populated with public state and server_state."""
            current = current_model_context("langgraph")
            updates: dict[str, Any] = {"state": _extract_langgraph_state(request)}
            # Bind the executing agent name when the middleware was lowered for a specific node.
            if agent_name is not None:
                updates["agent_name"] = agent_name
            enriched = replace(current, **updates)
            return replace(enriched, server_state=current_server_state(enriched))

        def _effective_agent_name(self) -> str | None:
            """Resolve the active agent identity used to key per-turn hidden tools."""
            if agent_name is not None:
                return agent_name
            return current_model_context("langgraph").agent_name

        def _require_visible_tool(self, request: Any) -> None:
            """Fail closed if a tool call targets a tool hidden by before_model."""
            name = _called_tool_name(request)
            # Ignore unnamed tool requests; hidden checks match declared tool names only.
            if name is None:
                return
            hidden = active_hidden_model_tools(
                self._effective_agent_name(), fallback=fallback_hidden
            )
            # Reject hallucinated or replayed calls to tools removed from the model view.
            if name in hidden:
                raise ModelLifecycleError(
                    f"tool {name!r} is hidden for this model call"
                )

        async def awrap_model_call(self, request: Any, handler: Any) -> Any:
            """Apply asynchronous portable model hooks, tool hiding, and transient model cleanup."""
            with activate_agent_scope(agent_name):
                original = _langgraph_request(request)
                context = self._context(request)
                try:
                    updated_request, short = await pipeline._before(context, original)
                    record_hidden_model_tools(
                        context.agent_name,
                        hidden_tools_for(original, updated_request),
                        fallback=fallback_hidden,
                    )
                    # Short-circuit returns the synthetic response without invoking the provider.
                    if short is not None:
                        return _langgraph_short_response(short)
                    native = await _journaled_model(
                        handler,
                        lambda: _apply_langgraph_request_with_transient(
                            request, original, updated_request
                        ),
                        updated_request,
                        context.agent_name,
                    )
                    response = _langgraph_response_view(native)
                    updated = await pipeline._after(context, response)
                    return (
                        native
                        if updated == response
                        else _apply_langgraph_response(native, updated)
                    )
                except BaseException as error:
                    await pipeline._notify(context, error)
                    raise

        def wrap_model_call(self, request: Any, handler: Any) -> Any:
            """Apply synchronous portable model hooks, tool hiding, and transient model cleanup."""
            with activate_agent_scope(agent_name):
                original = _langgraph_request(request)
                context = self._context(request)
                try:
                    updated_request, short = pipeline._before_sync(context, original)
                    record_hidden_model_tools(
                        context.agent_name,
                        hidden_tools_for(original, updated_request),
                        fallback=fallback_hidden,
                    )
                    # Short-circuit returns the synthetic response without invoking the provider.
                    if short is not None:
                        return _langgraph_short_response(short)
                    native_request, transient = _apply_langgraph_request_with_transient(
                        request, original, updated_request
                    )
                    try:
                        native = handler(native_request)
                    finally:
                        _close_transient_sync(transient)
                    response = _langgraph_response_view(native)
                    updated = pipeline._after_sync(context, response)
                    return (
                        native
                        if updated == response
                        else _apply_langgraph_response(native, updated)
                    )
                except BaseException as error:
                    pipeline._notify_sync(context, error)
                    raise

        async def awrap_tool_call(self, request: Any, handler: Any) -> Any:
            """Block asynchronous execution of any tool hidden by before_model."""
            with activate_agent_scope(agent_name):
                self._require_visible_tool(request)
                return await handler(request)

        def wrap_tool_call(self, request: Any, handler: Any) -> Any:
            """Block synchronous execution of any tool hidden by before_model."""
            with activate_agent_scope(agent_name):
                self._require_visible_tool(request)
                return handler(request)

    return PortableModelMiddleware()


def _extract_langgraph_state(request: Any) -> Mapping[str, Any]:
    """Read filtered public state from a LangGraph ModelRequest without mutating graph state."""
    raw_state = getattr(request, "state", None)
    # Default to an empty mapping for lightweight request stubs that omit state.
    return _selection_state(raw_state if isinstance(raw_state, Mapping) else {})


def _called_tool_name(request: Any) -> str | None:
    """Extract the invoked tool name from a LangChain ToolCallRequest."""
    call = getattr(request, "tool_call", None)
    if isinstance(call, Mapping):
        name = call.get("name")
        if isinstance(name, str) and name:
            return name
    tool = getattr(request, "tool", None)
    name = getattr(tool, "name", None)
    return name if isinstance(name, str) and name else None


def _close_transient_sync(model: Any | None) -> None:
    """Synchronously close any LiteLLM lifecycle resources attached to a transient model."""
    # Nothing to release when the call reused a caller-owned or existing model.
    if model is None:
        return
    failures: list[BaseException] = []
    for resource in reversed(_lifecycle_resources(model)):
        try:
            resource.close()
        except BaseException as error:
            failures.append(error)
    # Surface cleanup errors after attempting to close every attached resource.
    if failures:
        raise failures[0]


async def _journaled_model(
    handler: Any,
    native_factory: Callable[[], tuple[Any, Any | None]],
    request: ModelCallRequest,
    agent: str | None,
) -> Any:
    """Keep native tool calls and message types intact across checkpoint replay."""
    key = model_key(
        agent,
        request.model,
        request.messages,
        tools=request.tools,
        system_directives=request.system_directives,
    )
    if key is not None:
        from langchain.agents.middleware.types import ModelResponse
        from langchain_core.messages import messages_from_dict, messages_to_dict

        saved = await model_read(key)
        # Replay saved response before constructing any transient replacement model.
        if saved is not None:
            return ModelResponse(
                result=messages_from_dict(saved["messages"]),
                structured_response=saved["structured"],
            )
    native, transient = native_factory()
    try:
        response = await handler(native)
    finally:
        # Always close transient connector lifecycles even if the provider call fails.
        if transient is not None:
            await close_litellm_lifecycles(transient)
    if key is not None:
        await model_write(
            key,
            agent,
            {
                "messages": messages_to_dict(response.result),
                "structured": response.structured_response,
            },
        )
    return response


def _langgraph_request(value: Any) -> ModelCallRequest:
    """Project a LangChain ModelRequest into a portable ModelCallRequest."""
    model = getattr(value.model, "model_name", None) or getattr(value.model, "model", None)
    raw_tools = getattr(value, "tools", None)
    # Preserve tools=None for minimal stubs that omit a tools attribute.
    tools = (
        tuple(
            name
            for item in raw_tools
            if (name := _langgraph_tool_name(item)) is not None
        )
        if raw_tools is not None
        else None
    )
    return ModelCallRequest(
        model=str(model) if model is not None else None,
        messages=tuple(
            ModelMessage(getattr(message, "type", "user"), _message_text(message))
            for message in value.messages
        ),
        tools=tools,
    )


def _langgraph_tool_name(tool: Any) -> str | None:
    """Extract a tool name from a LangChain BaseTool or dict tool specification."""
    if isinstance(tool, Mapping):
        name = tool.get("name")
        if isinstance(name, str) and name:
            return name
        function = tool.get("function")
        if isinstance(function, Mapping):
            nested = function.get("name")
            if isinstance(nested, str) and nested:
                return nested
        return None
    name = getattr(tool, "name", None)
    return name if isinstance(name, str) and name else None


def _apply_langgraph_request(
    value: Any, original: ModelCallRequest, updated: ModelCallRequest
) -> Any:
    """Apply validated before_model updates to a LangChain ModelRequest."""
    native, _transient = _apply_langgraph_request_with_transient(
        value, original, updated
    )
    return native


def _apply_langgraph_request_with_transient(
    value: Any, original: ModelCallRequest, updated: ModelCallRequest
) -> tuple[Any, Any | None]:
    """Apply validated before_model updates and return any transient model requiring cleanup."""
    updates: dict[str, Any] = {}
    messages = _updated_langgraph_messages(value, original, updated)
    # Only include changed fields so no-op hooks preserve the native request untouched.
    if messages is not None:
        updates["messages"] = messages
    raw_tools = getattr(value, "tools", None)
    if (
        updated.tools is not None
        and updated.tools != original.tools
        and raw_tools is not None
    ):
        updates["tools"] = _filter_langgraph_tools(raw_tools, updated.tools)
    if updated.system_directives:
        system_message = _updated_langgraph_system_message(
            getattr(value, "system_message", None), updated.system_directives
        )
        if system_message is not None:
            updates["system_message"] = system_message
    transient: Any | None = None
    # Resolve model replacement only when before_model actually changed the model target.
    if updated.model != original.model:
        resolved_model, transient = _resolve_langgraph_model_override(
            value.model, updated.model
        )
        updates["model"] = resolved_model
    if not updates:
        return value, None
    return value.override(**updates), transient


def _updated_langgraph_messages(
    value: Any, original: ModelCallRequest, updated: ModelCallRequest
) -> list[Any] | None:
    """Return updated LangChain messages when text changed, or None if unchanged."""
    # Reject structural message additions or removals that would desync graph state.
    if len(updated.messages) != len(original.messages):
        raise ModelLifecycleError("before_model cannot add or remove LangGraph messages")
    messages: list[Any] = []
    for native, before, after in zip(value.messages, original.messages, updated.messages):
        # Preserve message roles so tool and human turns stay structurally intact.
        if before.role != after.role:
            raise ModelLifecycleError("before_model cannot change LangGraph message roles")
        messages.append(
            native
            if before.text == after.text
            else _replace_langgraph_message_text(native, after.text)
        )
    if all(before is after for before, after in zip(value.messages, messages)):
        return None
    return messages


def _filter_langgraph_tools(
    raw_tools: Sequence[Any], visible: tuple[str, ...]
) -> list[Any]:
    """Filter LangGraph tools to the visible names in order while retaining unnamed provider specs."""
    by_name: dict[str, list[Any]] = {}
    unnamed: list[Any] = []
    for item in raw_tools:
        name = _langgraph_tool_name(item)
        # Preserve provider-native tool specifications that do not expose a function name.
        if name is None:
            unnamed.append(item)
        else:
            by_name.setdefault(name, []).append(item)
    selected: list[Any] = []
    for name in visible:
        selected.extend(by_name.get(name, ()))
    selected.extend(unnamed)
    return selected


def _resolve_langgraph_model_override(
    current_model: Any, target: Any
) -> tuple[Any, Any | None]:
    """Resolve a LangGraph model override from a ModelConnector, BaseChatModel, or model name."""
    from langchain_core.language_models import BaseChatModel

    # Build Harnest ModelConnector overrides inside LangGraph scope and mark them transient.
    if isinstance(target, ModelConnector):
        with framework_scope("langgraph"):
            built = target.build()
        if not isinstance(built, BaseChatModel):
            raise ModelLifecycleError(
                "before_model LangGraph ModelConnector override must build a BaseChatModel"
            )
        return built, built
    # Caller-provided BaseChatModel instances are used directly without transferring cleanup.
    if isinstance(target, BaseChatModel):
        return target, None
    if isinstance(target, str):
        return _resolve_langgraph_model_name(current_model, target)
    raise ModelLifecycleError(
        "before_model LangGraph model override must be a model name, ModelConnector, or BaseChatModel"
    )


def _resolve_langgraph_model_name(
    current_model: Any, name: str
) -> tuple[Any, Any | None]:
    """Resolve a string model override while preserving ChatLiteLLM gateway settings when active."""
    # Copy an existing ChatLiteLLM so custom api_base, api_key, and transport client survive.
    if sdk_isinstance(current_model, "langchain_litellm", "ChatLiteLLM"):
        return (
            current_model.model_copy(update={"model": name, "model_name": name}),
            None,
        )
    # Route provider-qualified LiteLLM strings through Harnest's LangGraph LiteLLM adapter.
    if "/" in name:
        try:
            connector = LiteLLMModel(name)
        except ValueError as error:
            raise ModelLifecycleError(str(error)) from error
        with framework_scope("langgraph"):
            built = connector.build()
        return built, built
    from langchain.chat_models import init_chat_model

    return init_chat_model(name), None


def _updated_langgraph_system_message(
    system: Any, directives: tuple[str, ...]
) -> Any | None:
    """Append deduplicated per-call directives to a LangChain SystemMessage without mutating state."""
    from langchain_core.messages import SystemMessage

    pending = _dedupe_langgraph_directives(system, directives)
    # Return None when every directive is already present so request.override is skipped.
    if not pending:
        return None
    text = "\n\n".join(pending)
    if system is None:
        return SystemMessage(content=text)
    content = getattr(system, "content", None)
    if isinstance(content, str):
        combined = f"{content}\n\n{text}" if content else text
        return system.model_copy(update={"content": combined})
    if isinstance(content, list):
        combined = [*content, *({"type": "text", "text": item} for item in pending)]
        return system.model_copy(update={"content": combined})
    raise ModelLifecycleError(
        "before_model cannot append directives to unsupported LangGraph system message content"
    )


def _dedupe_langgraph_directives(
    system: Any, directives: tuple[str, ...]
) -> tuple[str, ...]:
    """Exclude directives already present in the current SystemMessage or duplicated in the tuple."""
    seen = _existing_langgraph_system_texts(system)
    pending: list[str] = []
    for item in directives:
        if item not in seen:
            seen.add(item)
            pending.append(item)
    return tuple(pending)


def _existing_langgraph_system_texts(system: Any) -> set[str]:
    """Collect existing directive text fragments from a SystemMessage's string or block-list content."""
    texts: set[str] = set()
    if system is None:
        return texts
    content = getattr(system, "content", None)
    if isinstance(content, str):
        texts.add(content)
        texts.update(content.split("\n\n"))
        return texts
    if isinstance(content, list):
        for block in content:
            fragment = _content_block_text(block)
            if fragment:
                texts.add(fragment)
                texts.update(fragment.split("\n\n"))
    return texts


def _message_text(value: Any) -> str:
    """Extract concatenated text content from a LangChain message."""
    content = getattr(value, "content", "")
    if isinstance(content, str):
        return content
    if not isinstance(content, list):
        return ""
    return "".join(_content_block_text(block) for block in content)


def _content_block_text(value: Any) -> str:
    """Extract text from one string or dict content block."""
    if isinstance(value, str):
        return value
    if isinstance(value, dict) and isinstance(value.get("text"), str):
        return value["text"]
    return ""


def _replace_langgraph_message_text(message: Any, text: str) -> Any:
    """Copy a LangChain message with replaced text while preserving metadata and non-text blocks."""
    content = getattr(message, "content", None)
    if isinstance(content, str):
        return message.model_copy(update={"content": text})
    if not isinstance(content, list):
        raise ModelLifecycleError("model hook cannot add text to a non-text LangGraph message")
    replacement = _replace_content_block_text(content, text)
    return message.model_copy(update={"content": replacement})


def _replace_content_block_text(content: list[Any], text: str) -> list[Any]:
    """Replace the first text block in a multipart message and blank subsequent text blocks."""
    replaced = False
    result = []
    for block in content:
        current = _content_block_text(block)
        if not current and not _is_text_content_block(block):
            result.append(block)
            continue
        value = text if not replaced else ""
        result.append(_updated_content_block(block, value))
        replaced = True
    if not replaced:
        raise ModelLifecycleError("model hook cannot add text to a non-text LangGraph message")
    return result


def _is_text_content_block(value: Any) -> bool:
    """Report whether a content block carries editable text."""
    return isinstance(value, str) or (
        isinstance(value, dict) and value.get("type") in {"text", "text_delta"} and "text" in value
    )


def _updated_content_block(value: Any, text: str) -> Any:
    """Return an updated copy of one string or text dict content block."""
    if isinstance(value, str):
        return text
    return {**value, "text": text}


def _langgraph_response_view(value: Any) -> ModelCallResponse:
    """Project a LangChain ModelResponse into a portable ModelCallResponse."""
    return ModelCallResponse("".join(_message_text(item) for item in value.result))


def _langgraph_short_response(value: ModelCallResponse) -> Any:
    """Wrap a short-circuited portable ModelCallResponse as a LangChain ModelResponse."""
    from langchain.agents.middleware.types import ModelResponse
    from langchain_core.messages import AIMessage

    return ModelResponse(result=[AIMessage(content=value.text)])


def _apply_langgraph_response(native: Any, updated: ModelCallResponse) -> Any:
    """Return a copied LangChain ModelResponse with updated visible text."""
    text_indices = [
        index for index, message in enumerate(native.result) if _message_has_text(message)
    ]
    if not text_indices:
        raise ModelLifecycleError("after_model cannot add text to a non-text LangGraph response")
    messages = list(native.result)
    first = text_indices[0]
    messages[first] = _replace_langgraph_message_text(messages[first], updated.text)
    for index in text_indices[1:]:
        messages[index] = _replace_langgraph_message_text(messages[index], "")
    return type(native)(result=messages, structured_response=native.structured_response)


def _message_has_text(value: Any) -> bool:
    """Report whether a LangChain message contains at least one editable text block."""
    content = getattr(value, "content", None)
    if isinstance(content, str):
        return True
    return isinstance(content, list) and any(_is_text_content_block(block) for block in content)

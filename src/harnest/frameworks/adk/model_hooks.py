"""Adapt portable model lifecycle hooks to one ADK plugin."""

from __future__ import annotations

from collections.abc import Mapping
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
from ...model import ModelConnector, resolve_model
from ...model_hooks import (
    ModelLifecycleError,
    ModelLifecyclePipeline,
    active_hidden_model_tools,
    current_model_context,
    current_server_state,
    hidden_tools_for,
    record_hidden_model_tools,
)
from ...model_lifecycle import close_litellm_lifecycles
from ...stored_media_view import VIEW_STORED_FILE
from ..context import framework_scope
from .agent_scope import clear_adk_model_override, set_adk_model_override


# Tools that a framework or Harnest adds; hooks neither list nor hide them.
_ADK_INTERNAL_TOOLS = frozenset({"set_model_response", VIEW_STORED_FILE})


def _adk_plugin(pipeline: ModelLifecyclePipeline) -> Any:
    """Build one ADK BasePlugin that applies portable model hooks and defense-in-depth tool checks."""
    from google.adk.plugins.base_plugin import BasePlugin

    pending: ContextVar[str | None] = ContextVar("adk_journal", default=None)
    fallback_hidden: ContextVar[dict[str | None, frozenset[str]] | None] = ContextVar(
        "adk_hidden_tools", default=None
    )
    invocation_hidden: dict[tuple[str, str | None], frozenset[str]] = {}
    transient_models: dict[str | None, list[Any]] = {}

    async def cleanup_invocation(invocation_context: Any) -> None:
        """Release per-invocation override, hidden-tool records, and transient LiteLLM lifecycles."""
        clear_adk_model_override()
        inv_id = getattr(invocation_context, "invocation_id", None)
        _clear_invocation_hidden(invocation_hidden, inv_id)
        await _close_transient_models(transient_models, inv_id)

    class PortableModelPlugin(BasePlugin):
        """Translate ADK model and tool callbacks into portable Harnest lifecycle operations."""

        def __init__(self) -> None:
            """Register under Harnest's reserved portable model lifecycle plugin name."""
            super().__init__(name="_harnest_portable_model_lifecycle")

        async def before_model_callback(
            self, *, callback_context: Any, llm_request: Any
        ) -> Any:
            """Run before_model policy hooks, check replay journal, and apply request overrides."""
            agent_name = getattr(callback_context, "agent_name", None)
            inv_id = getattr(callback_context, "invocation_id", None)
            with activate_agent_scope(agent_name):
                clear_adk_model_override()
                # Close any transient model from an earlier turn now that its stream has finished.
                await _close_transient_models(transient_models, inv_id)
                original = _adk_request(llm_request)
                lifecycle_ctx = _adk_context(callback_context)
                updated, short = await pipeline._before(lifecycle_ctx, original)
                _store_adk_hidden_tools(
                    invocation_hidden,
                    fallback_hidden,
                    inv_id=inv_id,
                    agent_name=agent_name,
                    hidden=hidden_tools_for(original, updated),
                )
                # Short-circuit skips journaling and provider invocation altogether.
                if short is not None:
                    pending.set(None)
                    return _adk_response(short)
                # Compute the journal key after before_model mutations so replays reflect policy.
                key = model_key(
                    agent_name,
                    updated.model,
                    updated.messages,
                    tools=updated.tools,
                    system_directives=updated.system_directives,
                )
                pending.set(key)
                saved = await model_read(key)
                # Return recorded native response immediately without constructing transient models.
                if saved is not None:
                    from google.adk.models.llm_response import LlmResponse

                    return LlmResponse.model_validate(saved)
                override_model, is_transient = _apply_adk_request(
                    llm_request, original, updated
                )
                # Bind BaseLlm overrides for ManagedScopeLlmAgent.canonical_model_async to consume.
                if override_model is not None:
                    set_adk_model_override(
                        override_model, agent_name=agent_name, invocation_id=inv_id
                    )
                    if is_transient:
                        transient_key = inv_id if isinstance(inv_id, str) else None
                        transient_models.setdefault(transient_key, []).append(
                            override_model
                        )
                return None

        async def after_model_callback(
            self, *, callback_context: Any, llm_response: Any
        ) -> Any:
            """Record completed journal responses and run portable after_model hooks."""
            agent_name = getattr(callback_context, "agent_name", None)
            with activate_agent_scope(agent_name):
                clear_adk_model_override()
                # Partial responses are transport fragments, never replay targets.
                if (
                    pending.get()
                    and not getattr(llm_response, "partial", False)
                    and not getattr(llm_response, "error_code", None)
                ):
                    await model_write(
                        pending.get(),
                        agent_name,
                        llm_response.model_dump(mode="json"),
                    )
                    pending.set(None)
                original = _adk_response_view(llm_response)
                updated = await pipeline._after(_adk_context(callback_context), original)
                return None if updated == original else _apply_adk_response(llm_response, updated)

        async def on_model_error_callback(
            self, *, callback_context: Any, llm_request: Any, error: Exception
        ) -> Any:
            """Clear any unconsumed model override and notify on_model_error listeners."""
            del llm_request
            with activate_agent_scope(getattr(callback_context, "agent_name", None)):
                clear_adk_model_override()
                await pipeline._notify(_adk_context(callback_context), error)
                return None

        async def before_tool_callback(
            self, *, tool: Any, tool_args: dict[str, Any], tool_context: Any
        ) -> Any:
            """Fail closed if a model attempts to execute a tool hidden by before_model."""
            del tool_args
            tool_name = getattr(tool, "name", None)
            # Ignore unnamed tool placeholders; hidden checks match declared names only.
            if not isinstance(tool_name, str) or not tool_name:
                return None
            inv_id = getattr(tool_context, "invocation_id", None)
            agent_name = getattr(tool_context, "agent_name", None)
            hidden = _lookup_adk_hidden_tools(
                invocation_hidden, fallback_hidden, inv_id=inv_id, agent_name=agent_name
            )
            # Block hallucinated or replayed calls to tools hidden from the model on this turn.
            if tool_name in hidden:
                raise ModelLifecycleError(
                    f"tool {tool_name!r} is hidden for this model call"
                )
            return None

        async def after_run_callback(self, *, invocation_context: Any) -> None:
            """Release per-invocation state and transient model lifecycles after run completion."""
            await cleanup_invocation(invocation_context)

        async def on_run_error_callback(
            self, *, invocation_context: Any, error: Exception
        ) -> None:
            """Release per-invocation state and transient model lifecycles on run failure."""
            del error
            await cleanup_invocation(invocation_context)

    return PortableModelPlugin()


def _store_adk_hidden_tools(
    invocation_hidden: dict[tuple[str, str | None], frozenset[str]],
    fallback_hidden: ContextVar[dict[str | None, frozenset[str]] | None],
    *,
    inv_id: Any,
    agent_name: str | None,
    hidden: frozenset[str],
) -> None:
    """Persist per-turn hidden tools across both invocation-scoped and ADK-scoped lookups."""
    record_hidden_model_tools(agent_name, hidden, fallback=fallback_hidden)
    # Also key by ADK's native invocation_id so direct ADKRuntimeDriver runs work across child tasks.
    if isinstance(inv_id, str) and inv_id:
        key = (inv_id, agent_name)
        if hidden:
            invocation_hidden[key] = hidden
        else:
            invocation_hidden.pop(key, None)


def _lookup_adk_hidden_tools(
    invocation_hidden: dict[tuple[str, str | None], frozenset[str]],
    fallback_hidden: ContextVar[dict[str | None, frozenset[str]] | None],
    *,
    inv_id: Any,
    agent_name: str | None,
) -> frozenset[str]:
    """Read the hidden tool set recorded by the latest before_model call for this agent."""
    # Prefer ADK's invocation-scoped table when native invocation_id is present.
    if isinstance(inv_id, str) and inv_id:
        recorded = invocation_hidden.get((inv_id, agent_name))
        if recorded is not None:
            return recorded
    return active_hidden_model_tools(agent_name, fallback=fallback_hidden)


def _clear_invocation_hidden(
    invocation_hidden: dict[tuple[str, str | None], frozenset[str]], inv_id: Any
) -> None:
    """Remove every hidden-tool entry belonging to a finished ADK invocation."""
    # Skip cleanup when no native invocation identifier was provided.
    if not isinstance(inv_id, str) or not inv_id:
        return
    for key in tuple(invocation_hidden):
        if key[0] == inv_id:
            invocation_hidden.pop(key, None)


async def _close_transient_models(
    transient_models: dict[str | None, list[Any]], inv_id: Any
) -> None:
    """Close transient ModelConnector lifecycles created for previous turns of this invocation."""
    key = inv_id if isinstance(inv_id, str) else None
    models = transient_models.pop(key, ())
    for model in models:
        await close_litellm_lifecycles(model)


def _adk_context(value: Any) -> ModelLifecycleContext:
    """Build a frozen ModelLifecycleContext enriched with public ADK state and server_state."""
    current = current_model_context("adk")
    updates: dict[str, Any] = {
        name: getattr(value, name, None)
        for name in ("invocation_id", "user_id", "session_id")
        if getattr(current, name) is None and getattr(value, name, None) is not None
    }
    # ADK's callback context identifies the agent executing this particular
    # model call. It must replace the invocation-level root name for managed
    # subagents, while authenticated invocation ownership remains fill-only.
    agent_name = getattr(value, "agent_name", None)
    if agent_name is not None:
        updates["agent_name"] = agent_name
    updates["state"] = _extract_adk_state(value)
    enriched = replace(current, **updates)
    return replace(enriched, server_state=current_server_state(enriched))


def _extract_adk_state(callback_context: Any) -> Mapping[str, Any]:
    """Read filtered public state from an ADK CallbackContext without mutating live session state."""
    raw_state = getattr(callback_context, "state", None)
    to_dict = getattr(raw_state, "to_dict", None)
    # ADK's State proxy exposes to_dict() rather than implementing collections.abc.Mapping.
    if callable(to_dict):
        native = to_dict()
    elif isinstance(raw_state, Mapping):
        native = raw_state
    else:
        native = {}
    return _selection_state(native if isinstance(native, Mapping) else {})


def _adk_request(value: Any) -> ModelCallRequest:
    """Project an ADK LlmRequest into a portable ModelCallRequest."""
    tools_dict = getattr(value, "tools_dict", None)
    # Exclude ADK's internal structured-output bookkeeping tool from user-facing tool lists.
    tools = (
        tuple(
            name
            for name in tools_dict
            if name not in _ADK_INTERNAL_TOOLS
        )
        if isinstance(tools_dict, Mapping)
        else None
    )
    return ModelCallRequest(
        model=getattr(value, "model", None),
        messages=tuple(
            ModelMessage(getattr(content, "role", "user") or "user", _parts_text(content))
            for content in value.contents
        ),
        tools=tools,
    )


def _apply_adk_request(
    value: Any, original: ModelCallRequest, updated: ModelCallRequest
) -> tuple[Any | None, bool]:
    """Apply validated before_model mutations to an ADK LlmRequest and return any BaseLlm override."""
    _apply_adk_messages(value, original, updated)
    # Filter tools only when an explicit tool inventory changed.
    if updated.tools is not None and updated.tools != original.tools:
        _apply_adk_tools(value, updated.tools)
    # Append per-call system directives without touching session state.
    if updated.system_directives:
        _apply_adk_directives(value, updated.system_directives)
    return _apply_adk_model_override(value, original, updated)


def _apply_adk_messages(
    value: Any, original: ModelCallRequest, updated: ModelCallRequest
) -> None:
    """Apply in-place text edits to ADK Content messages while preserving roles and non-text parts."""
    # Reject structural message additions or removals that would desync ADK conversation history.
    if len(updated.messages) != len(original.messages):
        raise ModelLifecycleError("before_model cannot add or remove ADK messages")
    for content, before, after in zip(value.contents, original.messages, updated.messages):
        # Preserve message roles so tool responses and turns stay structurally valid.
        if before.role != after.role:
            raise ModelLifecycleError("before_model cannot change ADK message roles")
        if before.text != after.text:
            _replace_parts_text(content, after.text, phase="before_model")


def _apply_adk_tools(value: Any, visible_tools: tuple[str, ...]) -> None:
    """Filter both llm_request.tools_dict and llm_request.config.tools while preserving internal tools."""
    allowed = set(visible_tools) | _ADK_INTERNAL_TOOLS
    tools_dict = getattr(value, "tools_dict", None)
    if isinstance(tools_dict, dict):
        filtered = {name: tools_dict[name] for name in visible_tools if name in tools_dict}
        # allow_tools() must not break output_schema responses, nor hide the tool
        # that the notes for earlier stored files already refer to.
        for name in _ADK_INTERNAL_TOOLS & tools_dict.keys():
            filtered[name] = tools_dict[name]
        value.tools_dict = filtered
    _filter_adk_config_tools(getattr(value, "config", None), allowed)


def _filter_adk_config_tools(config: Any, allowed: set[str]) -> None:
    """Filter ADK function declarations and drop empty function-only Tool containers."""
    tool_groups = getattr(config, "tools", None)
    # Leave config untouched when no provider tool declarations are configured.
    if not tool_groups:
        return
    filtered_groups: list[Any] = []
    for group in tool_groups:
        declarations = getattr(group, "function_declarations", None)
        # Keep non-function provider tools (such as Google Search or code execution) intact.
        if declarations is None:
            filtered_groups.append(group)
            continue
        kept = [
            declaration
            for declaration in declarations
            if getattr(declaration, "name", None) in allowed
        ]
        if kept:
            filtered_groups.append(_copy_tool_group(group, kept))
        elif _has_non_function_tool(group):
            # Drop only function declarations when the same Tool also carries a built-in provider tool.
            filtered_groups.append(_copy_tool_group(group, None))
    config.tools = filtered_groups


def _copy_tool_group(group: Any, declarations: list[Any] | None) -> Any:
    """Return a copy of one ADK Tool entry with updated function_declarations when possible."""
    copier = getattr(group, "model_copy", None)
    if callable(copier):
        return copier(update={"function_declarations": declarations})
    group.function_declarations = declarations
    return group


def _has_non_function_tool(tool_group: Any) -> bool:
    """Report whether an ADK Tool object includes any non-function provider tool fields."""
    dumper = getattr(tool_group, "model_dump", None)
    if callable(dumper):
        return any(key != "function_declarations" for key in dumper(exclude_none=True))
    # Support duck-typed test stubs by inspecting non-None attributes outside function_declarations.
    fields = getattr(tool_group, "__dict__", {})
    return any(
        key != "function_declarations" and value is not None
        for key, value in fields.items()
    )


def _apply_adk_directives(value: Any, directives: tuple[str, ...]) -> None:
    """Append deduplicated per-call directives to ADK system_instruction across all supported shapes."""
    from google.genai import types

    # Create a config container on demand when the incoming LlmRequest omitted one.
    if value.config is None:
        value.config = types.GenerateContentConfig()
    existing = value.config.system_instruction
    pending = _dedupe_adk_directives(existing, directives)
    # Skip mutation when every requested directive is already present.
    if not pending:
        return
    value.config.system_instruction = _merge_adk_system_instruction(
        existing, pending, types
    )


def _dedupe_adk_directives(
    existing: Any, directives: tuple[str, ...]
) -> tuple[str, ...]:
    """Filter out directives already present in system_instruction or repeated in the tuple."""
    seen = _existing_adk_instruction_texts(existing)
    pending: list[str] = []
    for item in directives:
        if item not in seen:
            seen.add(item)
            pending.append(item)
    return tuple(pending)


def _existing_adk_instruction_texts(existing: Any) -> set[str]:
    """Collect existing directive text fragments across None, str, list, Content, and Part shapes."""
    texts: set[str] = set()
    if existing is None:
        return texts
    if isinstance(existing, str):
        texts.add(existing)
        texts.update(existing.split("\n\n"))
        return texts
    if isinstance(existing, list):
        for item in existing:
            texts.update(_existing_adk_instruction_texts(item))
        return texts
    parts = getattr(existing, "parts", None)
    if parts is not None:
        for part in parts:
            texts.update(_existing_adk_instruction_texts(part))
        return texts
    text = getattr(existing, "text", None)
    if isinstance(text, str):
        texts.add(text)
        texts.update(text.split("\n\n"))
    return texts


def _merge_adk_system_instruction(
    existing: Any, pending: tuple[str, ...], types: Any
) -> Any:
    """Combine pending directives with existing ADK system_instruction without mutating shared inputs."""
    joined = "\n\n".join(pending)
    # Populate empty or absent system instructions directly as text.
    if existing is None or existing == "":
        return joined
    if isinstance(existing, str):
        return f"{existing}\n\n{joined}"
    # Preserve list-shaped instructions as a copied list so shared configs are never mutated.
    if isinstance(existing, list):
        return [*existing, *pending]
    # Preserve Content-shaped instructions by copying parts and appending text Parts.
    if hasattr(existing, "parts"):
        parts = [*(existing.parts or ()), *(types.Part(text=item) for item in pending)]
        copier = getattr(existing, "model_copy", None)
        if callable(copier):
            return copier(update={"parts": parts})
        return types.Content(role=getattr(existing, "role", None), parts=parts)
    # Preserve single Part or File instructions by promoting to a list with appended directives.
    return [existing, *pending]


def _apply_adk_model_override(
    value: Any, original: ModelCallRequest, updated: ModelCallRequest
) -> tuple[Any | None, bool]:
    """Apply string, ModelConnector, or BaseLlm overrides to an ADK LlmRequest."""
    # Leave model untouched when before_model did not alter the requested model.
    if updated.model == original.model:
        return None, False
    # String and None updates adjust llm_request.model directly on the configured adapter.
    if updated.model is None or isinstance(updated.model, str):
        value.model = updated.model
        return None, False
    from google.adk.models.base_llm import BaseLlm

    # Build Harnest ModelConnector overrides inside ADK scope and mark them transient for cleanup.
    if isinstance(updated.model, ModelConnector):
        with framework_scope("adk"):
            resolved = resolve_model(updated.model)
        if not isinstance(resolved, BaseLlm):
            raise ModelLifecycleError(
                "before_model ADK ModelConnector override must build a BaseLlm"
            )
        value.model = resolved.model
        return resolved, True
    # Direct ADK BaseLlm instances are caller-owned and not closed by the plugin.
    if isinstance(updated.model, BaseLlm):
        value.model = updated.model.model
        return updated.model, False
    raise ModelLifecycleError(
        "before_model ADK model override must be a model name, ModelConnector, or BaseLlm"
    )


def _parts_text(content: Any) -> str:
    """Concatenate text parts from an ADK Content message."""
    return "".join(
        part.text
        for part in getattr(content, "parts", ())
        if isinstance(getattr(part, "text", None), str)
    )


def _replace_parts_text(content: Any, text: str, *, phase: str) -> None:
    """Replace existing ADK text while preserving the responsible hook phase."""

    text_parts = [part for part in content.parts if isinstance(getattr(part, "text", None), str)]
    if not text_parts:
        raise ModelLifecycleError(f"{phase} cannot add text to a non-text ADK message")
    text_parts[0].text = text
    for part in text_parts[1:]:
        part.text = ""


def _adk_response_view(value: Any) -> ModelCallResponse:
    """Project an ADK LlmResponse into a portable ModelCallResponse."""
    return ModelCallResponse(_parts_text(getattr(value, "content", None)))


def _adk_response(value: ModelCallResponse) -> Any:
    """Wrap a short-circuited portable ModelCallResponse as an ADK LlmResponse."""
    from google.adk.models.llm_response import LlmResponse
    from google.genai import types

    return LlmResponse(content=types.Content(role="model", parts=[types.Part(text=value.text)]))


def _apply_adk_response(native: Any, updated: ModelCallResponse) -> Any:
    """Return a copied ADK LlmResponse with updated visible text."""
    replacement = native.model_copy(deep=True)
    if replacement.content is None:
        raise ModelLifecycleError("after_model cannot add text to an empty ADK response")
    _replace_parts_text(replacement.content, updated.text, phase="after_model")
    return replacement

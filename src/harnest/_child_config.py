"""Save runtime agent settings and resolve capabilities from the current compilation."""

from __future__ import annotations

from collections.abc import Iterator, Mapping
from contextlib import contextmanager
from contextvars import ContextVar
from dataclasses import dataclass, field, fields
import inspect
import json
from pathlib import Path
from typing import Any

from ._durability_config import RunPolicy
from ._subagent import SubAgentError

_SETTINGS = ("name", "instruction", "description", "history", "output_key", "generate_content_config")
_POLICY = ("journal_tools", "journal_models", "retention", "max_attempts", "lease_seconds")
_UNSUPPORTED = ("mcp", "sandboxes", "input_schema", "output_schema", "skill_selection")
# Allow generation parameters only. Transport, credentials and callbacks stay in code.
_GENERATION = frozenset({
    "temperature", "top_p", "seed", "max_tokens", "max_completion_tokens", "stop",
    "reasoning_effort", "presence_penalty", "frequency_penalty", "timeout",
})
_CURRENT: ContextVar[Bindings | None] = ContextVar("child_bindings", default=None)


@dataclass
class Bindings:
    """Keep Python capabilities in the deployment, never inside stored configuration."""

    root: Path
    tools: dict[str, Any] = field(default_factory=dict)
    models: dict[str, Any] = field(default_factory=dict)


@contextmanager
def collect_bindings(root: Path) -> Iterator[Bindings]:
    """Collect declarations as authored code loads, without scanning module namespaces."""
    bindings = Bindings(root)
    token = _CURRENT.set(bindings)
    try:
        yield bindings
    finally:
        _CURRENT.reset(token)


def register_tool(tool: Any) -> None:
    """Key a declared tool by its project-relative source and qualified name."""
    bindings = _CURRENT.get()
    if bindings is None:
        return
    function = inspect.unwrap(tool)
    if not inspect.isfunction(function) or "<locals>" in function.__qualname__:
        return
    source = Path(function.__code__.co_filename)
    module = str(source.relative_to(bindings.root)) if source.is_relative_to(bindings.root) else function.__module__
    bindings.tools[f"{module}:{function.__qualname__}"] = tool


def register_model(agent: Any) -> None:
    """Keep a deployed native model addressable without serializing the client or its keys."""
    bindings = _CURRENT.get()
    if bindings is not None and not isinstance(agent.model, str):
        bindings.models.setdefault(agent.name, agent.model)


def _reference(values: Mapping[str, Any], value: Any, role: str) -> str:
    """Only accept references the deployment can resolve again after startup."""
    for key, bound in values.items():
        if bound is value:
            return key
    raise SubAgentError(f"Cannot recover this {role}. Use a model ID and tools registered when the application loads.")


def _model(value: Any, bindings: Bindings) -> Any:
    """Encode portable models directly and keep custom providers behind a trusted reference."""
    from .model import LiteLLMModel

    if isinstance(value, str):
        return value
    if type(value) is LiteLLMModel and value.lifecycle is None and value.completion_args.keys() <= _GENERATION:
        return {"litellm": value.model, "options": dict(value.completion_args), "prompt_cache": value.prompt_cache}
    return {"ref": _reference(bindings.models, value, "model")}


def _restore_model(data: Any, bindings: Bindings) -> Any:
    """Never allow a saved record to configure a client, credential or endpoint."""
    from .model import LiteLLMModel

    if isinstance(data, str):
        return data
    if "ref" in data:
        return bindings.models[data["ref"]]
    if not data["options"].keys() <= _GENERATION:
        raise SubAgentError("Unsupported saved model options")
    return LiteLLMModel(data["litellm"], prompt_cache=data["prompt_cache"], **data["options"])


def _settings(agent: Any, bindings: Bindings) -> dict[str, Any]:
    """Persist model IDs and generation settings without dumping opaque clients."""
    tokens = agent.token_policy
    return {
        **{key: getattr(agent, key) for key in _SETTINGS},
        "model": _model(agent.model, bindings),
        "token_policy": {f.name: getattr(tokens, f.name) for f in fields(tokens)} if tokens else None,
    }


def _snapshot(agent: Any, bindings: Bindings) -> dict[str, Any]:
    """Describe a managed agent tree using only explicit, portable fields."""
    from .agent import AgentDefinition

    if not isinstance(agent, AgentDefinition):
        raise SubAgentError("Runtime recovery requires managed subagents")
    for name in _UNSUPPORTED:
        if getattr(agent, name):
            raise SubAgentError(f"Runtime recovery cannot reconstruct {name}")
    return {
        **_settings(agent, bindings),
        "tools": [_reference(bindings.tools, tool, "tool") for tool in agent.tools],
        "policy": {key: getattr(agent, key) for key in _POLICY} if isinstance(agent, RunPolicy) else None,
        "subagents": [_snapshot(child, bindings) for child in agent.subagents],
    }


def snapshot(agent: Any, bindings: Bindings) -> dict[str, Any]:
    """Validate and detach the configuration before creating a private session."""
    value = {"version": 1, "agent": _snapshot(agent, bindings)}
    try:
        return json.loads(json.dumps(value, allow_nan=False))
    except (TypeError, ValueError) as exc:
        raise SubAgentError("Durable SubAgent settings must be JSON-compatible") from exc


def _restore(data: dict[str, Any], bindings: Bindings) -> Any:
    """Construct ordinary and durable descendants through their public validators."""
    from .agent import AgentDefinition
    from .durable import Agent
    from .tokens import TokenPolicy

    policy = data["policy"]
    options = {key: data[key] for key in _SETTINGS}
    if policy is not None:
        options.update({key: policy[key] for key in _POLICY})
    return (Agent if policy is not None else AgentDefinition)(
        **options,
        model=_restore_model(data["model"], bindings),
        token_policy=TokenPolicy(**data["token_policy"]) if data["token_policy"] else None,
        tools=[bindings.tools[key] for key in data["tools"]],
        subagents=[_restore(child, bindings) for child in data["subagents"]],
    )


def restore(config: dict[str, Any], bindings: Bindings) -> Any:
    """Reject unknown formats and missing capabilities before lowering any agent."""
    if config["version"] != 1 or config["agent"]["policy"] is None:
        raise SubAgentError("Unsupported durable SubAgent configuration")
    try:
        return _restore(config["agent"], bindings)
    except KeyError as exc:
        raise SubAgentError("Missing durable SubAgent setting or deployment binding") from exc

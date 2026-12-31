"""Zero-dependency Python Agent, Graph, Model, and lifecycle IR authoring in harnest.sdk."""

from __future__ import annotations

from collections.abc import Callable, Iterable, Mapping
from typing import Any, Unpack

from .portable import FIELDS, OutputPolicy, PortableAgentOptions, PortableModelOptions, RuntimeOptions
from .providers import _ProviderMixin

from . import UnitDefinition, hook

START = "START"
END = "END"

LIFECYCLE_PHASES: frozenset[str] = frozenset({
    "authenticate",
    "before_invoke",
    "after_invoke",
    "on_event",
    "on_error",
    "before_model",
    "after_model",
    "on_model_error",
    "before_tool",
    "after_tool",
    "on_tool_error",
    "http_scope",
    "before_create_session",
    "before_list_sessions",
    "session_created",
    "before_http",
    "after_http",
    "on_http_error",
    "http_agent_principal",
    "before_mcp",
    "after_mcp",
    "on_mcp_error",
    "feedback_configure",
    "feedback_before",
    "feedback_after",
    "feedback_on_error",
    "online_eval",
})


class _AppRegistry:
    """Collects Models, Agents, Graphs, inline Units, and lifecycle hooks declared during module import."""

    def __init__(self) -> None:
        self.reset()

    def reset(self) -> None:
        """Clear all registered app declarations for isolated test runs and reloads."""
        self.models: dict[str, Model] = {}
        self.agents: dict[str, Agent] = {}
        self.subagent_ids: set[str] = set()
        self.graphs: dict[str, Graph] = {}
        self.units: dict[str, UnitDefinition] = {}
        self.runtime_hooks: dict[str, list[dict[str, Any]]] = {}
        self.features: dict[str, dict[str, Any]] = {}
        self.model_roles: dict[str, Model] = {}
        self.bindings: dict[str, dict[str, str]] = {}
        self.resources: dict[str, dict[str, Any]] = {}

    def has_declarations(self) -> bool:
        """Report whether any code-first app object or lifecycle hook was registered."""
        return bool(self.models or self.agents or self.graphs or self.runtime_hooks or self.features or self.bindings or self.resources)


_REGISTRY = _AppRegistry()


def reset_app_registry() -> None:
    """Reset the process-wide Python app authoring registry."""
    _REGISTRY.reset()


def get_app_registry() -> _AppRegistry:
    """Return the active Python app authoring registry."""
    return _REGISTRY


def _register_callable_unit(item: Any, *, expected_kind: str = "tool") -> str:
    """Normalize a UnitDefinition, callable, or string name into a registered unit name."""
    if isinstance(item, str):
        name = item.strip()
        if not name:
            raise ValueError(f"{expected_kind} reference string must be non-empty")
        return name
    from .loader import _coerce_unit_object, _unwrap_unit_handlers

    if isinstance(item, UnitDefinition):
        if not item.name:
            raise ValueError(f"{expected_kind} UnitDefinition requires a non-empty name")
        adapted = _unwrap_unit_handlers(item)
        _REGISTRY.units[adapted.name] = adapted
        return adapted.name
    if callable(item) and not isinstance(item, type):
        fn_name = getattr(item, "__name__", "").strip() or expected_kind
        if expected_kind == "hook":
            unit_def = _unwrap_unit_handlers(hook(item, name=fn_name))
        else:
            coerced = _coerce_unit_object(item, fallback_name=fn_name)
            if coerced is None:
                raise TypeError(f"cannot adapt {item!r} into a {expected_kind} unit")
            unit_def = coerced
        _REGISTRY.units[unit_def.name] = unit_def
        return unit_def.name
    raise TypeError(f"expected {expected_kind} name, UnitDefinition, or function, got {type(item).__name__}")


def _options(shape: str, options: Mapping[str, Any]) -> dict[str, Any]:
    """Lower Python options without changing user data, including schema property names."""
    out: dict[str, Any] = {}
    for key, value in options.items():
        wire = FIELDS[shape].get(key, key)
        # Reject typos in both keyword arguments and nested policy dictionaries.
        if wire not in FIELDS[shape].values() or wire in out:
            raise TypeError(f"unknown or duplicate {shape} option {key!r}")
        child = wire[0].upper() + wire[1:]
        # Recurse only into typed option groups.
        if child in FIELDS:
            if not isinstance(value, Mapping):
                raise TypeError(f"{key} must be an object")
            value = _options(child, value)
        out[wire] = value
    return out


def _bind_provider(kind: str, name: str, run: Callable[..., Any]) -> None:
    """Bind a project function to an application service as a private unit behind a typed lifecycle.* registrar."""
    # The registry must not replace another service or public unit.
    if kind not in FIELDS["Providers"].values() or not isinstance(name, str) or not name.strip() or not callable(run):
        raise TypeError("invalid provider registration")
    key = f"provider_{kind}_{name.encode().hex()}"
    # Prevent two registrations from silently shadowing the same provider slot.
    if key in _REGISTRY.units:
        raise ValueError(f"{key} is registered more than once")
    _register_callable_unit(hook(run, name=key, description=f"Implements {kind}"), expected_kind="hook")
    _REGISTRY.bindings[key] = {"kind": kind, "name": name}


def configure_app(*, runtime: RuntimeOptions | None = None, **sections: Mapping[str, Any]) -> None:
    """Add canonical IR resources and runtime settings without replacing live units."""
    # Keep arbitrary resource names intact while normalizing typed runtime controls.
    if runtime is not None:
        sections["runtime"] = _options("RuntimeOptions", runtime)
    for section, values in sections.items():
        key = {"mcp_servers": "mcpServers", "remote_agents": "remoteAgents", "data_models": "dataModels"}.get(section, section)
        # Only resource maps can be supplied outside the dedicated builders.
        if key not in {"runtime", "mcpServers", "remoteAgents", "extensions", "sandboxes", "skills", "dataModels", "crons"}:
            raise TypeError(f"invalid app section {section}")
        target = _REGISTRY.resources.setdefault(key, {})
        for name, item in values.items():
            # Reject conflicts with settings that are owned by the runtime or registry.
            if name in target:
                raise ValueError(f"reserved or duplicate {key}.{name}")
            # Workerless targets reference a task or the current agent by design.
            if key == "crons":
                item = _options("ScheduledTarget", item)
                if not (item.get("agentTurn") or item.get("task")):
                    raise ValueError("cron requires an agent turn or task")
                item["name"] = name
            # Normalize Python snake_case MCPOAuth keys to canonical camelCase IR fields without mutating caller dicts.
            if key == "mcpServers" and isinstance(item, Mapping) and isinstance(item.get("oauth"), Mapping):
                item = dict(item)
                item["oauth"] = _options("MCPOAuth", item["oauth"])
            target[name] = item


class Model:
    """Declares an IR model connector using environment references rather than raw secrets."""

    def __init__(
        self,
        name: str = "default",
        *,
        provider: str = "openai_compatible",
        model: str | None = None,
        api_style: str = "chat_completions",
        base_url_env: str | None = None,
        api_key_env: str | None = None,
        model_env: str | None = None,
        temperature: float | None = None,
        max_output_tokens: int | None = None,
        base_url: str | None = None,
        headers_env: Mapping[str, str] | None = None,
        ca_file: str | None = None,
        cert_file: str | None = None,
        key_file: str | None = None,
        **options: Unpack[PortableModelOptions],
    ) -> None:
        """Capture the endpoint and all optional transport and generation settings."""
        self.extra = _options("PortableModelOptions", options)
        self.top_p = self.extra.pop("topP", None)
        clean = name.strip()
        if not clean:
            raise ValueError("Model name must be non-empty")
        self.name = clean
        self.provider = provider
        # Agents get these defaults. A background model must name its own connection instead.
        self.authored = {"model": model, "baseUrlEnv": base_url_env, "apiKeyEnv": api_key_env, "modelEnv": model_env}
        self.model = "gpt-4o" if model is None else model
        self.api_style = api_style
        # Other providers must opt into environment overrides, including endpoint and credentials.
        use_openai = provider.strip().lower() in {"openai", "openai_compatible", "openai-compatible"}
        self.base_url_env = "OPENAI_BASE_URL" if use_openai and base_url_env is None else base_url_env
        self.api_key_env = "OPENAI_API_KEY" if use_openai and api_key_env is None else api_key_env
        self.model_env = "OPENAI_MODEL" if use_openai and model_env is None else model_env
        self.base_url = base_url
        # Header values are environment variable names or ${NAME} templates, never literal secrets.
        self.headers_env = dict(headers_env or {})
        self.tls = {k: v for k, v in (("caFile", ca_file), ("certFile", cert_file), ("keyFile", key_file)) if v}
        self.temperature = temperature
        self.max_output_tokens = max_output_tokens
        _REGISTRY.models[self.name] = self

    def to_ir(self) -> dict[str, Any]:
        """Serialize this Model into a canonical harnest.dev/ir/v1 ModelSpec dictionary."""
        out: dict[str, Any] = {
            "provider": self.provider,
            "apiStyle": self.api_style,
        }
        # Preserve explicitly empty references while omitting unset connection fields.
        refs = {"baseUrlEnv": self.base_url_env, "apiKeyEnv": self.api_key_env, "modelEnv": self.model_env}
        out.update({key: ref for key, ref in refs.items() if ref is not None})
        # A model may also resolve exclusively through its environment reference.
        if self.model:
            out["model"] = self.model
        self._add_connection(out)
        return out

    def role_ir(self) -> dict[str, Any]:
        """Serialize a background model without the agent's defaults, so its requests never carry the agent's key."""
        out: dict[str, Any] = {"provider": self.provider, "apiStyle": self.api_style, "model": self.authored["model"] or ""}
        out.update({name: value for name, value in self.authored.items() if value and name != "model"})
        self._add_connection(out)
        return out

    def _add_connection(self, out: dict[str, Any]) -> None:
        """Add the optional settings that agents and background models share."""
        out.update(self.extra)
        generation = {"topP": self.top_p, "temperature": self.temperature, "maxOutputTokens": self.max_output_tokens}
        optional = {
            "baseUrl": self.base_url,
            "headersEnv": self.headers_env,
            "tls": self.tls,
            "generation": {name: value for name, value in generation.items() if value is not None},
        }
        out.update({name: value for name, value in optional.items() if value})


class Agent:
    """Declares a native Fused loop Agent compiled to agent-ir.json and executed by the Go runtime."""

    def __init__(
        self,
        name: str,
        *,
        instructions: str = "",
        model: Model | str = "default",
        description: str | None = None,
        tools: Iterable[Any] | None = None,
        subagents: Iterable[Agent | str] | None = None,
        mcp_servers: Iterable[str] | None = None,
        skills: Iterable[str] | None = None,
        sandboxes: Iterable[str] | None = None,
        permissions: Iterable[str] | None = None,
        hooks: Mapping[str, Iterable[Any]] | None = None,
        instruction_file: str | None = None,
        output_schema: dict[str, Any] | None = None,
        **options: Unpack[PortableAgentOptions],
    ) -> None:
        """Register the native agent and separate loop controls from other policies."""
        self.extra = _options("PortableAgentOptions", options)
        self.loop = {key: self.extra.pop(key) for key in FIELDS["Loop"].values() if key in self.extra}
        self.max_steps = self.loop.pop("maxSteps", None)
        # An agent has one instruction source.
        if instructions and instruction_file:
            raise ValueError("choose instructions or instruction_file")
        self.instruction_file = instruction_file
        clean = name.strip()
        if not clean:
            raise ValueError("Agent name must be non-empty")
        self.name = clean
        self.instructions = instructions
        self.model_id = model.name if isinstance(model, Model) else str(model).strip() or "default"
        # Ensure referenced model IDs always have a backing ModelSpec in the emitted IR document.
        if self.model_id not in _REGISTRY.models:
            Model(self.model_id)
        self.description = description
        self.tools = [_register_callable_unit(t, expected_kind="tool") for t in (tools or ())]
        self.subagents: list[str] = []
        for sub in subagents or ():
            sub_id = sub.name if isinstance(sub, Agent) else str(sub).strip()
            if sub_id:
                self.subagents.append(sub_id)
                _REGISTRY.subagent_ids.add(sub_id)
        self.mcp_servers = [str(s).strip() for s in (mcp_servers or ()) if str(s).strip()]
        self.skills = [str(s).strip() for s in (skills or ()) if str(s).strip()]
        self.sandboxes = [str(s).strip() for s in (sandboxes or ()) if str(s).strip()]
        self.permissions = [str(p).strip() for p in (permissions or ()) if str(p).strip()]
        self.hooks = _normalize_agent_hooks(hooks)
        self.output_schema = output_schema
        _REGISTRY.agents[self.name] = self

    def to_ir(self) -> dict[str, Any]:
        """Serialize this Agent into a canonical harnest.dev/ir/v1 AgentSpec dictionary."""
        out: dict[str, Any] = {
            "name": self.name,
            "model": self.model_id,
        }
        # Emit inline instructions only when non-empty so omitted instructions inherit instructions.md.
        if self.instructions:
            out["instruction"] = {"inline": self.instructions}
        if self.description:
            out["description"] = self.description
        if self.tools:
            out["tools"] = list(self.tools)
        if self.subagents:
            out["subagents"] = list(self.subagents)
        if self.mcp_servers:
            out["mcp"] = list(self.mcp_servers)
        if self.skills:
            out["skills"] = list(self.skills)
        if self.sandboxes:
            out["sandboxes"] = list(self.sandboxes)
        if self.permissions:
            out["permissions"] = list(self.permissions)
        if self.hooks:
            out["hooks"] = self.hooks
        out.update(self.extra)
        # File references resolve relative to the project on every runtime.
        if self.instruction_file:
            out["instruction"] = {"file": self.instruction_file}
        if self.loop or self.max_steps is not None:
            out["loop"] = dict(self.loop)
            # Preserve the legacy optional max_steps attribute.
            if self.max_steps is not None:
                out["loop"]["maxSteps"] = int(self.max_steps)
        if self.output_schema is not None:
            out["outputSchema"] = self.output_schema
        return out


def _normalize_agent_hooks(hooks: Mapping[str, Iterable[Any]] | None) -> dict[str, list[dict[str, Any]]]:
    """Convert per-agent hook phase mappings into ordered IR HookRefSpec lists."""
    if not hooks:
        return {}
    out: dict[str, list[dict[str, Any]]] = {}
    for phase, items in hooks.items():
        if phase not in LIFECYCLE_PHASES:
            raise ValueError(f"unsupported lifecycle phase {phase!r}")
        refs = [
            {"unit": _register_callable_unit(item, expected_kind="hook"), "order": idx}
            for idx, item in enumerate(items)
        ]
        if refs:
            out[phase] = refs
    return out


class Graph:
    """Declares a deterministic Fused workflow Graph compiled to agent-ir.json and executed by the Go runtime."""

    def __init__(
        self,
        name: str,
        *,
        description: str | None = None,
        max_concurrency: int | None = None,
        output_schema: dict[str, Any] | None = None,
    ) -> None:
        clean = name.strip()
        if not clean:
            raise ValueError("Graph name must be non-empty")
        self.name = clean
        self.description = description
        self.max_concurrency = max_concurrency
        self.output_schema = output_schema
        self.nodes: dict[str, dict[str, Any]] = {}
        self.edges: list[dict[str, Any]] = []
        _REGISTRY.graphs[self.name] = self

    def add_agent(self, node_id: str, target: Agent | str) -> Graph:
        """Add an Agent node to the workflow graph."""
        ref = target.name if isinstance(target, Agent) else str(target).strip()
        self.nodes[node_id] = {"kind": "agent", "ref": ref}
        return self

    def add_unit(self, node_id: str, target: Any) -> Graph:
        """Add a Python/TS/Go/WASM unit function node to the workflow graph."""
        ref = _register_callable_unit(target, expected_kind="tool")
        self.nodes[node_id] = {"kind": "unit", "ref": ref}
        return self

    def add_join(self, node_id: str) -> Graph:
        """Add a fan-in join synchronization barrier node to the workflow graph."""
        self.nodes[node_id] = {"kind": "join"}
        return self

    def add_edge(self, source: str, target: str, *, route: Any = None) -> Graph:
        """Connect source to target, optionally guarded by a route label."""
        edge: dict[str, Any] = {"source": source, "target": target}
        if route is not None:
            edge["route"] = route
        self.edges.append(edge)
        return self

    def to_ir(self) -> dict[str, Any]:
        """Serialize this Graph into a canonical harnest.dev/ir/v1 GraphSpec dictionary."""
        out: dict[str, Any] = {"name": self.name, "nodes": dict(self.nodes), "edges": list(self.edges)}
        if self.description:
            out["description"] = self.description
        if self.max_concurrency is not None:
            out["maxConcurrency"] = int(self.max_concurrency)
        if self.output_schema is not None:
            out["outputSchema"] = self.output_schema
        return out


class _LifecycleNamespace(_ProviderMixin):
    """Unified entry point for everything in lifecycle/: phase hooks, runtime providers, and features."""

    def _bind_provider(self, kind: str, name: str, run: Callable[..., Any]) -> None:
        """Lower a typed provider registration to a private hook unit and IR binding entry."""
        _bind_provider(kind, name, run)

    def _configure_output_policy(self, policy: OutputPolicy) -> None:
        """Record runtime.outputPolicy on the app registry."""
        configure_app(runtime={"output_policy": policy})

    def small_model(self, model: Model) -> None:
        """Connect the model that finds what to remember, and writes summaries and skill drafts."""
        from .features import _register_small_model

        _register_small_model(model)

    def decision_model(self, model: Model) -> None:
        """Connect the model that answers yes/no and choice questions about finished runs."""
        from .features import _register_decision_model

        _register_decision_model(model)

    def memory(
        self,
        *,
        capture: Mapping[str, str] | None = None,
        idle_minutes: float | None = None,
        max_bytes: int | None = None,
        when: Any = None,
        extract: Any = None,
        save: Any = None,
        load: Any = None,
    ) -> None:
        """Connect the project's own memory. Harnest stores nothing, and either hook may be left out."""
        from .features import _register_memory

        _register_memory(
            capture=capture,
            idle_minutes=idle_minutes,
            max_bytes=max_bytes,
            when=when,
            extract=extract,
            save=save,
            load=load,
        )

    def compaction(
        self,
        *,
        keep_messages: int | None = None,
        when: Any = None,
        summarize: Any = None,
    ) -> None:
        """Shorten long conversations with a saved summary. The full conversation stays stored."""
        from .features import _register_compaction

        _register_compaction(keep_messages=keep_messages, when=when, summarize=summarize)

    def evals_improvement(
        self,
        *,
        checks: Mapping[str, str] | None = None,
        pass_score: float | None = None,
        daily_limit: int | None = None,
        version: str | None = None,
        select: Any = None,
        judge: Any = None,
        on_result: Any = None,
    ) -> None:
        """Score finished runs in the background and evaluate cases of `harnest test --evals`."""
        from .features import _register_evals_improvement

        _register_evals_improvement(
            checks=checks,
            pass_score=pass_score,
            daily_limit=daily_limit,
            version=version,
            select=select,
            judge=judge,
            on_result=on_result,
        )

    def skills_improvement(
        self,
        *,
        capture: Any = None,
        decide: Any = None,
        draft: Any = None,
        on_proposal: Any = None,
        scope: str = "agent",
    ) -> None:
        """Turn workflows that the agent repeats into skill drafts."""
        from .features import _register_skills_improvement

        _register_skills_improvement(
            capture=capture,
            decide=decide,
            draft=draft,
            on_proposal=on_proposal,
            scope=scope,
        )

    def on(
        self,
        phase: str,
        fn: Callable[..., Any] | None = None,
        *,
        name: str | None = None,
        order: int = 0,
        description: str | None = None,
        timeout_seconds: int | None = None,
    ) -> Any:
        """Register a function as an app-wide lifecycle hook unit for phase."""
        if phase not in LIFECYCLE_PHASES:
            raise ValueError(f"unsupported lifecycle phase {phase!r}")

        def _decorate(func: Callable[..., Any]) -> UnitDefinition:
            from .loader import _unwrap_unit_handlers

            unit_name = (name or getattr(func, "__name__", "") or f"{phase}_hook").strip()
            unit_def = _unwrap_unit_handlers(
                hook(func, name=unit_name, description=description, timeout_seconds=timeout_seconds)
            )
            _REGISTRY.units[unit_def.name] = unit_def
            refs = _REGISTRY.runtime_hooks.setdefault(phase, [])
            # Avoid duplicate phase registrations when a module is imported multiple times.
            if not any(r["unit"] == unit_def.name for r in refs):
                refs.append({"unit": unit_def.name, "order": int(order)})
            return unit_def

        return _decorate(fn) if fn is not None else _decorate

    def __getattr__(self, phase: str) -> Any:
        """Expose `@lifecycle.<phase>` and `@lifecycle.<phase>(order=...)` for every canonical phase."""
        if phase not in LIFECYCLE_PHASES:
            raise AttributeError(f"lifecycle has no attribute or phase {phase!r}")

        def _phase_decorator(
            fn: Callable[..., Any] | None = None,
            *,
            name: str | None = None,
            order: int = 0,
            description: str | None = None,
            timeout_seconds: int | None = None,
        ) -> Any:
            return self.on(
                phase, fn, name=name, order=order, description=description, timeout_seconds=timeout_seconds
            )

        return _phase_decorator


lifecycle = _LifecycleNamespace()


def select_root_from_modules(modules: list[Any], explicit_symbol: str | None = None) -> Any:
    """Resolve an explicit or conventional Agent/Graph root from loaded Python app modules."""
    if explicit_symbol and modules:
        mod = modules[-1]
        if not hasattr(mod, explicit_symbol):
            raise AttributeError(f"module {mod.__name__!r} has no symbol {explicit_symbol!r}")
        sym = getattr(mod, explicit_symbol)
        if not isinstance(sym, (Agent, Graph)):
            raise TypeError(f"entrypoint {explicit_symbol!r} must be a Fused Agent or Graph, got {type(sym).__name__}")
        return sym

    # Inspect standard root variable names on loaded modules before falling back to registry inference.
    for mod in reversed(modules):
        for attr in ("root_agent", "app", "agent", "graph"):
            if attr in vars(mod):
                val = getattr(mod, attr)
                if not isinstance(val, (Agent, Graph)):
                    raise TypeError(
                        f"{attr!r} in {getattr(mod, '__name__', 'agent.py')} must be a Fused Agent or Graph, got {type(val).__name__}"
                    )
                return val

    if _REGISTRY.graphs:
        return next(reversed(_REGISTRY.graphs.values()))
    top_agents = [a for name, a in _REGISTRY.agents.items() if name not in _REGISTRY.subagent_ids]
    if top_agents:
        return top_agents[-1]
    if _REGISTRY.agents:
        return next(reversed(_REGISTRY.agents.values()))
    return None


def build_app_description(root: Any = None) -> dict[str, Any] | None:
    """Compile registered Python Models, Agents, Graphs, and lifecycle hooks into a describe.app payload."""
    if root is not None and not isinstance(root, (Agent, Graph)):
        raise TypeError(f"root entrypoint must be a Fused Agent or Graph, got {type(root).__name__}")
    # Return None for pure unit-only workers so `describe.app` reports `"app": null` per protocol v1.
    if root is None and not _REGISTRY.has_declarations():
        return None

    doc: dict[str, Any] = {
        **{k: dict(v) for k, v in _REGISTRY.resources.items()},
        "apiVersion": "harnest.dev/ir/v1",
        "capabilities": {"phases": sorted(_REGISTRY.runtime_hooks.keys())},
    }
    if isinstance(root, Agent):
        doc["metadata"] = {"name": root.name}
        if root.description:
            doc["metadata"]["description"] = root.description
        doc["entrypoint"] = {"kind": "agent", "id": root.name}
    elif isinstance(root, Graph):
        doc["metadata"] = {"name": root.name}
        if root.description:
            doc["metadata"]["description"] = root.description
        doc["entrypoint"] = {"kind": "graph", "id": root.name}

    if _REGISTRY.models:
        doc["models"] = {name: m.to_ir() for name, m in _REGISTRY.models.items()}
    if _REGISTRY.agents:
        doc["agents"] = {name: a.to_ir() for name, a in _REGISTRY.agents.items()}
    if _REGISTRY.graphs:
        doc["graphs"] = {name: g.to_ir() for name, g in _REGISTRY.graphs.items()}
    if _REGISTRY.runtime_hooks:
        doc.setdefault("runtime", {})["hooks"] = {phase: list(refs) for phase, refs in _REGISTRY.runtime_hooks.items()}
    # Services are present even on a standalone lifecycle module.
    if _REGISTRY.bindings:
        doc.setdefault("runtime", {})["bindings"] = dict(_REGISTRY.bindings)
    _add_lifecycle(doc)
    return doc


def _add_lifecycle(doc: dict[str, Any]) -> None:
    """Add background models and lifecycle features to the describe.app payload."""
    roles = _REGISTRY.model_roles
    for model in roles.values():
        doc["models"][model.name] = model.role_ir()
    if roles:
        doc.setdefault("runtime", {})["modelRoles"] = {role: model.name for role, model in roles.items()}
    if _REGISTRY.features:
        doc.setdefault("runtime", {})["features"] = dict(_REGISTRY.features)

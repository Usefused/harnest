"""Compile managed Harnest Agent and Graph targets into canonical agent-ir.json documents."""

from __future__ import annotations

import argparse
from contextlib import contextmanager
from dataclasses import dataclass, field
import hashlib
import importlib.util
import inspect
import json
import os
from pathlib import Path
import re
import sys
from types import ModuleType
from typing import Any, Iterator, Mapping, get_type_hints
from urllib.parse import quote, unquote

from pydantic import BaseModel, TypeAdapter
import yaml

from ._compile_state import _compile_scope
from ._library import authored_library
from .agent import AgentDefinition
from .agent.approval import approval_policy
from .graph import Graph, Join
from .lifecycle import registration_for as lifecycle_registration_for
from .mcp import MCPClient
from .model import DeferredModel, LiteLLMModel
from .structured import callable_output_schema

IR_API_VERSION = "harnest.dev/ir/v1"
_ENV_REF_PATTERN = re.compile(r"^\$\{([A-Z_][A-Z0-9_]*)\}$")
_ENV_NAME_PATTERN = re.compile(r"^[A-Z_][A-Z0-9_]*$")
_ENV_TEMPLATE_PATTERN = re.compile(r"\$\{([A-Z_][A-Z0-9_]*)\}")
_ALLOWED_TEMPLATE_PREFIXES = frozenset({"bearer", "basic", "token"})
_TEMPLATE_PUNCTUATION = frozenset({":", "-", "/", ",", ";", "."})
_ENV_MODEL_SENTINEL = "__harnest_env_openai_model__"
_ENV_MODEL_DEFAULT_PREFIX = "__harnest_env_openai_model__:"
_ENV_BASE_URL_SENTINEL = "https://__harnest_env_openai_base_url__.invalid/v1"
_HOOK_PHASES = frozenset(
    {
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
    }
)
_SERVER_FLAG_KEYS = ("a2a", "agui", "live", "openapi", "playground", "frameworkServer")


@dataclass(slots=True)
class _BundleMetadata:
    """Metadata, environment, runtime hints, and server flags extracted from an optional config.yaml."""

    name: str | None = None
    display_name: str | None = None
    environment: dict[str, str] = field(default_factory=dict)
    server: dict[str, bool] = field(default_factory=dict)
    python_version: str | None = None
    python_packaging: str | None = None


@dataclass(slots=True)
class _DiscoveredBundle:
    """Folder-level resources discovered alongside a managed root Agent or Graph."""

    tools: tuple[Any, ...] = ()
    mcp: tuple[MCPClient, ...] = ()
    subagents: tuple[AgentDefinition, ...] = ()
    skills: dict[str, dict[str, Any]] = field(default_factory=dict)
    hooks: dict[str, str] = field(default_factory=dict)
    storage: dict[str, dict[str, str]] = field(default_factory=dict)


def load_agent_target(source: str | Path, *, entrypoint: str = "agent:root_agent") -> Any:
    """Import a managed Agent or Graph target from a bundle directory or Python file."""

    bundle_root, entry_file, symbol_name = _resolve_target_location(source, entrypoint)
    meta = _read_bundle_metadata(bundle_root)
    # Apply bundle environment defaults and compile-time placeholders only during import.
    with _ir_import_scope(bundle_root, meta.environment):
        module = _import_module_file(entry_file, bundle_root)
        # Fail clearly when the declared export symbol does not exist on the module.
        if not hasattr(module, symbol_name):
            raise ValueError(f"entrypoint symbol {symbol_name!r} not found in {entry_file}")
        return getattr(module, symbol_name)


def emit_ir(
    target: Any,
    *,
    bundle_root: Path | None = None,
    entrypoint: str = "agent:root_agent",
    metadata: Mapping[str, Any] | None = None,
    packaging: str | None = None,
) -> dict[str, Any]:
    """Lower a managed Agent, Graph, or bundle path into a validated agent-ir.json dict."""

    resolved_root, resolved_target = _resolve_emit_target(target, bundle_root, entrypoint)
    meta = _read_bundle_metadata(resolved_root) if resolved_root is not None else _BundleMetadata()
    discovered = _discover_bundle_if_present(resolved_root, meta.environment)
    builder = _IRBuilder(bundle_root=resolved_root, discovered=discovered, bundle_meta=meta)
    entry = builder.register_entrypoint(resolved_target)
    doc = builder.build_document(entry, metadata=metadata, packaging=packaging)
    doc["digest"] = _compute_digest(doc)
    return doc


def emit_ir_file(
    source: Any,
    output_path: str | Path,
    *,
    bundle_root: Path | None = None,
    entrypoint: str = "agent:root_agent",
    metadata: Mapping[str, Any] | None = None,
    packaging: str | None = None,
) -> Path:
    """Compile an agent or bundle into deterministic agent-ir.json on disk."""

    doc = emit_ir(
        source,
        bundle_root=bundle_root,
        entrypoint=entrypoint,
        metadata=metadata,
        packaging=packaging,
    )
    destination = Path(output_path)
    destination.parent.mkdir(parents=True, exist_ok=True)
    rendered = json.dumps(doc, indent=2, sort_keys=True, ensure_ascii=False) + "\n"
    destination.write_text(rendered, encoding="utf-8")
    return destination


def _resolve_emit_target(
    target: Any, bundle_root: Path | None, entrypoint: str
) -> tuple[Path | None, Any]:
    """Load filesystem targets when given a path, otherwise preserve in-memory definitions."""

    # Load from disk when caller passed a directory or Python module path.
    if isinstance(target, (str, Path)):
        root, _, _ = _resolve_target_location(target, entrypoint)
        return root, load_agent_target(target, entrypoint=entrypoint)
    resolved_root = Path(bundle_root).resolve() if bundle_root is not None else None
    return resolved_root, target


def _resolve_target_location(source: str | Path, entrypoint: str) -> tuple[Path, Path, str]:
    """Resolve bundle root directory, Python entrypoint file path, and exported symbol name."""

    path = Path(source).resolve()
    module_part, sep, symbol_part = entrypoint.partition(":")
    symbol = symbol_part if sep and symbol_part else "root_agent"
    # Treat directory inputs as agent bundle roots using module:symbol entrypoint resolution.
    if path.is_dir():
        module_rel = module_part if module_part else "agent"
        entry_file = path.joinpath(*module_rel.split(".")).with_suffix(".py")
        return path, entry_file, symbol
    # Treat file inputs directly as the entrypoint module within its parent directory.
    if path.is_file():
        return path.parent, path, symbol
    raise ValueError(f"agent source does not exist: {source}")


def _read_bundle_metadata(bundle_root: Path | None) -> _BundleMetadata:
    """Read metadata, environment defaults, and server flags from config.yaml when present."""

    if bundle_root is None:
        return _BundleMetadata()
    config_path = bundle_root / "config.yaml"
    # Return empty metadata when the target has no config.yaml sidecar.
    if not config_path.is_file() or config_path.is_symlink():
        return _BundleMetadata()
    raw = yaml.safe_load(config_path.read_text(encoding="utf-8"))
    if not isinstance(raw, Mapping):
        return _BundleMetadata()
    meta_raw = _mapping_or_empty(raw.get("metadata"))
    spec_raw = _mapping_or_empty(raw.get("spec"))
    env_raw = _mapping_or_empty(spec_raw.get("environment"))
    runtime_raw = _mapping_or_empty(spec_raw.get("runtime"))
    server_raw = _mapping_or_empty(raw.get("server"))
    return _BundleMetadata(
        name=_optional_str(meta_raw.get("name")),
        display_name=_optional_str(meta_raw.get("displayName")),
        environment={str(k): str(v) for k, v in env_raw.items()},
        server=_extract_server_flags(server_raw),
        python_version=_optional_str(runtime_raw.get("version")),
        python_packaging=_optional_str(runtime_raw.get("packaging")),
    )


def _mapping_or_empty(value: Any) -> Mapping[str, Any]:
    """Return value when it is a mapping, otherwise an empty dict."""

    return value if isinstance(value, Mapping) else {}


def _extract_server_flags(server_raw: Mapping[str, Any]) -> dict[str, bool]:
    """Extract enabled boolean server capability toggles from config.yaml server overrides."""

    flags: dict[str, bool] = {}
    for key in _SERVER_FLAG_KEYS:
        val = server_raw.get(key)
        # Emit only literal True flags so canonical JSON matches Go's omitempty struct tags.
        if val is True:
            flags[key] = True
    playground = server_raw.get("playground")
    if isinstance(playground, Mapping) and playground.get("enabled") is True:
        flags["playground"] = True
    return flags


@contextmanager
def _ir_import_scope(bundle_root: Path, config_env: Mapping[str, str]) -> Iterator[None]:
    """Provide compile-time authored namespaces and env defaults without mutating process state permanently."""

    overrides = _prepare_compile_env(config_env)
    previous: dict[str, str | None] = {key: os.environ.get(key) for key in overrides}
    os.environ.update(overrides)
    root_str = str(bundle_root.resolve())
    inserted = root_str not in sys.path
    # Temporarily expose the bundle root so authored imports like tools.* resolve cleanly.
    if inserted:
        sys.path.insert(0, root_str)
    try:
        with _compile_scope(), _intercept_env_models(), authored_library(bundle_root):
            yield
    finally:
        if inserted and root_str in sys.path:
            sys.path.remove(root_str)
        _restore_environ(previous)


@contextmanager
def _intercept_env_models() -> Iterator[None]:
    """Preserve env-backed provenance for LiteLLMModel.from_openai_environment calls during import."""

    original_descriptor = LiteLLMModel.__dict__["from_openai_environment"]
    original_func = original_descriptor.__func__

    def _wrapped_from_openai_environment(
        cls: type[LiteLLMModel],
        *,
        model: str | None = None,
        default_model: str | None = None,
        thinking: bool | None = None,
        lifecycle: Any = None,
        prompt_cache: bool = True,
        defer_on_compile: bool = False,
        **completion_args: Any,
    ) -> LiteLLMModel:
        """Tag env-derived model and base URL fields with sentinels so IR emits modelEnv/baseUrlEnv."""

        next_model = _env_model_sentinel_arg(model, default_model)
        next_args = dict(completion_args)
        # Tag omitted api_base so ambient OPENAI_BASE_URL never leaks into compiled IR.
        if "api_base" not in next_args:
            next_args["api_base"] = _ENV_BASE_URL_SENTINEL
        return original_func(
            cls,
            model=next_model,
            default_model=default_model,
            thinking=thinking,
            lifecycle=lifecycle,
            prompt_cache=prompt_cache,
            defer_on_compile=defer_on_compile,
            **next_args,
        )

    LiteLLMModel.from_openai_environment = classmethod(_wrapped_from_openai_environment)  # type: ignore[method-assign]
    try:
        yield
    finally:
        LiteLLMModel.from_openai_environment = original_descriptor  # type: ignore[method-assign]


def _env_model_sentinel_arg(model: str | None, default_model: str | None) -> str | None:
    """Return a sentinel model string when from_openai_environment reads OPENAI_MODEL."""

    # Respect explicit model overrides supplied directly by the author.
    if model is not None:
        return model
    # Encode optional default_model inside the sentinel so IR preserves the fallback name.
    if isinstance(default_model, str) and default_model.strip():
        return f"openai/{_ENV_MODEL_DEFAULT_PREFIX}{quote(default_model.strip(), safe='/.-_:')}"
    if default_model is None:
        return f"openai/{_ENV_MODEL_SENTINEL}"
    return None


def _prepare_compile_env(config_env: Mapping[str, str]) -> dict[str, str]:
    """Collect unset config.yaml environment defaults and placeholder OpenAI env vars for offline import."""

    updates: dict[str, str] = {}
    for key, val in config_env.items():
        # Respect caller-supplied process environment over config.yaml defaults.
        if key not in os.environ:
            updates[key] = val
    # Supply safe placeholders only when LiteLLMModel.from_openai_environment would otherwise fail offline import.
    if "OPENAI_MODEL" not in os.environ and "OPENAI_MODEL" not in updates:
        updates["OPENAI_MODEL"] = _ENV_MODEL_SENTINEL
    if "OPENAI_BASE_URL" not in os.environ and "OPENAI_BASE_URL" not in updates:
        updates["OPENAI_BASE_URL"] = _ENV_BASE_URL_SENTINEL
    return updates


def _restore_environ(previous: Mapping[str, str | None]) -> None:
    """Restore modified environment keys to their pre-import values."""

    for key, val in previous.items():
        if val is None:
            os.environ.pop(key, None)
        else:
            os.environ[key] = val


def _import_module_file(path: Path, bundle_root: Path | None) -> ModuleType:
    """Import a Python file deterministically without executing external interpreters."""

    # Reject missing or symlinked Python source files outside the bundle boundary.
    if not path.is_file() or path.is_symlink():
        raise ValueError(f"Python source file is missing or invalid: {path}")
    digest = hashlib.sha256(str(path.resolve()).encode("utf-8")).hexdigest()[:12]
    module_name = f"_harnest_ir_{digest}_{path.stem}"
    spec = importlib.util.spec_from_file_location(module_name, path)
    if spec is None or spec.loader is None:
        raise ValueError(f"unable to load Python module spec for {path}")
    module = importlib.util.module_from_spec(spec)
    # Attach relative dotted name metadata so tool module paths resolve cleanly.
    if bundle_root is not None:
        module.__dict__["__harnest_bundle_root__"] = bundle_root
    spec.loader.exec_module(module)
    return module


def _discover_bundle_if_present(
    bundle_root: Path | None, config_env: Mapping[str, str]
) -> _DiscoveredBundle:
    """Scan standard Harnest bundle subdirectories when compiling a filesystem agent."""

    if bundle_root is None or not bundle_root.is_dir():
        return _DiscoveredBundle()
    with _ir_import_scope(bundle_root, config_env):
        return _DiscoveredBundle(
            tools=_discover_python_tools(bundle_root / "tools", bundle_root),
            mcp=_discover_mcp_clients(bundle_root / "mcp", bundle_root),
            subagents=_discover_subagents(bundle_root / "subagents", bundle_root),
            skills=_discover_skills(bundle_root / "skills", bundle_root),
            hooks=_discover_lifecycle_hooks(bundle_root / "lifecycle", bundle_root),
            storage=_discover_storage_backends(bundle_root / "lifecycle", bundle_root),
        )


def _iter_python_files(directory: Path) -> list[Path]:
    """Return sorted public .py files directly under a bundle resource directory."""

    if not directory.is_dir() or directory.is_symlink():
        return []
    files: list[Path] = []
    for entry in sorted(directory.iterdir(), key=lambda p: p.name):
        # Skip hidden, private, and symlinked entries to match bundle discovery rules.
        if entry.is_symlink() or not entry.is_file():
            continue
        if entry.suffix == ".py" and not entry.name.startswith("_"):
            files.append(entry)
    return files


def _discover_python_tools(directory: Path, bundle_root: Path) -> tuple[Any, ...]:
    """Load filename-matched tools from tools/*.py."""

    found: list[Any] = []
    for path in _iter_python_files(directory):
        module = _import_module_file(path, bundle_root)
        target = getattr(module, path.stem, None)
        if callable(target):
            found.append(target)
    return tuple(found)


def _discover_mcp_clients(directory: Path, bundle_root: Path) -> tuple[MCPClient, ...]:
    """Load client() factories from mcp/*.py and tag each with its file-stem identity."""

    found: list[MCPClient] = []
    for path in _iter_python_files(directory):
        module = _import_module_file(path, bundle_root)
        factory = getattr(module, "client", None)
        if not callable(factory):
            continue
        client = factory()
        if isinstance(client, MCPClient):
            found.append(
                MCPClient(
                    transport=client.transport,
                    command=client.command,
                    args=client.args,
                    env=client.env,
                    url=client.url,
                    headers=client.headers,
                    tool_filter=client.tool_filter,
                    tool_name_prefix=client.tool_name_prefix,
                    identity=path.stem,
                )
            )
    return tuple(found)


def _discover_subagents(directory: Path, bundle_root: Path) -> tuple[AgentDefinition, ...]:
    """Load filename-matched AgentDefinition exports from subagents/*.py."""

    found: list[AgentDefinition] = []
    for path in _iter_python_files(directory):
        module = _import_module_file(path, bundle_root)
        target = getattr(module, path.stem, None)
        if isinstance(target, AgentDefinition):
            found.append(target)
    return tuple(found)


def _discover_skills(directory: Path, bundle_root: Path) -> dict[str, dict[str, Any]]:
    """Index SKILL.md frontmatter and supporting resource files from skills/*/."""

    if not directory.is_dir() or directory.is_symlink():
        return {}
    skills: dict[str, dict[str, Any]] = {}
    for skill_dir in sorted(directory.iterdir(), key=lambda p: p.name):
        if skill_dir.is_symlink() or not skill_dir.is_dir():
            continue
        md_path = skill_dir / "SKILL.md"
        if not md_path.is_file() or md_path.is_symlink():
            continue
        entry = _parse_skill_dir(skill_dir, md_path, bundle_root)
        skills[entry["name"]] = entry
    return skills


def _parse_skill_dir(skill_dir: Path, md_path: Path, bundle_root: Path) -> dict[str, Any]:
    """Parse one skill directory's SKILL.md frontmatter and auxiliary relative resources."""

    fm = _parse_skill_frontmatter(md_path.read_text(encoding="utf-8"))
    name = str(fm.get("name") or skill_dir.name)
    description = str(fm.get("description") or "")
    resources = sorted(
        p.relative_to(skill_dir).as_posix()
        for p in skill_dir.rglob("*")
        if p.is_file() and not p.is_symlink() and p.name != "SKILL.md"
    )
    spec: dict[str, Any] = {
        "name": name,
        "description": description,
        "path": skill_dir.relative_to(bundle_root).as_posix(),
    }
    if resources:
        spec["resources"] = resources
    return spec


def _parse_skill_frontmatter(content: str) -> dict[str, Any]:
    """Extract optional YAML frontmatter from a SKILL.md document."""

    normalized = content.replace("\r\n", "\n")
    if not normalized.startswith("---\n"):
        return {}
    rest = normalized[4:]
    end_idx = rest.find("\n---\n")
    if end_idx < 0:
        return {}
    parsed = yaml.safe_load(rest[:end_idx])
    return dict(parsed) if isinstance(parsed, Mapping) else {}


def _discover_lifecycle_hooks(directory: Path, bundle_root: Path) -> dict[str, str]:
    """Collect @lifecycle listener callbacks from lifecycle/*.py keyed by phase."""

    hooks: dict[str, str] = {}
    for path in _iter_python_files(directory):
        module = _import_module_file(path, bundle_root)
        rel_mod = _relative_module_name(path, bundle_root)
        for attr_name, value in sorted(vars(module).items()):
            reg = lifecycle_registration_for(value)
            # Only record runtime execution hooks that require Python callback dispatch.
            if reg is not None and reg.phase in _HOOK_PHASES:
                hooks.setdefault(reg.phase, f"{rel_mod}:{attr_name}")
    return hooks


def _discover_storage_backends(directory: Path, bundle_root: Path) -> dict[str, dict[str, str]]:
    """Inspect zero-arg storage factory hooks in lifecycle/*.py when safely evaluable."""

    storage: dict[str, dict[str, str]] = {}
    for path in _iter_python_files(directory):
        module = _import_module_file(path, bundle_root)
        for value in vars(module).values():
            reg = lifecycle_registration_for(value)
            if reg is None or reg.phase != "session_store":
                continue
            kind = _infer_store_kind(value)
            if kind is not None:
                storage["sessions"] = {"kind": kind}
    return storage


def _infer_store_kind(factory: Any) -> str | None:
    """Safely map a session_store factory result class name to an IR storage backend kind."""

    try:
        store = factory()
    except Exception:
        return None
    class_name = type(store).__name__.lower()
    for candidate in ("memory", "postgres", "redis", "filesystem", "s3"):
        if candidate in class_name:
            return candidate
    return None


class _IRBuilder:
    """Stateful compiler lowering managed Python objects into canonical IR maps."""

    def __init__(
        self,
        *,
        bundle_root: Path | None,
        discovered: _DiscoveredBundle,
        bundle_meta: _BundleMetadata,
    ) -> None:
        self.bundle_root = bundle_root
        self.discovered = discovered
        self.bundle_meta = bundle_meta
        self.models: dict[str, dict[str, Any]] = {}
        self.agents: dict[str, dict[str, Any]] = {}
        self.graphs: dict[str, dict[str, Any]] = {}
        self.tools: dict[str, dict[str, Any]] = {}
        self.mcp_servers: dict[str, dict[str, Any]] = {}
        self.skills: dict[str, dict[str, Any]] = dict(discovered.skills)
        self.external_loops: dict[str, dict[str, Any]] = {}

    def register_entrypoint(self, target: Any) -> dict[str, str]:
        """Lower the root AgentDefinition or Graph and return its IR entrypoint descriptor."""

        # Lower managed AgentDefinition roots including discovered folder capabilities.
        if isinstance(target, AgentDefinition):
            agent_id = self.register_agent(target, is_root=True)
            return {"kind": "agent", "id": agent_id}
        # Lower managed Graph roots and all constituent node targets.
        if isinstance(target, Graph):
            graph_id = self.register_graph(target)
            return {"kind": "graph", "id": graph_id}
        raise TypeError(
            f"unsupported IR entrypoint type {type(target).__name__}; expected Agent or Graph"
        )

    def register_agent(self, agent: AgentDefinition, *, is_root: bool) -> str:
        """Lower one AgentDefinition and its tools, MCP clients, skills, and subagents."""

        if agent.name in self.agents:
            return agent.name
        model_id = self.register_model(agent.model)
        tool_ids = self._collect_agent_tools(agent, is_root=is_root)
        mcp_ids = self._collect_agent_mcp(agent, is_root=is_root)
        subagent_ids = self._collect_agent_subagents(agent, is_root=is_root)
        spec = self._build_agent_spec(agent, model_id, is_root=is_root)
        self._attach_agent_refs(spec, tool_ids, mcp_ids, subagent_ids, is_root=is_root)
        self.agents[agent.name] = spec
        return agent.name

    def _collect_agent_tools(self, agent: AgentDefinition, *, is_root: bool) -> list[str]:
        """Register explicit and root-discovered tools without duplicates."""

        seen: dict[str, None] = {}
        items = (*agent.tools, *(self.discovered.tools if is_root else ()))
        for item in items:
            tid = self.register_tool(item)
            seen[tid] = None
        return list(seen)

    def _collect_agent_mcp(self, agent: AgentDefinition, *, is_root: bool) -> list[str]:
        """Register explicit and root-discovered MCP clients without duplicates."""

        seen: dict[str, None] = {}
        items = (*agent.mcp, *(self.discovered.mcp if is_root else ()))
        for item in items:
            mid = self.register_mcp(item)
            seen[mid] = None
        return list(seen)

    def _collect_agent_subagents(self, agent: AgentDefinition, *, is_root: bool) -> list[str]:
        """Register explicit and root-discovered subagents recursively."""

        seen: dict[str, None] = {}
        items = (*agent.subagents, *(self.discovered.subagents if is_root else ()))
        for sub in items:
            if isinstance(sub, AgentDefinition):
                sid = self.register_agent(sub, is_root=False)
                seen[sid] = None
        return list(seen)

    def _build_agent_spec(
        self, agent: AgentDefinition, model_id: str, *, is_root: bool
    ) -> dict[str, Any]:
        """Build core scalar, instruction, schema, and loop fields for one agentSpec."""

        spec: dict[str, Any] = {
            "name": agent.name,
            "model": model_id,
            "history": "last_turn" if agent.history == "turn" else "session",
        }
        if agent.description:
            spec["description"] = agent.description
        instruction = self._resolve_instruction_spec(agent, is_root=is_root)
        if instruction is not None:
            spec["instruction"] = instruction
        self._attach_agent_schemas(spec, agent)
        loop_spec = _lower_token_policy(agent.token_policy)
        if loop_spec is not None:
            spec["loop"] = loop_spec
        return spec

    def _resolve_instruction_spec(
        self, agent: AgentDefinition, *, is_root: bool
    ) -> dict[str, str] | None:
        """Prefer explicit inline instructions, falling back to root instructions.md when present."""

        if agent.instruction is not None:
            return {"inline": agent.instruction}
        if is_root and self.bundle_root is not None:
            if (self.bundle_root / "instructions.md").is_file():
                return {"file": "instructions.md"}
        return None

    def _attach_agent_schemas(self, spec: dict[str, Any], agent: AgentDefinition) -> None:
        """Lower Pydantic input/output schemas and output_key onto an agentSpec."""

        if agent.input_schema is not None:
            spec["inputSchema"] = agent.input_schema.model_json_schema()
        if agent.output_schema is not None:
            spec["outputSchema"] = agent.output_schema.model_json_schema()
        if agent.output_key is not None:
            spec["outputKey"] = agent.output_key

    def _attach_agent_refs(
        self,
        spec: dict[str, Any],
        tool_ids: list[str],
        mcp_ids: list[str],
        subagent_ids: list[str],
        *,
        is_root: bool,
    ) -> None:
        """Attach non-empty tool, MCP, skill, subagent, and hook references."""

        if tool_ids:
            spec["tools"] = tool_ids
        if mcp_ids:
            spec["mcp"] = mcp_ids
        if is_root and self.skills:
            spec["skills"] = sorted(self.skills)
        if subagent_ids:
            spec["subagents"] = subagent_ids
        if is_root and self.discovered.hooks:
            spec["hooks"] = dict(sorted(self.discovered.hooks.items()))

    def register_model(self, model: Any) -> str:
        """Lower a LiteLLMModel, DeferredModel, or model string into a deduplicated modelSpec."""

        spec = _lower_model_spec(model)
        # Reuse existing key when an identical modelSpec was already registered.
        for key, existing in self.models.items():
            if existing == spec:
                return key
        key = "default" if not self.models else f"model_{len(self.models) + 1}"
        self.models[key] = spec
        return key

    def register_tool(self, tool_obj: Any) -> str:
        """Lower a Python @tool or callable into a toolSpec with JSON schemas."""

        fn = inspect.unwrap(tool_obj)
        name = str(getattr(tool_obj, "__name__", None) or getattr(fn, "__name__", "tool"))
        if name in self.tools:
            return name
        spec = _lower_tool_spec(name, tool_obj, fn, self.bundle_root)
        self.tools[name] = spec
        return name

    def register_mcp(self, client: MCPClient) -> str:
        """Lower an MCPClient into an mcpServerSpec without expanding secret env vars."""

        key = client.identity or client.tool_name_prefix or f"mcp_{len(self.mcp_servers) + 1}"
        if key in self.mcp_servers:
            return key
        self.mcp_servers[key] = _lower_mcp_spec(client)
        return key

    def register_graph(self, graph: Graph) -> str:
        """Lower a managed Graph workflow and its node targets into a graphSpec."""

        if graph.name in self.graphs:
            return graph.name
        nodes: dict[str, dict[str, Any]] = {}
        for node_id, node_val in graph.nodes.items():
            nodes[node_id] = self._lower_graph_node(node_val)
        edges = _lower_graph_edges(graph.edges)
        spec: dict[str, Any] = {
            "name": graph.name,
            "nodes": nodes,
            "edges": edges,
        }
        if graph.description:
            spec["description"] = graph.description
        if graph.max_concurrency is not None:
            spec["maxConcurrency"] = graph.max_concurrency
        self.graphs[graph.name] = spec
        return graph.name

    def _lower_graph_node(self, node_val: Any) -> dict[str, Any]:
        """Lower one Graph node value to an IR graphNodeSpec."""

        if isinstance(node_val, Join):
            return {"kind": "join"}
        if isinstance(node_val, AgentDefinition):
            agent_id = self.register_agent(node_val, is_root=False)
            # Attach root lifecycle hooks onto graph agent nodes when present.
            if self.discovered.hooks and "hooks" not in self.agents[agent_id]:
                self.agents[agent_id]["hooks"] = dict(sorted(self.discovered.hooks.items()))
            return {"kind": "agent", "ref": agent_id}
        if isinstance(node_val, str):
            return self._resolve_string_graph_node(node_val)
        if callable(node_val):
            tool_id = self.register_tool(node_val)
            return {"kind": "unit", "ref": tool_id}
        raise TypeError(f"unsupported Graph node type {type(node_val).__name__}")

    def _resolve_string_graph_node(self, ref: str) -> dict[str, Any]:
        """Resolve a string node reference against discovered subagents and tools."""

        for sub in self.discovered.subagents:
            if sub.name == ref:
                return {"kind": "agent", "ref": self.register_agent(sub, is_root=False)}
        for tool_obj in self.discovered.tools:
            if getattr(tool_obj, "__name__", None) == ref:
                return {"kind": "unit", "ref": self.register_tool(tool_obj)}
        raise ValueError(f"graph references unknown resource {ref!r}")

    def build_document(
        self,
        entry: dict[str, str],
        *,
        metadata: Mapping[str, Any] | None,
        packaging: str | None,
    ) -> dict[str, Any]:
        """Assemble the canonical IR Document dictionary with computed Python runtime metadata."""

        doc: dict[str, Any] = {
            "apiVersion": IR_API_VERSION,
            "metadata": self._build_metadata(entry["id"], metadata),
            "entrypoint": entry,
            "runtime": self._build_runtime(packaging),
        }
        self._attach_optional_sections(doc)
        return doc

    def _build_metadata(
        self, entry_id: str, override: Mapping[str, Any] | None
    ) -> dict[str, Any]:
        """Build Document.metadata combining explicit overrides, config.yaml, and target ID."""

        src = dict(override) if override is not None else {}
        name = str(src.get("name") or self.bundle_meta.name or entry_id)
        meta: dict[str, Any] = {"name": name}
        display = src.get("displayName") or self.bundle_meta.display_name
        if display:
            meta["displayName"] = str(display)
        desc = src.get("description") or self._default_description(entry_id)
        if desc:
            meta["description"] = str(desc)
        return meta

    def _default_description(self, entry_id: str) -> str | None:
        """Read the entrypoint agent or graph description when available."""

        if entry_id in self.agents:
            return _optional_str(self.agents[entry_id].get("description"))
        if entry_id in self.graphs:
            return _optional_str(self.graphs[entry_id].get("description"))
        return None

    def _build_runtime(self, packaging: str | None) -> dict[str, Any]:
        """Compute runtime.python metadata and packaging alongside config.yaml version and server/storage specs."""

        python_required = self._requires_python()
        # Explicit caller/CLI packaging overrides config.yaml spec.runtime.packaging.
        effective_packaging = (
            packaging if packaging is not None else self.bundle_meta.python_packaging
        )
        resolved_packaging = _resolve_packaging(python_required, effective_packaging)
        python_spec: dict[str, Any] = {
            "required": python_required,
            "packaging": resolved_packaging,
        }
        if self.bundle_meta.python_version is not None:
            python_spec["version"] = self.bundle_meta.python_version
        runtime: dict[str, Any] = {"python": python_spec}
        if self.bundle_meta.server:
            runtime["server"] = dict(self.bundle_meta.server)
        if self.discovered.storage:
            runtime["storage"] = dict(self.discovered.storage)
        return runtime

    def _requires_python(self) -> bool:
        """Return True iff any non-client tool is python_unit, any agent declares hooks, or any loop uses Python."""

        has_py_tool = any(
            t["runtime"]["kind"] == "python_unit"
            and not (t.get("options") or {}).get("clientTool")
            for t in self.tools.values()
        )
        has_hooks = any(bool(a.get("hooks")) for a in self.agents.values())
        return has_py_tool or has_hooks or bool(self.external_loops)

    def _attach_optional_sections(self, doc: dict[str, Any]) -> None:
        """Populate non-empty entity maps onto the root IR document."""

        for key, mapping in (
            ("models", self.models),
            ("agents", self.agents),
            ("graphs", self.graphs),
            ("tools", self.tools),
            ("mcpServers", self.mcp_servers),
            ("skills", self.skills),
            ("externalLoops", self.external_loops),
        ):
            if mapping:
                doc[key] = dict(sorted(mapping.items()))


def _resolve_packaging(python_required: bool, explicit: str | None) -> str:
    """Validate explicit packaging or default to 'host' when Python is required and 'none' otherwise."""

    if explicit is None:
        return "host" if python_required else "none"
    if explicit not in {"none", "host", "embedded", "container"}:
        raise ValueError(f"unsupported runtime.python.packaging: {explicit!r}")
    if python_required and explicit == "none":
        raise ValueError("runtime.python.packaging cannot be 'none' when Python is required")
    return explicit


def _lower_model_spec(model: Any) -> dict[str, Any]:
    """Convert a LiteLLMModel, DeferredModel, or string name into a canonical modelSpec."""

    if isinstance(model, LiteLLMModel):
        return _lower_litellm_model(model)
    if isinstance(model, DeferredModel):
        return _lower_model_string(model.placeholder, env_backed=True)
    if isinstance(model, str):
        return _lower_model_string(model, env_backed=False)
    raise TypeError(f"unsupported model specification {type(model).__name__}")


def _lower_litellm_model(model: LiteLLMModel) -> dict[str, Any]:
    """Lower a LiteLLMModel connector while replacing raw credentials and env sentinels with env var references."""

    provider, model_id = _split_provider_model(model.model)
    args = dict(model.completion_args)
    is_deferred = _is_fail_closed_placeholder(model, model_id, args)
    model_env_backed, resolved_model = _resolve_env_backed_model(model_id, is_deferred)
    base_url_env_backed = is_deferred or args.get("api_base") == _ENV_BASE_URL_SENTINEL
    spec: dict[str, Any] = {
        "provider": provider,
        "model": resolved_model,
        "apiStyle": _api_style_for_provider(provider),
        "apiKeyEnv": _api_key_env(provider, args.get("api_key")),
    }
    if model_env_backed:
        spec["modelEnv"] = "OPENAI_MODEL"
    if base_url_env_backed:
        spec["baseUrlEnv"] = "OPENAI_BASE_URL"
    else:
        _attach_base_url(spec, args.get("api_base"))
    _attach_model_tuning(spec, args)
    return spec


def _is_fail_closed_placeholder(
    model: LiteLLMModel, model_id: str, args: Mapping[str, Any]
) -> bool:
    """Detect compile-time placeholder models emitted by defer_on_compile=True."""

    return (
        model_id == "deferred"
        and args.get("api_key") == "unused"
        and type(model.lifecycle).__name__ == "_FailClosedCompileLifecycle"
    )


def _resolve_env_backed_model(model_id: str, is_deferred: bool) -> tuple[bool, str]:
    """Decode env-model sentinel tags into (env_backed, fallback_model_name)."""

    # Restore encoded default_model names while still marking OPENAI_MODEL as env-backed.
    if model_id.startswith(_ENV_MODEL_DEFAULT_PREFIX):
        return True, unquote(model_id[len(_ENV_MODEL_DEFAULT_PREFIX) :])
    if is_deferred or model_id == _ENV_MODEL_SENTINEL:
        return True, "gpt-4o"
    return False, model_id


def _lower_model_string(raw: str, *, env_backed: bool) -> dict[str, Any]:
    """Lower a string model identifier into a canonical modelSpec."""

    provider, model_id = _split_provider_model(raw)
    spec: dict[str, Any] = {
        "provider": provider,
        "model": model_id,
        "apiStyle": _api_style_for_provider(provider),
        "apiKeyEnv": _api_key_env(provider, None),
    }
    if env_backed:
        spec["modelEnv"] = "OPENAI_MODEL"
        spec["baseUrlEnv"] = "OPENAI_BASE_URL"
    return spec


def _split_provider_model(raw: str) -> tuple[str, str]:
    """Split 'provider/model' into (provider, model), inferring provider when omitted."""

    cleaned = raw.strip()
    if "/" in cleaned:
        provider, _, model_id = cleaned.partition("/")
        return provider, model_id
    if cleaned.startswith("claude"):
        return "anthropic", cleaned
    if cleaned.startswith("gemini"):
        return "gemini", cleaned
    return "openai", cleaned


def _api_style_for_provider(provider: str) -> str:
    """Map provider names to canonical Go LLM wire protocols."""

    lower = provider.lower()
    if lower == "anthropic":
        return "anthropic_messages"
    if lower in {"gemini", "google"}:
        return "gemini"
    if lower == "openai":
        return "responses"
    return "chat_completions"


def _api_key_env(provider: str, raw_key: Any) -> str:
    """Derive the API key environment variable name without emitting secret values."""

    if isinstance(raw_key, str):
        match = _ENV_REF_PATTERN.match(raw_key.strip())
        if match:
            return match.group(1)
    lower = provider.lower()
    if lower == "anthropic":
        return "ANTHROPIC_API_KEY"
    if lower in {"gemini", "google"}:
        return "GEMINI_API_KEY"
    return "OPENAI_API_KEY"


def _attach_base_url(spec: dict[str, Any], api_base: Any) -> None:
    """Attach baseUrlEnv or literal baseUrl from LiteLLM completion_args."""

    if not isinstance(api_base, str) or not api_base.strip():
        return
    cleaned = api_base.strip()
    match = _ENV_REF_PATTERN.match(cleaned)
    if match:
        spec["baseUrlEnv"] = match.group(1)
    else:
        spec["baseUrl"] = cleaned


def _attach_model_tuning(spec: dict[str, Any], args: Mapping[str, Any]) -> None:
    """Attach thinking, reasoning effort, generation limits, and retry settings when configured."""

    reasoning = args.get("reasoning_effort")
    if isinstance(reasoning, str) and reasoning:
        spec["reasoningEffort"] = reasoning
        # LiteLLMModel lowers thinking=True to reasoning_effort="medium" and thinking=False to "none".
        spec["thinking"] = reasoning.lower() != "none"
    generation = _extract_generation(args)
    if generation:
        spec["generation"] = generation
    num_retries = args.get("num_retries")
    if isinstance(num_retries, int) and not isinstance(num_retries, bool) and num_retries >= 0:
        spec["retry"] = {"maxAttempts": max(1, num_retries + 1)}


def _extract_generation(args: Mapping[str, Any]) -> dict[str, Any]:
    """Extract sampling temperature, topP, and maxOutputTokens from completion arguments."""

    gen: dict[str, Any] = {}
    if isinstance(args.get("temperature"), (int, float)) and not isinstance(args.get("temperature"), bool):
        gen["temperature"] = float(args["temperature"])
    if isinstance(args.get("top_p"), (int, float)) and not isinstance(args.get("top_p"), bool):
        gen["topP"] = float(args["top_p"])
    for key in ("max_output_tokens", "max_completion_tokens", "max_tokens"):
        val = args.get(key)
        if isinstance(val, int) and not isinstance(val, bool) and val >= 1:
            gen["maxOutputTokens"] = val
            break
    return gen


def _lower_token_policy(policy: Any) -> dict[str, Any] | None:
    """Lower TokenPolicy bounds into an IR agent loop configuration."""

    if policy is None:
        return None
    loop: dict[str, Any] = {}
    if getattr(policy, "max_model_calls", None) is not None:
        loop["maxSteps"] = policy.max_model_calls
    if getattr(policy, "max_input_tokens", None) is not None:
        loop["maxTokens"] = policy.max_input_tokens
    return loop or None


def _lower_tool_spec(
    name: str, tool_obj: Any, fn: Any, bundle_root: Path | None
) -> dict[str, Any]:
    """Lower one Python callable tool into a toolSpec with JSON schemas and runtime coordinates."""

    is_client_tool = bool(getattr(tool_obj, "__harnest_client_tool__", False))
    # Client tools execute in the connected client session rather than inside a Python worker.
    if is_client_tool:
        runtime_spec: dict[str, Any] = {
            "kind": "native_go",
            "symbol": name,
        }
    else:
        runtime_spec = {
            "kind": "python_unit",
            "module": _callable_module_name(fn, bundle_root),
            "symbol": str(getattr(fn, "__name__", name)),
        }
    spec: dict[str, Any] = {
        "name": name,
        "inputSchema": _callable_input_schema(fn),
        "runtime": runtime_spec,
    }
    doc = inspect.cleandoc(getattr(tool_obj, "__doc__", None) or getattr(fn, "__doc__", None) or "")
    if doc:
        spec["description"] = doc
    out_schema = getattr(tool_obj, "__harnest_output_schema__", None) or callable_output_schema(fn)
    if isinstance(out_schema, type) and issubclass(out_schema, BaseModel):
        spec["outputSchema"] = out_schema.model_json_schema()
    options = _lower_tool_options(tool_obj)
    if options:
        spec["options"] = options
    return spec


def _lower_tool_options(tool_obj: Any) -> dict[str, Any]:
    """Extract approval, denial policy, durability, and client-tool options from decorator metadata."""

    options: dict[str, Any] = {}
    policy = approval_policy(tool_obj)
    if policy is not None:
        # Mark approval selective only when ApprovalPolicy targets a subset of tool names.
        options["approval"] = "always" if policy.tools is None else "selective"
        # Map Python's end_run to IR's schema-valid "fail" so emitted IR validates against agent-ir.schema.json.
        options["onDeny"] = "fail" if policy.on_deny == "end_run" else "tell_model"
    if getattr(tool_obj, "__harnest_durable_tool__", False):
        options["durable"] = True
    if getattr(tool_obj, "__harnest_client_tool__", False):
        options["clientTool"] = True
    return options


def _callable_input_schema(fn: Any) -> dict[str, Any]:
    """Build a JSON Schema object describing a Python tool or graph node's parameters."""

    sig = inspect.signature(fn)
    hints = _safe_type_hints(fn)
    properties: dict[str, Any] = {}
    required: list[str] = []
    for param in sig.parameters.values():
        # Skip injected GraphContext parameters and variadic kwargs.
        if param.name == "context" or param.kind in (
            inspect.Parameter.VAR_POSITIONAL,
            inspect.Parameter.VAR_KEYWORD,
        ):
            continue
        annotation = hints.get(param.name, param.annotation)
        properties[param.name] = _annotation_json_schema(annotation)
        if param.default is inspect.Parameter.empty:
            required.append(param.name)
    schema: dict[str, Any] = {"type": "object", "properties": properties}
    if required:
        schema["required"] = required
    return schema


def _safe_type_hints(fn: Any) -> dict[str, Any]:
    """Resolve type hints while gracefully ignoring unresolvable forward references."""

    try:
        return get_type_hints(fn)
    except Exception:
        return {}


def _annotation_json_schema(annotation: Any) -> dict[str, Any]:
    """Convert one Python parameter annotation into a JSON Schema dictionary."""

    if annotation is inspect.Parameter.empty or annotation is Any:
        return {}
    if isinstance(annotation, type) and issubclass(annotation, BaseModel):
        return annotation.model_json_schema()
    try:
        return TypeAdapter(annotation).json_schema()
    except Exception:
        return {}


def _callable_module_name(fn: Any, bundle_root: Path | None) -> str:
    """Resolve the dotted module path relative to bundle_root when defined inside the bundle."""

    if bundle_root is not None:
        code = getattr(fn, "__code__", None)
        if code is not None:
            source_path = Path(code.co_filename).resolve()
            if source_path.is_relative_to(bundle_root):
                return _relative_module_name(source_path, bundle_root)
    return str(getattr(fn, "__module__", "__main__"))


def _relative_module_name(path: Path, bundle_root: Path) -> str:
    """Convert a bundle-contained .py file path into a dotted Python module name."""

    rel = path.resolve().relative_to(bundle_root.resolve())
    return ".".join(rel.with_suffix("").parts)


def _lower_mcp_spec(client: MCPClient) -> dict[str, Any]:
    """Convert an MCPClient into an mcpServerSpec preserving env var templates."""

    transport = "streamable_http" if client.transport == "streamable-http" else client.transport
    spec: dict[str, Any] = {"transport": transport}
    if transport == "stdio":
        _attach_stdio_mcp_fields(spec, client)
    else:
        _attach_http_mcp_fields(spec, client)
    if client.tool_filter is not None:
        spec["allowTools"] = [str(t) for t in client.tool_filter]
    return spec


def _attach_stdio_mcp_fields(spec: dict[str, Any], client: MCPClient) -> None:
    """Attach stdio command and environment mappings to an mcpServerSpec."""

    spec["command"] = [str(client.command or ""), *(str(a) for a in client.args)]
    if client.env:
        spec["env"] = {str(k): str(v) for k, v in client.env.items()}


def _attach_http_mcp_fields(spec: dict[str, Any], client: MCPClient) -> None:
    """Attach HTTP URL and validated env-backed header mappings to an mcpServerSpec."""

    spec["url"] = str(client.url or "")
    if client.headers:
        spec["headersEnv"] = {
            str(k): _validate_mcp_header_env_value(str(k), str(v))
            for k, v in client.headers.items()
        }


def _validate_mcp_header_env_value(header_name: str, raw_value: str) -> str:
    """Reject literal plaintext MCP header secrets while allowing env var names and ${VAR} templates."""

    cleaned = raw_value.strip()
    # Allow bare uppercase environment variable names directly.
    if _ENV_NAME_PATTERN.match(cleaned):
        return cleaned
    # Allow ${VAR} templates only when remaining static text contains no embedded secret tokens.
    if _ENV_TEMPLATE_PATTERN.search(cleaned):
        residual = _ENV_TEMPLATE_PATTERN.sub("", cleaned).strip()
        if _is_safe_header_template_residual(residual):
            return cleaned
    raise ValueError(
        f"MCP header {header_name!r} must reference an environment variable name or ${{VAR}} template, not a literal secret"
    )


def _is_safe_header_template_residual(residual: str) -> bool:
    """Return True when non-placeholder text in an MCP header template is empty, punctuation, or an auth scheme."""

    # Reject malformed or lowercase placeholders like ${token} or unclosed ${FOO.
    if "${" in residual:
        return False
    if not residual or residual.lower() in _ALLOWED_TEMPLATE_PREFIXES:
        return True
    return all(ch.isspace() or ch in _TEMPLATE_PUNCTUATION for ch in residual)


def _lower_graph_edges(edges: Any) -> list[dict[str, Any]]:
    """Lower Graph edges, expanding tuple route guards into individual IR edge records."""

    lowered: list[dict[str, Any]] = []
    for edge in edges:
        if edge.route is None:
            lowered.append({"source": edge.source, "target": edge.target})
            continue
        routes = edge.route if isinstance(edge.route, tuple) else (edge.route,)
        for route_item in routes:
            lowered.append(
                {
                    "source": edge.source,
                    "target": edge.target,
                    "route": _format_route_value(route_item),
                }
            )
    return lowered


def _format_route_value(value: Any) -> str:
    """Convert a scalar Graph route label to a canonical lowercase string."""

    if isinstance(value, bool):
        return "true" if value else "false"
    return str(value)


def _optional_str(value: Any) -> str | None:
    """Return a non-empty string or None."""

    if isinstance(value, str) and value.strip():
        return value
    return None


def _compute_digest(doc: Mapping[str, Any]) -> str:
    """Compute a deterministic sha256 digest over canonical JSON without the digest key."""

    payload = {k: v for k, v in doc.items() if k != "digest"}
    canonical = json.dumps(payload, sort_keys=True, separators=(",", ":"), ensure_ascii=False)
    return "sha256:" + hashlib.sha256(canonical.encode("utf-8")).hexdigest()


def main(argv: list[str] | None = None) -> int:
    """Compile a Python agent directory or file into agent-ir.json via the CLI."""

    parser = argparse.ArgumentParser(description="Compile a Harnest agent into agent-ir.json.")
    parser.add_argument("source", help="Agent directory or Python file")
    parser.add_argument("--output", "-o", required=True, help="Destination path for agent-ir.json")
    parser.add_argument("--entrypoint", default="agent:root_agent", help="Module:symbol entrypoint")
    parser.add_argument("--packaging", default=None, help="Override Python packaging mode")
    args = parser.parse_args(argv)
    # Forward optional packaging override only when explicitly supplied by the Go CLI.
    emit_ir_file(
        args.source,
        args.output,
        entrypoint=args.entrypoint,
        packaging=args.packaging,
    )
    return 0


__all__ = ["IR_API_VERSION", "emit_ir", "emit_ir_file", "load_agent_target", "main"]


if __name__ == "__main__":
    raise SystemExit(main())

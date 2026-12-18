"""Inert compile-only selections maintained by agents or team project packs."""
from __future__ import annotations

import json
from pathlib import Path, PurePosixPath
import re
import sys
from typing import Any, Mapping, Sequence

import yaml

import tomllib

from .server_config import _UniqueKeyLoader

FILENAME = "harnest-compile.yaml"
REPORT = "harnest-build-report.json"
_EXTRA = re.compile(r"[A-Za-z0-9]+([._-][A-Za-z0-9]+)*\Z")
_FEEDBACK_PHASES = frozenset(
    {"feedback_configure", "feedback_before", "feedback_after", "feedback_on_error"}
)


def read_compile_selection(root: Path) -> dict[str, Any]:
    """Validate declarations before authored Python or project pack code can run."""
    path = root / FILENAME
    if not path.exists() and not path.is_symlink():
        return {"version": 1, "extras": []}
    try:
        document = yaml.load(_read_regular_file(path), Loader=_UniqueKeyLoader)
    except yaml.YAMLError as exc:
        raise ValueError(f"invalid {FILENAME}: {exc}") from exc
    _validate_document(document)
    result = {"version": 1, "extras": _string_list(document.get("extras", []), "extras")}
    for extra in result["extras"]:
        if not _EXTRA.fullmatch(extra):
            raise ValueError(f"invalid compile extra: {extra!r}")
    _selected_requirements(root, result["extras"])
    return result


def _validate_document(document: Any) -> None:
    """Reject unsupported versions and unknown keys instead of ignoring team intent."""
    if not isinstance(document, dict):
        raise ValueError(f"{FILENAME} must be a mapping")
    if type(document.get("version")) is not int or document["version"] != 1:
        raise ValueError(f"{FILENAME} requires version: 1")
    if set(document) - {"version", "extras"}:
        raise ValueError(f"unknown {FILENAME} field")


def _string_list(value: Any, label: str) -> list[str]:
    """Canonicalize repeated declarations while retaining strict input types."""
    if not isinstance(value, list) or any(not isinstance(item, str) or not item.strip() for item in value):
        raise ValueError(f"{FILENAME}.{label} must be a list of non-empty strings")
    return sorted(set(value))


def _project_relative_path(value: str) -> Path:
    """Require exact portable relative paths without glob or traversal semantics."""
    path = PurePosixPath(value)
    if not path.parts or path.is_absolute() or str(path) != value or ".." in path.parts:
        raise ValueError(f"dependency file must be an exact project-relative path: {value!r}")
    if any(char in value for char in "\\:\x00*?["):
        raise ValueError(f"invalid dependency file path: {value!r}")
    return Path(value)


def write_compile_report(
    directory: Path,
    selection: dict[str, Any] | None,
    listeners: Sequence[Any],
    *,
    application: Any | None = None,
    server: Any | None = None,
) -> None:
    """Record artifact bytes and discovered capabilities for executable packaging."""
    if selection is None:
        return
    from ._eval_components import online_policies

    files = []
    for path in sorted(directory.rglob("*")):
        if not path.is_file():
            continue
        relative = path.relative_to(directory).as_posix()
        files.append({"path": relative, "size": path.stat().st_size,
                      "reasons": ["authored source" if relative.startswith("source/") else "generated artifact"]})
    report: dict[str, Any] = {
        "version": 1,
        "kind": "agent",
        "selection": selection,
        "onlineEvaluations": bool(online_policies(listeners)),
        "logicalBytes": sum(item["size"] for item in files),
        "files": files,
        "selectedRequirements": _selected_requirements(directory / "source", selection["extras"]),
    }
    # Emit the full capability map whenever the compiled application is available
    # so embedded executable packaging can prune unused optional subsystems safely.
    if application is not None:
        report.update(_report_capabilities(directory, listeners, application, server))
    (directory / REPORT).write_text(json.dumps(report, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def _server_capability_flags(server: Any | None) -> dict[str, bool]:
    """Normalize either a compile-time capability mapping or a resolved ServerConfig."""

    if isinstance(server, Mapping):
        framework_server = bool(server.get("frameworkServer", False))
        return {
            "a2a": bool(server.get("a2a", False)),
            "agui": bool(server.get("agui", False)),
            "live": bool(server.get("live", False)),
            "playground": bool(server.get("playground", False)),
            "frameworkServer": framework_server,
            "neutralServer": bool(server.get("neutralServer", not framework_server)),
        }
    framework_server = bool(getattr(server, "framework_server", False))
    return {
        "a2a": bool(getattr(server, "a2a", False)),
        "agui": bool(getattr(server, "agui", False)),
        "live": bool(getattr(server, "live", False)),
        "playground": bool(getattr(getattr(server, "playground", None), "enabled", False)),
        "frameworkServer": framework_server,
        "neutralServer": not framework_server,
    }


def _report_capabilities(
    directory: Path,
    listeners: Sequence[Any],
    application: Any,
    server: Any | None,
) -> dict[str, bool]:
    """Collect deterministic capability booleans for embedded executable pruning."""

    server_flags = _server_capability_flags(server)
    return {
        "durability": _uses_durability(application),
        "compiledUnits": getattr(application, "compiled_units", None) is not None,
        "feedback": _uses_feedback(listeners, application),
        "learning": getattr(application, "skill_learning", None) is not None,
        "a2a": server_flags["a2a"] or _uses_a2a(directory, application),
        "agui": server_flags["agui"],
        "live": server_flags["live"],
        "sandboxes": _uses_sandboxes(application),
        "skills": _uses_skills(application),
        "mcp": _uses_mcp(directory, listeners, application),
        "tasks": bool(getattr(application, "tasks", ())) or bool(getattr(application, "crons", ())),
        "playground": server_flags["playground"],
        "frameworkServer": server_flags["frameworkServer"],
        "neutralServer": server_flags["neutralServer"],
    }


def _uses_durability(application: Any) -> bool:
    """Report whether the compiled application activates checkpoints, durability, or marked work."""

    has_marked = getattr(application, "_has_declared_marked_work", None)
    # Dormant _configured_durability stays inactive unless checkpoints, active durability, or marked work exist.
    return bool(
        getattr(application, "checkpointer", None) is not None
        or getattr(application, "durability_store", None) is not None
        or (callable(has_marked) and has_marked())
    )


def _uses_feedback(listeners: Sequence[Any], application: Any) -> bool:
    """Report whether any feedback lifecycle hook or FeedbackStore is registered."""

    if any(getattr(item, "phase", None) in _FEEDBACK_PHASES for item in listeners):
        return True
    # Only inspect custom stores for FeedbackStore if feedback_types was loaded by authored code.
    feedback_mod = sys.modules.get("harnest.feedback_types")
    store_cls = getattr(feedback_mod, "FeedbackStore", None)
    if not isinstance(store_cls, type):
        return False
    custom_stores = getattr(application, "custom_stores", {}) or {}
    return any(isinstance(store, store_cls) for store in custom_stores.values())


def _uses_a2a(directory: Path, application: Any) -> bool:
    """Report whether the compiled tree or authored Python references RemoteAgent / harnest.a2a."""

    if _tree_has_remote_agent(application):
        return True
    source_root = directory / "source"
    if not source_root.is_dir():
        return False
    for path in source_root.rglob("*.py"):
        if path.is_symlink() or not path.is_file():
            continue
        try:
            text = path.read_text(encoding="utf-8", errors="ignore")
        except OSError:
            continue
        if "harnest.a2a" in text or "RemoteAgent" in text:
            return True
    return False


def _tree_has_remote_agent(application: Any) -> bool:
    """Inspect managed definitions and lowered targets for RemoteAgent instances."""

    from .agent_tree import walk_agent_tree

    roots = (
        getattr(application, "managed_definition", None),
        getattr(application, "target", None),
    )
    for root in roots:
        if root is None:
            continue
        for node in walk_agent_tree(root):
            if _is_remote_agent(node):
                return True
            if any(_is_remote_agent(tool) for tool in getattr(node, "tools", ()) or ()):
                return True
    return False


def _is_remote_agent(value: Any) -> bool:
    """Match RemoteAgent objects or bound methods without importing harnest.a2a."""

    candidate = getattr(value, "__self__", value)
    cls = type(candidate)
    return cls.__name__ == "RemoteAgent" and cls.__module__ == "harnest.a2a"


def _uses_sandboxes(application: Any) -> bool:
    """Report whether any agent in the application received sandbox grants."""

    registry = getattr(application, "sandbox_registry", None)
    grants = getattr(registry, "_agents", None)
    return hasattr(grants, "values") and any(bool(item) for item in grants.values())


def _uses_skills(application: Any) -> bool:
    """Report whether any compiled agent scope exposes at least one skill source."""

    registry = getattr(application, "skill_registry", None)
    names = getattr(registry, "agent_names", ())
    return any(bool(registry.scope(name).source_names) for name in names)


def _uses_mcp(directory: Path, listeners: Sequence[Any], application: Any) -> bool:
    """Report whether MCP clients, lifecycle hooks, or authored mcp/ modules exist."""

    if any(str(getattr(item, "phase", "")).startswith("mcp_") for item in listeners):
        return True
    from .agent_tree import walk_agent_tree

    root = getattr(application, "managed_definition", None)
    if root is not None and any(
        bool(getattr(node, "mcp", ())) for node in walk_agent_tree(root)
    ):
        return True
    mcp_dir = directory / "source" / "mcp"
    return mcp_dir.is_dir() and any(
        path.is_file() and path.suffix == ".py" and not path.name.startswith("_")
        for path in mcp_dir.iterdir()
    )


def _selected_requirements(root: Path, extras: list[str]) -> list[str]:
    """Validate direct Python compilation against the same PEP 621 declarations as the CLI."""
    if not extras:
        return []
    dependency_file = "pyproject.toml"
    config = root / "config.yaml"
    if config.is_file():
        settings = yaml.load(config.read_text(encoding="utf-8"), Loader=_UniqueKeyLoader)
        dependency_file = settings.get("spec", {}).get("runtime", {}).get("dependencyFile", dependency_file)
    path = root / _project_relative_path(dependency_file)
    project = tomllib.loads(_read_regular_file(path)).get("project", {})
    groups = project.get("optional-dependencies", {})
    requirements = []
    for extra in extras:
        if extra not in groups:
            raise ValueError(f"unknown compile extra: {extra}")
        requirements.extend(_string_list(groups[extra], f"optional-dependencies.{extra}"))
    return sorted(set(requirements))


def _read_regular_file(path: Path) -> str:
    """Bound configuration reads and reject links before decoding any declarations."""
    if path.is_symlink() or not path.is_file() or path.stat().st_size > 16 * 1024 * 1024:
        raise ValueError(f"{path.name} must be a regular file under 16 MiB")
    return path.read_text(encoding="utf-8")

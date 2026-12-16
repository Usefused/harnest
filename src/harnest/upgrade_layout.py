"""Plan backed-up moves for lifecycle, extension packages and offline evaluations."""

from __future__ import annotations


from typing import TYPE_CHECKING

if TYPE_CHECKING:
    from .extension_descriptors import ExtensionDescriptor

import ast
from pathlib import Path
import re
import symtable

import yaml

from .application_layout import ApplicationLayoutError, lifecycle_directory
from .compile_source import agent_scopes
from .extension_descriptors import (
    ExtensionConventionError,
    discover_upgrade_application_extensions,
    discover_legacy_extensions,
)
from .upgrade import UpgradeAction, _file_digest, _relative, _tree_digest, _rewrite


def plan_application_layout(root: Path, actions: list, blockers: list[str]) -> None:
    """Stage agent folder moves and vacate legacy locations before relocating packages."""

    for scope in sorted(agent_scopes(root)):
        _plan_offline_evals(root, scope, actions, blockers)
    try:
        directory = lifecycle_directory(root)
        canonical = discover_upgrade_application_extensions(root)
        legacy = discover_legacy_extensions(root / "plugins")
    except (ApplicationLayoutError, ExtensionConventionError) as error:
        blockers.append(str(error))
        return
    legacy_root = root / "extensions"
    moving_root = directory == legacy_root
    # Guide-only legacy trees can move too, but never move canonical packages.
    if not (root / "lifecycle").exists() and legacy_root.exists():
        moving_root = moving_root or not any(
            item.directory.parent == legacy_root for item in canonical
        )
    # Vacate legacy root extensions/ into lifecycle/ before relocating extension packages.
    if moving_root:
        _move(root, legacy_root, root / "lifecycle", actions, blockers,
              kind="relocate_lifecycle")
    for descriptor in legacy:
        _plan_package(root, descriptor, actions, blockers, moving_root)
    # Migrate or clean up the retired plugins/ directory after extension packages relocate.
    _plan_agent_plugins_directory(root, legacy, actions, blockers)


def _plan_offline_evals(
    root: Path, scope: Path, actions: list[UpgradeAction], blockers: list[str]
) -> None:
    """Move each whole suite so shared settings and ignored examples stay together."""
    source = scope / "evals"
    if not source.is_symlink() and not source.exists():
        return
    tests = scope / "tests"
    if source.is_symlink() or not source.is_dir():
        blockers.append(f"cannot migrate {source}: expected a regular directory")
        return
    # Reject linked parents before even inspecting a destination outside the agent.
    if tests.is_symlink() or (tests.exists() and not tests.is_dir()):
        blockers.append(f"cannot migrate {source}: {tests} must be a regular directory")
        return
    _move(root, source, tests / "evals", actions, blockers,
          detail="move offline evaluation sets and criteria under tests/")


def _validate_plugins_migration_root(plugins_root: Path) -> str | None:
    """Validate that a legacy plugins/ path is a regular symlink-free directory before migration."""

    # Reject symlinks or regular files occupying the retired plugins/ path.
    if plugins_root.is_symlink() or not plugins_root.is_dir():
        return "plugins must be a regular directory before migration"
    # Reject any nested symlink before computing tree digests or planning relocation.
    if any(item.is_symlink() for item in plugins_root.rglob("*")):
        return f"cannot migrate symlinked tree: {plugins_root}"
    return None


def _has_non_extension_entries(
    plugins_root: Path, legacy: tuple[ExtensionDescriptor, ...]
) -> bool:
    """Report whether plugins/ holds entries other than relocated legacy RuntimePlugin packages."""

    legacy_dirs = {item.directory.resolve() for item in legacy}
    return any(
        child.resolve() not in legacy_dirs for child in sorted(plugins_root.iterdir())
    )


def _plan_agent_plugins_directory(
    root: Path,
    legacy: tuple[ExtensionDescriptor, ...],
    actions: list,
    blockers: list[str],
) -> None:
    """Rename legacy plugins/ to agent-plugins/ or remove it once emptied of extensions."""

    plugins_root = root / "plugins"
    # Nothing to migrate when no legacy plugins/ directory exists.
    if not plugins_root.exists() and not plugins_root.is_symlink():
        return
    blocker = _validate_plugins_migration_root(plugins_root)
    # Stop planning this directory when symlink or file-type invariants fail.
    if blocker is not None:
        blockers.append(blocker)
        return
    # When plugins/ held only legacy RuntimePlugin packages, remove the vacated folder
    # instead of creating an unexpected empty agent-plugins/ directory.
    if legacy and not _has_non_extension_entries(plugins_root, legacy):
        actions.append(
            UpgradeAction(
                "remove_directory",
                _relative(root, plugins_root),
                "remove empty legacy plugins/ directory after relocating extensions",
                digest=_tree_digest(plugins_root),
            )
        )
        return
    destination = root / "agent-plugins"
    # Never overwrite or silently merge an already-present agent-plugins/ directory.
    if destination.exists() or destination.is_symlink():
        blockers.append("both plugins/ and agent-plugins/ exist; merge them manually")
        return
    actions.append(
        UpgradeAction(
            "relocate_agent_plugins",
            _relative(root, plugins_root),
            "rename the retired plugins/ folder to agent-plugins/",
            destination=_relative(root, destination),
            digest=_tree_digest(plugins_root),
        )
    )


def _plan_package(root: Path, descriptor: ExtensionDescriptor, actions: list, blockers: list[str], moving_root: bool) -> None:
    """Move one executable legacy package without touching Agent Plugins."""

    directory = descriptor.directory
    destination = root / "extensions" / descriptor.name
    if not moving_root and (destination.exists() or destination.is_symlink()):
        blockers.append(f"cannot migrate {directory}: destination {destination} exists")
        return
    manifest = directory / "plugin.yaml"
    document = yaml.safe_load(manifest.read_text(encoding="utf-8"))
    document["kind"] = "Extension"
    document["runtime"]["entrypoint"] = "extension:extension"
    if "requires" in document:
        document["requires"] = {"extensions": list(descriptor.requires)}
    contributions = _legacy_contributions(directory)
    if contributions:
        document["contributes"] = contributions
    actions.append(_rewrite(root, manifest, yaml.safe_dump(document, sort_keys=False),
                            "declare the canonical Harnest Extension manifest"))
    _move(root, manifest, directory / "extension.yaml", actions, blockers)
    _plan_entrypoint(root, directory, actions, blockers)
    _plan_extension_project(root, directory, descriptor.name, actions, blockers)
    hooks = directory / "extensions"
    if hooks.exists():
        _move(root, hooks, directory / "lifecycle", actions, blockers)
    # The old root must be vacated before it becomes the package container.
    actions.append(UpgradeAction(
        "relocate_extension", _relative(root, directory),
        "move the runtime package into extensions/ after lifecycle migration",
        destination=_relative(root, destination), digest=_tree_digest(directory),
    ))


def _legacy_contributions(directory: Path) -> dict[str, list[str]]:
    """Make formerly inferred Runtime Plugin content explicit after relocation."""

    result: dict[str, list[str]] = {}
    legacy_lifecycle = directory / "extensions"
    canonical_lifecycle = directory / "lifecycle"
    if legacy_lifecycle.is_dir() or canonical_lifecycle.is_dir():
        result["lifecycle"] = ["lifecycle/"]
    for kind in ("mcp", "skills", "subagents", "tools"):
        if (directory / kind).is_dir():
            result[kind] = [f"{kind}/"]
    return result


def _plan_entrypoint(root: Path, directory: Path, actions: list, blockers: list[str]) -> None:
    """Rename the unambiguous legacy singleton before moving its source file."""

    source = directory / "plugin.py"
    text = source.read_text(encoding="utf-8")
    try:
        symbols = symtable.symtable(text, str(source), "exec")
    except SyntaxError:
        blockers.append(f"cannot migrate {source}: repair its Python syntax first")
        return
    # An existing binding could be business data; never overwrite it with the
    # canonical singleton selected by the manifest.
    if "extension" in symbols.get_identifiers() and symbols.lookup("extension").is_local():
        blockers.append(f"{source} already binds 'extension'; choose its canonical singleton manually")
        return
    try:
        module = compile(text, str(source), "exec", ast.PyCF_ONLY_AST)
    except SyntaxError:
        blockers.append(f"cannot migrate {source}: repair its Python syntax first")
        return
    assignments = [
        node
        for node in module.body
        if isinstance(node, (ast.Assign, ast.AnnAssign))
        and _assignment_name(node) == "plugin"
    ]
    if len(assignments) != 1:
        blockers.append(f"{source} must bind exactly one top-level 'plugin' singleton")
        return
    target = assignments[0].targets[0] if isinstance(assignments[0], ast.Assign) else assignments[0].target
    start = _offset(text, target.lineno, target.col_offset)
    end = _offset(text, target.end_lineno, target.end_col_offset)
    replacement = text[:start] + "extension" + text[end:]
    actions.append(_rewrite(root, source, replacement, "rename the runtime singleton to extension"))
    _move(root, source, directory / "extension.py", actions, blockers)


def _plan_extension_project(
    root: Path,
    directory: Path,
    name: str,
    actions: list,
    blockers: list[str],
) -> None:
    """Prefix a legacy distribution name without reformatting its TOML."""

    path = directory / "pyproject.toml"
    if not path.exists() and not path.is_symlink():
        return
    if path.is_symlink() or not path.is_file():
        blockers.append(f"{path} must be a regular file")
        return
    source = path.read_text(encoding="utf-8")
    replacement = _project_name_source(source, name)
    if replacement is None:
        blockers.append(
            f"{path} must declare one literal [project].name matching {name!r}"
        )
        return
    actions.append(
        _rewrite(
            root,
            path,
            replacement,
            f"rename the extension distribution to harnest-extension-{name}",
        )
    )


def _project_name_source(source: str, name: str) -> str | None:
    """Rewrite the literal project name only inside the PEP 621 table."""

    lines = source.splitlines(keepends=True)
    in_project = False
    matches: list[int] = []
    pattern = re.compile(r'^\s*name\s*=\s*(["\'])([^"\']+)\1\s*(?:#.*)?(?:\r?\n)?$')
    for index, line in enumerate(lines):
        stripped = line.strip()
        if stripped.startswith("[") and stripped.endswith("]"):
            in_project = stripped == "[project]"
            continue
        match = pattern.match(line)
        if in_project and match is not None and match.group(2) == name:
            matches.append(index)
    if len(matches) != 1:
        return None
    line = lines[matches[0]]
    indent = line[: len(line) - len(line.lstrip())]
    newline = "\n" if line.endswith("\n") else ""
    lines[matches[0]] = f'{indent}name = "harnest-extension-{name}"{newline}'
    return "".join(lines)


def _assignment_name(node: ast.Assign | ast.AnnAssign) -> str | None:
    """Return one simple assignment target without accepting unpacking."""

    if isinstance(node, ast.Assign):
        return node.targets[0].id if len(node.targets) == 1 and isinstance(node.targets[0], ast.Name) else None
    return node.target.id if isinstance(node.target, ast.Name) else None


def _offset(source: str, line: int, column: int) -> int:
    """Convert an AST source coordinate into a text offset."""

    return sum(len(value) for value in source.splitlines(keepends=True)[: line - 1]) + column


def _move(root: Path, source: Path, destination: Path, actions: list,
          blockers: list[str], *, kind: str = "move",
          detail: str = "adopt the lifecycle/ and extensions/ folder contract") -> None:
    """Reject collisions and links before recording a digest-bound move."""

    if destination.exists() or destination.is_symlink():
        blockers.append(f"cannot move {source}: destination {destination} exists")
        return
    if source.is_symlink() or any(item.is_symlink() for item in source.rglob("*")):
        blockers.append(f"cannot migrate symlinked tree: {source}")
        return
    digest = _tree_digest(source) if source.is_dir() else _file_digest(source)
    actions.append(UpgradeAction(kind, _relative(root, source), detail,
                                 destination=_relative(root, destination), digest=digest))

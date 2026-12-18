"""Select compiled source content without inferring arbitrary Python file reads."""
from __future__ import annotations

from pathlib import Path

from .compile_selection import FILENAME


_PROJECT_FILES = frozenset({
    "config.yaml", "server.yaml", "agent-card.yaml", "pyproject.toml",
    "harnest.lock", "harnest-runtime.lock", FILENAME,
    # Compiled units: the startup cache check hashes these against the build.
    "go.mod", "go.sum", "package.json", "package-lock.json",
})
_SOURCE_SUFFIXES = frozenset({".py", ".pyi", ".go"})
# JavaScript is common in UI assets, so it is only source inside unit folders.
_UNIT_SCRIPT_SUFFIXES = frozenset({".ts", ".js"})
_UNIT_FOLDERS = frozenset({"tools", "tasks", "cron", "lib"})
# MCPClient.from_openapi reads its document when the connection opens, so a
# document next to the client must be part of the artifact.
_SPEC_SUFFIXES = frozenset({".json", ".yaml", ".yml"})


def compile_source_paths(root: Path) -> frozenset[Path]:
    """Keep runtime code and conventional capabilities without copying project documentation."""
    scopes = agent_scopes(root)
    trees = []
    for scope in scopes:
        # Installed capabilities are package boundaries: preserve their assets and
        # portable executables together rather than guessing which files they read.
        trees.extend(_capability_trees(scope))
    selected = {
        path.relative_to(root) for path in root.rglob("*")
        if _included_file(path, root, scopes, trees)
    }
    selected.add(_dependency_file(root))
    return frozenset(selected)


def _capability_trees(scope: Path) -> list[Path]:
    """Retain installed packages rather than the parent folder's guides and samples."""
    result = []
    # Preserve complete package directories for skills, Agent Plugins, and Harnest Extensions.
    for name in ("skills", "agent-plugins", "extensions"):
        for child in (scope / name).glob("*"):
            # Skip hidden and underscore-prefixed placeholder entries so guides are not bundled.
            if child.is_dir() and not child.name.startswith((".", "_")):
                result.append(child)
    return result


def agent_scopes(root: Path) -> frozenset[Path]:
    """Identify the root and nested agent folders that own conventional resources."""
    scopes = {root}
    pending = [root]
    while pending:
        directory = pending.pop() / "subagents"
        if directory.is_symlink():
            continue
        for child in directory.glob("*/agent.py"):
            if child.parent.name.startswith((".", "_")) or child.parent.is_symlink():
                continue
            scopes.add(child.parent)
            pending.append(child.parent)
    return frozenset(scopes)


def _included_file(path: Path, root: Path, scopes: frozenset[Path], trees: list[Path]) -> bool:
    """Apply inclusion rules independently of the stricter shared exclusion policy."""
    if path.suffix in _SOURCE_SUFFIXES or _unit_script(path, root):
        return True
    if path.parent == root and path.name in _PROJECT_FILES:
        return True
    if _agent_file(path, scopes):
        return True
    return any(path == tree or tree in path.parents for tree in trees)


def _unit_script(path: Path, root: Path) -> bool:
    """Include JS/TS units and shared code, but not scripts elsewhere."""

    if path.suffix not in _UNIT_SCRIPT_SUFFIXES:
        return False
    parts = path.relative_to(root).parts
    return len(parts) > 1 and parts[0] in _UNIT_FOLDERS


def _agent_file(path: Path, scopes: frozenset[Path]) -> bool:
    """Keep the data files that each agent folder owns by convention."""
    if path.name == "instructions.md" and path.parent in scopes:
        return True
    return _evaluation_file(path, scopes) or _mcp_document(path, scopes)


def _mcp_document(path: Path, scopes: frozenset[Path]) -> bool:
    """Keep OpenAPI documents that an agent stores in its ``mcp/`` folder."""

    return path.suffix in _SPEC_SUFFIXES and any(scope / "mcp" in path.parents for scope in scopes)


def _evaluation_file(path: Path, scopes: frozenset[Path]) -> bool:
    """Keep conventional evaluation declarations available to compiled-agent tooling."""
    return (
        path.parts[-3:-1] == ("tests", "evals") and path.parents[2] in scopes
        and (path.name == "test_config.json" or path.name.endswith((".evalset.json", ".test_config.json")))
    )


def _dependency_file(root: Path) -> Path:
    """Retain configured Python metadata needed for dependency inspection after copying."""
    import yaml
    from .server_config import _UniqueKeyLoader

    config = root / "config.yaml"
    if not config.is_file():
        return Path("pyproject.toml")
    settings = yaml.load(config.read_text(encoding="utf-8"), Loader=_UniqueKeyLoader)
    return Path(settings.get("spec", {}).get("runtime", {}).get("dependencyFile", "pyproject.toml"))

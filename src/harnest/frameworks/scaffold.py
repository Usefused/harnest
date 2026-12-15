"""Read the ``harnest init`` starter files a framework adapter ships.

An adapter package may hold a ``scaffold/`` folder beside ``framework.json``
with the same layout Harnest's default frameworks use in the Go CLI:

- ``scaffold/advanced/`` holds the files ``harnest init --mode advanced`` writes,
  at least ``agent.py`` (or ``agent.py.tmpl``).
- ``scaffold/starter/`` optionally replaces shared starter files in every mode.

Files ending in ``.tmpl`` are Go text/template files that receive ``{{.Name}}``,
the agent's Python identifier; the Go CLI renders them exactly as it renders
the defaults' templates. This module only reads and checks the files, so a
plugin's scaffold never runs code while ``harnest init`` collects it.
"""

from __future__ import annotations

from importlib import resources
from importlib.resources.abc import Traversable
from pathlib import PurePosixPath

from .registry import adapter_package

SCAFFOLD_FOLDER = "scaffold"
"""Folder beside ``framework.json`` that holds an adapter's init files."""

SCAFFOLD_KINDS = ("starter", "advanced")
"""Subfolders init reads; anything else in ``scaffold/`` is ignored."""

# Files owned by the CLI itself: init writes them from the command line
# (framework name, plugin package, lock), so a scaffold may not replace them.
PROTECTED_PATHS = frozenset({"config.yaml", "harnest.lock", "pyproject.toml"})
_MAX_FILES = 200
_MAX_FILE_BYTES = 256 * 1024


class ScaffoldError(ValueError):
    """A framework's scaffold folder holds a file ``harnest init`` will not write."""


def framework_scaffold(name: str) -> dict[str, str]:
    """Return a framework's raw scaffold files keyed ``<kind>/<relative path>``.

    A framework without a ``scaffold/`` folder returns an empty mapping; init
    then writes only Harnest's shared starter files.
    """

    root = resources.files(adapter_package(name)).joinpath(SCAFFOLD_FOLDER)
    files: dict[str, str] = {}
    if not root.is_dir():
        return files
    for kind in SCAFFOLD_KINDS:
        folder = root.joinpath(kind)
        if folder.is_dir():
            _collect(folder, PurePosixPath(kind), files)
    return files


def _collect(folder: Traversable, prefix: PurePosixPath, files: dict[str, str]) -> None:
    """Add every text file under folder, depth first, enforcing the scaffold limits."""

    for entry in sorted(folder.iterdir(), key=lambda item: item.name):
        if entry.name == "__pycache__":
            continue
        path = prefix / entry.name
        if entry.is_dir():
            _collect(entry, path, files)
            continue
        _check_target(path)
        if len(files) >= _MAX_FILES:
            raise ScaffoldError(f"scaffold has more than {_MAX_FILES} files")
        data = entry.read_bytes()
        if len(data) > _MAX_FILE_BYTES:
            raise ScaffoldError(f"scaffold file {path} is larger than {_MAX_FILE_BYTES} bytes")
        try:
            files[str(path)] = data.decode("utf-8")
        except UnicodeDecodeError as error:
            raise ScaffoldError(f"scaffold file {path} is not UTF-8 text") from error


def _check_target(path: PurePosixPath) -> None:
    """Reject files that would land on CLI-owned paths or inside ``.harnest``."""

    target = PurePosixPath(*path.parts[1:])
    written = target.with_suffix("") if target.suffix == ".tmpl" else target
    if str(written) in PROTECTED_PATHS or written.parts[0] == ".harnest":
        raise ScaffoldError(f"scaffold file {path} would replace {written}, which harnest init owns")


__all__ = ["PROTECTED_PATHS", "SCAFFOLD_FOLDER", "SCAFFOLD_KINDS", "ScaffoldError", "framework_scaffold"]

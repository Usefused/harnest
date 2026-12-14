"""Shared policy for authored files excluded from compiled source artifacts."""

from __future__ import annotations

from pathlib import Path


IGNORED_SOURCE_DIRECTORIES = frozenset(
    {
        ".adk",
        ".git",
        ".harnest",
        ".mypy_cache",
        ".pytest_cache",
        ".ruff_cache",
        ".venv",
        "__pycache__",
        # JavaScript units are bundled with their dependencies at compile time.
        "node_modules",
        "venv",
    }
)

_IGNORED_SOURCE_FILES = frozenset(
    {"harnest-development.lock", "harnest-eval.lock", "harnest-compile.lock"}
)


def ignored_source_path(relative: Path) -> bool:
    """Exclude generated state and local secrets from every source identity."""

    if any(part in IGNORED_SOURCE_DIRECTORIES for part in relative.parts):
        return True
    return (
        relative.name in _IGNORED_SOURCE_FILES
        or relative.name == ".env"
        or relative.name.startswith(".env.")
    )


__all__ = ["IGNORED_SOURCE_DIRECTORIES", "ignored_source_path"]

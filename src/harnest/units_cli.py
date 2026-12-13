"""``harnest units``: prepare the language libraries compiled units import."""

from __future__ import annotations

import json
from pathlib import Path
from typing import Any

from .compiled_units import sync_libraries


def add_units_parser(subparsers: Any) -> None:
    """Register ``units sync`` on the Python Harnest CLI."""

    parser = subparsers.add_parser(
        "units", help="prepare the libraries that compiled tools, tasks, and cron jobs import"
    )
    parser.add_argument("operation", choices=("sync",))
    parser.add_argument("--project", type=Path, default=Path("."))


def run_units_command(args: Any) -> int:
    """Write the bundled unit libraries into .harnest/sdk for builds and editors."""

    root = Path(args.project).resolve()
    if not (root / "config.yaml").is_file():
        raise ValueError(f"{root} is not a Harnest agent (no config.yaml)")
    print(json.dumps(sync_libraries(root), sort_keys=True))
    return 0


__all__ = ["add_units_parser", "run_units_command"]

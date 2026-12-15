"""Command-line entry the Go CLI runs inside an agent environment for framework facts.

``python -m harnest.frameworks scaffold NAME`` prints ``{"files": {...}}``: the
raw ``harnest init`` scaffold files the framework's adapter ships (see
``scaffold.py``). The CLI runs it after installing a plugin framework's package,
because only that environment can import the adapter.
"""

from __future__ import annotations

import argparse
import json
import sys

from .base import UnknownFrameworkError
from .scaffold import ScaffoldError, framework_scaffold


def main(argv: list[str] | None = None) -> int:
    """Run one subcommand and print its JSON result, or an error on stderr."""

    parser = argparse.ArgumentParser(prog="python -m harnest.frameworks")
    commands = parser.add_subparsers(dest="command", required=True)
    scaffold = commands.add_parser("scaffold", help="print a framework's harnest init scaffold files as JSON")
    scaffold.add_argument("name")
    arguments = parser.parse_args(argv)
    try:
        files = framework_scaffold(arguments.name)
    except (ScaffoldError, UnknownFrameworkError) as error:
        print(f"harnest: {error}", file=sys.stderr)
        return 2
    json.dump({"files": files}, sys.stdout)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

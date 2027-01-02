"""Worker entrypoint (`python -m harnest.sdk`) that serves Python tools, tasks, cron jobs and hooks in exec or serve mode."""

from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import sys
from typing import BinaryIO, Sequence

from . import serve_protocol
from .loader import load_app_and_units


def _resolve_targets(args: argparse.Namespace) -> list[str]:
    """Assemble target specs from CLI arguments, IR flags, or environment variables."""
    targets = list(args.targets or [])
    # Support explicit IR-style `--module` / `--symbol` pairing used by Go supervisors.
    if args.module:
        spec = f"{args.module}:{args.symbol}" if args.symbol else args.module
        targets.append(spec)
    if args.entrypoint:
        targets.append(args.entrypoint)
    # Fall back to environment configuration when invoked with no positional arguments.
    if not targets:
        env_target = os.environ.get("HARNEST_UNIT_TARGET") or os.environ.get("HARNEST_UNIT_ENTRYPOINT")
        if env_target:
            targets.append(env_target)
    return targets


def _parse_args(argv: Sequence[str] | None = None) -> argparse.Namespace:
    """Parse CLI options for launching a Fused Python unit worker."""
    parser = argparse.ArgumentParser(prog="harnest.sdk", description="Run Harnest Python units over protocol v1.")
    parser.add_argument("targets", nargs="*", help="Target specs (module:symbol, file.py, or tools/ dir).")
    parser.add_argument("--module", default="", help="Python module path to load.")
    parser.add_argument("--symbol", default="", help="Symbol name inside --module.")
    parser.add_argument("--entrypoint", default="", help="Filesystem entrypoint path or module spec.")
    parser.add_argument("--name", default="", help="Override unit name for single-target invocations.")
    parser.add_argument("--mode", choices=("exec", "serve"), default="", help="Override HARNEST_UNIT_MODE.")
    parser.add_argument("--describe", action="store_true", help="Inspect tools/tasks/cron/hooks via AST and print unit descriptors JSON.")
    return parser.parse_args(argv)


def _run_describe_cli(raw_targets: list[str]) -> int:
    """Inspect a project directory via AST and emit protocol v1 unit descriptors as JSON."""
    # The AST inspector is a build tool and is omitted from standalone workers.
    from .describe import describe_directory

    root = Path(raw_targets[0]).resolve() if raw_targets else Path.cwd()
    payload = describe_directory(root)
    sys.stdout.write(json.dumps(payload, indent=2) + "\n")
    sys.stdout.flush()
    return 0


def _isolate_protocol_stdout() -> BinaryIO | None:
    """Duplicate OS fd 1 for NDJSON protocol output and redirect fd 1 and sys.stdout to stderr."""
    # Skip fd duplication only when running under a non-OS fake stream (e.g. in-process test capture).
    if not hasattr(sys.stdout, "fileno") or not hasattr(sys.stderr, "fileno"):
        return None
    try:
        sys.stdout.flush()
        proto_fd = os.dup(1)
        os.dup2(2, 1)
        sys.stdout = sys.stderr
        return os.fdopen(proto_fd, "wb")
    except OSError:
        return None


def main(argv: Sequence[str] | None = None) -> int:
    """Load configured Python units and serve protocol v1 requests or run AST describe mode."""
    arg_list = list(sys.argv[1:] if argv is None else argv)
    # Support `python -m harnest.sdk describe [dir]` subcommand without interfering with file targets.
    if arg_list and arg_list[0] == "describe":
        return _run_describe_cli(arg_list[1:])
    args = _parse_args(arg_list)
    if args.describe:
        return _run_describe_cli(list(args.targets or []))
    # Propagate explicit --mode flag to HARNEST_UNIT_MODE for uniform inspection.
    if args.mode:
        os.environ["HARNEST_UNIT_MODE"] = args.mode
    targets = _resolve_targets(args)
    if not targets:
        raise SystemExit("harnest.sdk worker requires at least one target (--module, --entrypoint, or positional spec)")
    # Isolate protocol stdout BEFORE load_units() so import-time prints cannot corrupt NDJSON frames.
    proto_out = _isolate_protocol_stdout()
    try:
        units, app_provider = load_app_and_units(targets, alias=args.name or None)
        serve_protocol(units, stdout=proto_out, app_description=app_provider)
    finally:
        if proto_out is not None:
            proto_out.close()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

"""Python side of the ``harnest`` CLI.

The Go binary (cmd/harnest) runs ``python -m harnest.cli <command>`` inside the
agent's managed environment for ``compile``, ``test``, ``mcp``, ``channels``,
``upgrade``, ``pack`` and ``plan`` (export an orchestrator as JSON). Results go
to stdout; errors print as ``harnest: ...`` with exit code 2.
"""

from __future__ import annotations

import argparse
import importlib.util
import json
import os
import re
import sys
from pathlib import Path

from .frameworks.registry import DEFAULT_FRAMEWORK, framework_names
from .bundle import BundleError, compile_artifact
from .orchestrator import AgentSource, Orchestrator, define_orchestrator
from .upgrade import UpgradeError, apply_upgrade, plan_upgrade, render_upgrade_plan

_CLI_NAME_PATTERN = re.compile(r"^[a-z][a-z0-9-]{0,62}$")


def cli_name() -> str:
    """Return the active branded CLI command name, defaulting to 'harnest'."""
    override = os.environ.get("HARNEST_CLI_NAME", "").strip()
    # Accept only valid kebab-case command names so untrusted env values cannot inject control characters.
    if override and _CLI_NAME_PATTERN.fullmatch(override):
        return override
    return "harnest"


def load_orchestrator(path: Path) -> Orchestrator:
    path = path.resolve()
    spec = importlib.util.spec_from_file_location("_harnest_user_orchestrator", path)
    if spec is None or spec.loader is None:
        raise ValueError(f"cannot import orchestrator from {path}")
    module = importlib.util.module_from_spec(spec)
    module.__dict__.update(
        {
            "AgentSource": AgentSource,
            "Orchestrator": Orchestrator,
            "define_orchestrator": define_orchestrator,
        }
    )
    spec.loader.exec_module(module)
    value = getattr(module, "orchestrator", None)
    if not isinstance(value, Orchestrator):
        raise ValueError(f"{path} must export an Orchestrator named 'orchestrator'")
    return value


def main(argv: list[str] | None = None) -> int:
    """Parse one Harnest command and translate expected failures to exit codes."""

    arguments = list(sys.argv[1:] if argv is None else argv)
    if arguments[:1] == ["pack"]:
        # Pack actions forward company arguments verbatim, so they own parsing.
        from .authoring.pack_cli import run_pack_command

        return run_pack_command(arguments[1:])
    parser = argparse.ArgumentParser(prog=cli_name())
    subparsers = parser.add_subparsers(dest="command", required=True)
    from .mcp_cli import add_mcp_parser, run_mcp_command
    from .channel_cli import add_channels_parser, run_channels_command
    from .units_cli import add_units_parser, run_units_command

    add_mcp_parser(subparsers)
    add_channels_parser(subparsers)
    add_units_parser(subparsers)
    # Commands that own their own argument handling dispatch by name.
    delegated = {
        "mcp": run_mcp_command,
        "channels": run_channels_command,
        "units": run_units_command,
    }
    plan_parser = subparsers.add_parser("plan", help="export a Python orchestrator as JSON")
    plan_parser.add_argument("orchestrator", type=Path)
    compile_parser = subparsers.add_parser(
        "compile",
        help="compile and validate a filesystem agent",
    )
    compile_parser.add_argument("--source-run", action="store_true", help=argparse.SUPPRESS)
    compile_parser.add_argument("agent", type=Path)
    compile_parser.add_argument("--output", type=Path, required=True)
    compile_parser.add_argument(
        "--entrypoint",
        default="agent:root_agent",
        help="root export in agent:<symbol> form (default: agent:root_agent)",
    )
    compile_parser.add_argument(
        "--framework", choices=framework_names(), default=DEFAULT_FRAMEWORK
    )
    compile_parser.add_argument(
        "--mode", choices=("managed", "advanced"), default="managed"
    )
    compile_parser.add_argument(
        "--enable-cli",
        action="store_true",
        help="allow the compiled artifact to invoke the agent from its launcher",
    )
    test_parser = subparsers.add_parser(
        "test",
        help="compile an agent and run its pytest suites",
    )
    from ._eval_components import add_selection_flags, command_selection

    add_selection_flags(test_parser, test=True)
    test_parser.add_argument("agent", type=Path)
    test_parser.add_argument(
        "--smoke",
        action="store_true",
        help="run tests/smoke in addition to tests/unit",
    )
    test_parser.add_argument(
        "--framework", choices=framework_names(), default=DEFAULT_FRAMEWORK
    )
    test_parser.add_argument(
        "--mode", choices=("managed", "advanced"), default="managed"
    )
    test_parser.add_argument(
        "--enable-cli",
        action="store_true",
        help=argparse.SUPPRESS,
    )
    test_parser.add_argument(
        "--evals",
        action="store_true",
        help="run validated evals after Python tests pass",
    )
    test_parser.add_argument(
        "--eval-trajectory",
        choices=("business", "strict"),
        default="business",
        help="tool trajectory policy for evals (default: business)",
    )
    test_parser.add_argument(
        "--no-output",
        action="store_true",
        help="suppress output from unit, smoke, and eval tests",
    )
    test_parser.add_argument(
        "--eval-output",
        type=Path,
        help="write the complete structured eval result to this JSON file",
    )
    upgrade_parser = subparsers.add_parser(
        "upgrade",
        help="plan or apply an existing agent repository migration",
    )
    upgrade_parser.add_argument("agent", type=Path)
    upgrade_parser.add_argument(
        "--apply",
        action="store_true",
        help="apply the displayed destructive changes after creating backups",
    )
    args = parser.parse_args(arguments)

    try:
        if args.command in delegated:
            return delegated[args.command](args)
        if args.command == "compile":
            manifest = compile_artifact(
                args.agent,
                args.output,
                entrypoint=args.entrypoint,
                framework=args.framework,
                mode=args.mode,
                cli_enabled=args.enable_cli,
                bundle_selection=not args.source_run,
            )
            print(json.dumps(manifest, sort_keys=True))
            return 0
        if args.command == "test":
            # The production compiler environment intentionally excludes pytest;
            # load the testing surface only after the user selects this command.
            from .testing import run_agent_tests

            with command_selection(args):
                return run_agent_tests(
                    args.agent,
                    include_smoke=args.smoke,
                    include_evals=args.evals,
                    eval_trajectory=args.eval_trajectory,
                    no_output=args.no_output,
                    eval_output=args.eval_output,
                    framework=args.framework,
                    mode=args.mode,
                    cli_enabled=args.enable_cli,
                )
        if args.command == "upgrade":
            return _run_upgrade(args.agent, apply=args.apply)
        orchestrator = load_orchestrator(args.orchestrator)
        print(orchestrator.to_json(project_root=args.orchestrator.resolve().parent))
        return 0
    except (
        BundleError,
        UpgradeError,
        OSError,
        RuntimeError,
        TypeError,
        ValueError,
    ) as exc:
        print(f"{cli_name()}: {exc}", file=sys.stderr)
        return 2


def _run_upgrade(agent: Path, *, apply: bool) -> int:
    """Display the current migration plan before optionally applying its backed-up changes."""
    plan = plan_upgrade(agent)
    if not apply:
        print(render_upgrade_plan(plan), end="")
        return 2 if plan.blockers else 0
    # --apply authorizes the writes; flushing the effective plan keeps them visible.
    print(render_upgrade_plan(plan, applying=True), end="", flush=True)
    backup = apply_upgrade(plan)
    if backup is not None:
        print(f"Upgrade applied. Backup: {backup}")
    else:
        print("No changes applied.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

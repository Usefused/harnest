"""Unified CLI entrypoint for harnest-wrapper."""

from __future__ import annotations

import argparse
import asyncio
import sys

from .adk import ADKGovernanceWrapper
from .governance import BaseGovernanceWrapper, load_entrypoint
from .langgraph import LangGraphGovernanceWrapper
from .protocol import LoopProtocolServer

_WRAPPERS: dict[str, type[BaseGovernanceWrapper]] = {
    "adk": ADKGovernanceWrapper,
    "langgraph": LangGraphGovernanceWrapper,
}


def build_wrapper(framework: str, target: object, *, name: str = "") -> BaseGovernanceWrapper:
    """Instantiate the framework-specific wrapper shim for a loaded target object."""
    cls = _WRAPPERS.get(framework.strip().lower())
    if cls is None:
        raise ValueError(f"unsupported framework {framework!r} (expected one of {sorted(_WRAPPERS)})")
    return cls(target, name=name)


def main(argv: list[str] | None = None) -> None:
    """Parse arguments, isolate protocol stdout from user print() calls, load the entrypoint, and serve LoopProtocol."""
    parser = argparse.ArgumentParser(description="Run a Google ADK or LangGraph agent under Fused Harnest governance over stdio.")
    parser.add_argument("--framework", required=True, choices=sorted(_WRAPPERS), help="Target agent framework.")
    parser.add_argument("--entrypoint", required=True, help="Target module:symbol pointing to the agent or graph.")
    parser.add_argument("--name", default="", help="Optional logical agent or graph name.")
    args = parser.parse_args(argv)
    # Keep real stdout dedicated to LoopProtocol NDJSON frames so user module/tool print() calls go safely to stderr.
    protocol_out = sys.stdout
    sys.stdout = sys.stderr
    wrapper = build_wrapper(args.framework, load_entrypoint(args.entrypoint), name=args.name)
    asyncio.run(LoopProtocolServer(wrapper, out=protocol_out).serve_stdio())


if __name__ == "__main__":
    main()

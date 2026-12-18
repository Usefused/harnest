"""CLI entrypoint running a LangGraph target over LoopProtocol v1 stdio NDJSON."""

from __future__ import annotations

import argparse
import asyncio
from collections.abc import Sequence

from .bridge import LangGraphLoopBridge, load_entrypoint
from .protocol import StdioProtocolServer


def parse_args(argv: Sequence[str] | None = None) -> argparse.Namespace:
    """Parse CLI flags for selecting the target LangGraph entrypoint."""
    parser = argparse.ArgumentParser(prog="harnest_loop_langgraph")
    parser.add_argument("--entrypoint", required=True, help="Target 'module:symbol' StateGraph or Pregel")
    parser.add_argument("--name", default="", help="Optional loop name override for initialize")
    return parser.parse_args(argv)


def main(argv: Sequence[str] | None = None) -> int:
    """Load the LangGraph entrypoint and serve LoopProtocol v1 until shutdown or EOF."""
    args = parse_args(argv)
    target = load_entrypoint(args.entrypoint)
    bridge = LangGraphLoopBridge(target, name=args.name)
    server = StdioProtocolServer(bridge)
    return asyncio.run(server.serve())


if __name__ == "__main__":
    raise SystemExit(main())

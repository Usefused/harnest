"""CLI entrypoint running a LangGraph target over LoopProtocol v1 stdio NDJSON."""

from __future__ import annotations

import argparse
import asyncio
from collections.abc import Sequence
import os
import sys
from typing import TextIO

from .protocol import StdioProtocolServer


def _isolate_protocol_stdout() -> TextIO:
    """Duplicate OS fd 1 for NDJSON framing and redirect stdout to stderr before user imports."""
    sys.stdout.flush()
    proto_fd = os.dup(1)
    # Route print() and native C writes on fd 1 to stderr so protocol NDJSON stays uncorrupted.
    os.dup2(2, 1)
    sys.stdout = sys.stderr
    return os.fdopen(proto_fd, "w", encoding="utf-8", buffering=1, closefd=True)


def parse_args(argv: Sequence[str] | None = None) -> argparse.Namespace:
    """Parse CLI flags for selecting the target LangGraph entrypoint."""
    parser = argparse.ArgumentParser(prog="harnest_loop_langgraph")
    parser.add_argument("--entrypoint", required=True, help="Target 'module:symbol' StateGraph or Pregel")
    parser.add_argument("--name", default="", help="Optional loop name override for initialize")
    return parser.parse_args(argv)


def main(argv: Sequence[str] | None = None) -> int:
    """Load the LangGraph entrypoint and serve LoopProtocol v1 until shutdown or EOF."""
    args = parse_args(argv)
    # Isolate fd 1 BEFORE importing user entrypoints so import-time prints cannot corrupt NDJSON.
    proto_out = _isolate_protocol_stdout()
    try:
        from .bridge import LangGraphLoopBridge, load_entrypoint

        target = load_entrypoint(args.entrypoint)
        bridge = LangGraphLoopBridge(target, name=args.name)
        server = StdioProtocolServer(bridge, stdout=proto_out)
        return asyncio.run(server.serve())
    finally:
        proto_out.close()


if __name__ == "__main__":
    raise SystemExit(main())

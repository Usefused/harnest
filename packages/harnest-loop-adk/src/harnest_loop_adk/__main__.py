"""CLI entrypoint running a Google ADK target over LoopProtocol v1 stdio or HTTP+SSE."""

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
    """Parse CLI flags for selecting the target entrypoint and transport mode."""
    parser = argparse.ArgumentParser(prog="harnest_loop_adk")
    parser.add_argument("--entrypoint", required=True, help="Target 'module:symbol' ADK App, Agent, or Runner")
    parser.add_argument("--name", default="", help="Optional loop name override for initialize/describe")
    parser.add_argument("--transport", choices=["stdio", "http"], default="stdio", help="Protocol transport mode")
    parser.add_argument("--host", default="127.0.0.1", help="Bind host when --transport=http")
    parser.add_argument("--port", type=int, default=8080, help="Bind port when --transport=http")
    return parser.parse_args(argv)


def main(argv: Sequence[str] | None = None) -> int:
    """Load the ADK entrypoint and serve LoopProtocol v1 until shutdown or EOF."""
    args = parse_args(argv)
    # Isolate fd 1 BEFORE importing user entrypoints in stdio mode so import-time prints cannot corrupt NDJSON.
    proto_out: TextIO | None = _isolate_protocol_stdout() if args.transport == "stdio" else None
    try:
        from .bridge import ADKLoopBridge, load_entrypoint

        target = load_entrypoint(args.entrypoint)
        bridge = ADKLoopBridge(target, name=args.name)
        # Run HTTP+SSE server only when explicitly requested via --transport=http.
        if args.transport == "http":
            import uvicorn
            from .http_server import create_http_app

            uvicorn.run(create_http_app(bridge), host=args.host, port=args.port, log_level="warning")
            return 0
        server = StdioProtocolServer(bridge, stdout=proto_out)
        return asyncio.run(server.serve())
    finally:
        if proto_out is not None:
            proto_out.close()


if __name__ == "__main__":
    raise SystemExit(main())

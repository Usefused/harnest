"""CLI entrypoint running a Google ADK target over LoopProtocol v1 stdio or HTTP+SSE."""

from __future__ import annotations

import argparse
import asyncio
from collections.abc import Sequence

from .bridge import ADKLoopBridge, load_entrypoint
from .protocol import StdioProtocolServer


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
    target = load_entrypoint(args.entrypoint)
    bridge = ADKLoopBridge(target, name=args.name)
    # Run HTTP+SSE server only when explicitly requested via --transport=http.
    if args.transport == "http":
        import uvicorn
        from .http_server import create_http_app

        uvicorn.run(create_http_app(bridge), host=args.host, port=args.port, log_level="warning")
        return 0
    server = StdioProtocolServer(bridge)
    return asyncio.run(server.serve())


if __name__ == "__main__":
    raise SystemExit(main())

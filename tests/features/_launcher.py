"""Start agent servers quickly: import the slow libraries once, then fork.

Each server is still its own process with its own port, database connections, and event
loop, so killing one is a real crash. Where fork is missing, every server starts cold.
"""

from __future__ import annotations

import contextlib
import importlib
import json
import os
import signal
import sys
import time
from typing import Any

# Only speed depends on these lists. A server imports whatever is missing by itself.
_SHARED = (
    "harnest.runtime", "harnest.runtime_pipeline", "harnest.runtime_a2a", "harnest.runtime_agui",
    "harnest.playground", "harnest.playground_studio", "harnest.store", "harnest.durable",
    "openai.resources.chat.completions", "asyncpg", "uvicorn.protocols.http.auto", "uvicorn.protocols.websockets.auto",
)
_FRAMEWORKS = {
    "adk": ("google.adk.runners", "google.adk.workflow", "google.adk.models.lite_llm"),
    "langgraph": ("langchain.agents", "langgraph.graph", "langchain_litellm"),
}


def preload(framework: str) -> None:
    """Import what one server needs. The other framework stays out, as in production."""
    adapter = f"harnest.frameworks.{framework}.runtime"
    for name in (*_SHARED, adapter, *_FRAMEWORKS[framework]):
        with contextlib.suppress(ImportError):
            importlib.import_module(name)
    _warm_model_client()


def _warm_model_client() -> None:
    """Load what the model client imports on its first call.

    Known issue: on ADK that call blocks the server for seconds on a cold machine. With the
    short lease of a test agent, the server then takes its own live run for abandoned.
    """
    import litellm

    litellm.completion(
        model="openai/test", api_key="test", mock_response="ready",
        messages=[{"role": "user", "content": "hello"}],
    )


def serve(order: dict[str, Any]) -> None:
    """Become the server that ``harnest-agent serve`` would be."""
    log = os.open(order["log"], os.O_WRONLY | os.O_CREAT | os.O_APPEND)
    for stream in (1, 2):
        os.dup2(log, stream)
    os.environ.update(order["environment"])
    if order["clock_ahead"]:
        # Start in the future, so a test need not wait until tomorrow morning.
        now, ahead = time.time, order["clock_ahead"]
        time.time = lambda: now() + ahead
    from harnest.runtime import main

    raise SystemExit(main(["--artifact", order["artifact"], "serve", "--port", str(order["port"])]))


def main() -> None:
    """Read one order per line, and answer each with the new server's process ID."""
    preload(sys.argv[1])
    signal.signal(signal.SIGCHLD, signal.SIG_IGN)  # Let the system remove finished servers.
    print("ready", flush=True)
    for line in sys.stdin:
        child = os.fork()
        if child == 0:
            signal.signal(signal.SIGCHLD, signal.SIG_DFL)
            os.dup2(os.open(os.devnull, os.O_RDONLY), 0)
            serve(json.loads(line))
        print(child, flush=True)


if __name__ == "__main__":
    if sys.argv[1] == "--once":
        serve(json.loads(sys.argv[2]))
    main()

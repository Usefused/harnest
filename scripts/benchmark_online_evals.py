"""Measure serving CPU and latency with online evaluations disabled and at full coverage.

Run with PYTHONPATH=src:tests/python python scripts/benchmark_online_evals.py --profile
from a development checkout. No model, network service or credentials are needed.
"""

from __future__ import annotations

import argparse
from collections.abc import Callable
from contextlib import ExitStack
import gc
from math import ceil
from pathlib import Path
from statistics import median
from tempfile import TemporaryDirectory
import time
from typing import Any
from unittest.mock import patch

from fastapi.testclient import TestClient
from starlette.types import Receive, Scope, Send

from _session_store_fixture import write_session_store
from test_eval_online import Auth
from test_neutral_runtime import FakeDriver

from harnest._eval_online_runtime import OnlineRuntime
from harnest._eval_process import ProcessDispatcher
from harnest.extension_loader import discover_extensions
from harnest.neutral_runtime import create_neutral_app

_WARMUP = 150


def _client(root: Path, enabled: bool, cpu: list[int]) -> TestClient:
    """Use one deterministic tool round trip and the actual evaluation subprocess."""
    write_session_store(root)
    if enabled:
        (root / "lifecycle" / "measure.py").write_text(f"""
from harnest import lifecycle, evals

@lifecycle.storage.custom("db")
def db():
    return evals.SQLiteEvalStore({str(root / "bench.db")!r}, namespace="bench")

@evals.online(store="db", sample_rate=1)
def check(event):
    return None
""")
    config = discover_extensions(root / "lifecycle", framework="adk")
    app = create_neutral_app(
        FakeDriver(),
        lifecycle_extensions=config.listeners,
        custom_stores=config.storage_registry.custom,
        authenticator=Auth(),
        playground_enabled=False,
    )

    async def measured(scope: Scope, receive: Receive, send: Send) -> None:
        """Count the ASGI thread's CPU separately from the client and sender."""
        if scope["type"] != "http" or scope["path"] != "/responses":
            return await app(scope, receive, send)
        start = time.thread_time_ns()
        await app(scope, receive, send)
        cpu.append(time.thread_time_ns() - start)

    return TestClient(measured)


def _verify(client: TestClient, expected: int) -> None:
    """Reject a faster result caused by lost frames or a failed policy."""
    deadline = time.monotonic() + 5
    while True:
        result = client.get("/evaluations/online", headers={"x-user": "reviewer"})
        result.raise_for_status()
        counts = {
            key: int(result.headers[f"x-harnest-online-{key}"])
            for key in ("offered", "skipped", "dropped", "failed")
        }
        if counts == dict(offered=expected, skipped=expected, dropped=0, failed=0):
            return
        if counts["dropped"] or counts["failed"] or time.monotonic() >= deadline:
            raise RuntimeError(f"Expected {expected} forwarded responses, got {counts}")
        time.sleep(0.02)


def _trial(enabled: bool, requests: int) -> dict[str, float]:
    """Exclude startup, warmup, counter reads and shutdown from each timed trial."""
    cpu: list[int] = []
    elapsed = []
    with TemporaryDirectory() as tmp, _client(Path(tmp), enabled, cpu) as client:
        # Allow the worker to import the lifecycle module before applying load.
        time.sleep(0.45)
        for _ in range(_WARMUP):
            client.post("/responses", json={"input": "short input"}).raise_for_status()
        if enabled:
            _verify(client, _WARMUP)
        gc.collect()
        cpu.clear()
        # TestClient runs on this thread. Process CPU excludes the child by design.
        start_cpu = time.process_time_ns() - time.thread_time_ns()
        for _ in range(requests):
            start = time.perf_counter_ns()
            result = client.post("/responses", json={"input": "short input"})
            elapsed.append(time.perf_counter_ns() - start)
            if result.json()["outputText"] != "hello":
                raise RuntimeError("Unexpected driver output")
        serving = time.process_time_ns() - time.thread_time_ns() - start_cpu
        if len(cpu) != requests:
            raise RuntimeError("Incomplete ASGI measurements")
        if enabled:
            _verify(client, _WARMUP + requests)
    return {
        "ASGI thread CPU p50": median(cpu) / 1000,
        "Serving process CPU mean": serving / requests / 1000,
        "Client latency p50": median(elapsed) / 1000,
        "Client latency p99": sorted(elapsed)[ceil(requests * 0.99) - 1] / 1000,
    }


def _timed(method: Callable[..., Any], samples: list[int]) -> Callable[..., Any]:
    """Measure a synchronous stage on whichever thread owns it."""
    def measure(*args: Any, **kwargs: Any) -> Any:
        """Record inclusive thread time without counting waits on other threads."""
        start = time.thread_time_ns()
        result = method(*args, **kwargs)
        samples.append(time.thread_time_ns() - start)
        return result

    return measure


def _profile(requests: int) -> None:
    """Keep instrumentation out of the disabled versus enabled comparison."""
    stages = {OnlineRuntime: ("begin", "observe", "finish"), ProcessDispatcher: ("offer", "_write")}
    timings: dict[str, list[int]] = {}
    with ExitStack() as stack:
        for owner, names in stages.items():
            for name in names:
                timings[name] = []
                measured = _timed(getattr(owner, name), timings[name])
                stack.enter_context(patch.object(owner, name, measured))
        _trial(True, requests)
    print("Instrumented CPU p50 in µs (finish includes offer, _write runs on sender)")
    for name, values in timings.items():
        print(f"{name:26} {median(values[_WARMUP:]) / 1000:8.2f}")


def main() -> None:
    """Alternate trial order to reduce bias from changes in machine load."""
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--pairs", type=int, default=6)
    parser.add_argument("--requests", type=int, default=1000)
    parser.add_argument("--profile", action="store_true")
    args = parser.parse_args()
    if args.requests < 1 or args.pairs < 1:
        parser.error("requests and pairs must be positive")
    samples: dict[bool, list[dict[str, float]]] = {False: [], True: []}
    for index in range(args.pairs):
        for enabled in ((False, True) if index % 2 == 0 else (True, False)):
            samples[enabled].append(_trial(enabled, args.requests))
    print(f"Verified {args.pairs * (args.requests + _WARMUP)} forwarded including warmup")
    print(f"{'Medians of trials (µs)':26} {'Off':>9} {'100%':>9} {'Delta':>9} {'Change':>9}")
    for key in samples[False][0]:
        off, on = (median(trial[key] for trial in series) for series in samples.values())
        print(f"{key:26} {off:9.2f} {on:9.2f} {on-off:+9.2f} {on/off-1:+9.1%}")
    if args.profile:
        _profile(args.requests)


if __name__ == "__main__":
    main()

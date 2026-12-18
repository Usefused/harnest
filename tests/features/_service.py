"""Run a compiled agent as a real server process, and talk to it only over HTTP."""

from __future__ import annotations

from collections.abc import Callable, Iterator
import contextlib
import itertools
import json
import os
from pathlib import Path
import signal
import socket
import subprocess
import sys
import threading
import time
from typing import Any

import httpx

from _world import World

_LAUNCHER = Path(__file__).resolve().parent / "_launcher.py"
_SOURCE = Path(__file__).resolve().parents[2] / "src"


# Below the range that systems give to outgoing connections, so nothing else takes a port
# between choosing it and serving on it. Never reused, so no scenario meets another's server.
_PORTS = itertools.count(20_000 + os.getpid() % 10_000)
_PORTS_LOCK = threading.Lock()


def _free_port() -> int:
    """Choose a port that no other scenario in this run has used."""
    with _PORTS_LOCK:
        for port in _PORTS:
            with socket.socket() as probe, contextlib.suppress(OSError):
                probe.bind(("127.0.0.1", port))
                return port
    raise AssertionError("no free port")


class Launcher:
    """Start servers of one framework from a process that has its imports ready."""

    def __init__(self, framework: str) -> None:
        paths = filter(None, (str(_SOURCE), os.environ.get("PYTHONPATH")))
        self._environment = {
            **os.environ, "PYTHONPATH": os.pathsep.join(paths),
            # macOS stops forked children of a process that has used its frameworks.
            "OBJC_DISABLE_INITIALIZE_FORK_SAFETY": "YES",
        }
        self._lock = threading.Lock()
        self._parent: subprocess.Popen[str] | None = None
        if hasattr(os, "fork"):
            self._parent = subprocess.Popen(
                [sys.executable, str(_LAUNCHER), framework], env=self._environment, text=True,
                stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
            )
            if self._answer() != "ready":
                raise AssertionError("the launcher could not import the server")

    def start(self, order: dict[str, Any]) -> int:
        """Start one server and return its process ID."""
        if self._parent is None:
            return subprocess.Popen(
                [sys.executable, str(_LAUNCHER), "--once", json.dumps(order)], env=self._environment,
                stdin=subprocess.DEVNULL,
            ).pid
        assert self._parent.stdin is not None
        with self._lock:
            self._parent.stdin.write(json.dumps(order) + "\n")
            self._parent.stdin.flush()
            return int(self._answer())

    def _answer(self) -> str:
        assert self._parent is not None and self._parent.stdout is not None
        # Importing an agent library may print a notice before the launcher answers.
        for line in self._parent.stdout:
            if line.strip() == "ready" or line.strip().isdigit():
                return line.strip()
        raise AssertionError("the launcher stopped")

    def close(self) -> None:
        if self._parent is not None:
            self._parent.kill()
            self._parent.communicate()


class Stream:
    """The events of one response, over a connection that may break."""

    def __init__(self, answer: httpx.Response) -> None:
        self._answer = answer
        self._lines = answer.iter_lines()
        self.events: list[dict[str, Any]] = []

    def __iter__(self) -> Iterator[dict[str, Any]]:
        """Read events until the server ends the stream."""
        for line in self._lines:
            if line.startswith("data: "):
                self.events.append(json.loads(line.removeprefix("data: ")))
                yield self.events[-1]

    def response(self) -> dict[str, Any]:
        """Read the first event, which names the response."""
        first = self.events[0] if self.events else next(iter(self))
        return {"id": first["responseId"], "sessionId": first["sessionId"]}

    def read(self) -> list[dict[str, Any]]:
        """Read the rest and return every event of this connection."""
        for _event in self:
            pass
        return self.events

    def disconnect(self) -> None:
        self._answer.close()


class Service:
    """One deployment: an artifact, its database, and at most one running process."""

    def __init__(
        self, launcher: Launcher, artifact: Path, world: World, environment: dict[str, str], log: Path
    ) -> None:
        self.log, self._launcher, self._artifact = log, launcher, artifact
        self._environment = {**environment, **model_environment(world), "SHOP_URL": world.url}
        self._process = 0
        self._streams: list[Stream] = []
        self.client = httpx.Client(timeout=30)

    def replica(self, log: Path) -> Service:
        """Describe a second server of the same deployment."""
        other = Service.__new__(Service)
        other.log, other._launcher, other._artifact = log, self._launcher, self._artifact
        other._environment, other._process, other._streams = self._environment, 0, []
        other.client = httpx.Client(timeout=30)
        return other

    def start(self, *, clock_ahead: float = 0) -> None:
        """Start the server and wait until it accepts requests."""
        port = _free_port()
        self._process = self._launcher.start({
            "artifact": str(self._artifact), "port": port, "environment": self._environment,
            "log": str(self.log), "clock_ahead": clock_ahead,
        })
        self.client.base_url = f"http://127.0.0.1:{port}"
        eventually(self._ready, "the server did not start", timeout=60, pause=0.02)

    def _ready(self) -> bool:
        if not self._alive():
            raise AssertionError("the server stopped while starting:\n" + self.tail())
        try:
            return self.client.get("/healthz").status_code == 200
        except httpx.TransportError:
            return False

    def crash(self) -> None:
        """Kill the process at once. Nothing in it gets a chance to clean up."""
        self._end(signal.SIGKILL)

    def stop(self) -> None:
        """Stop the way a deployment does, with a chance to shut down."""
        self._end(signal.SIGTERM)

    def _alive(self) -> bool:
        try:
            os.kill(self._process, 0)
        except ProcessLookupError:
            return False
        return True

    def _end(self, kind: int) -> None:
        if self._process:
            with contextlib.suppress(ProcessLookupError):
                os.kill(self._process, kind)
            eventually(lambda: not self._alive(), "the server did not stop", timeout=30, pause=0.01)
            self._process = 0

    def close(self) -> None:
        self.crash()
        for stream in self._streams:
            stream.disconnect()
        self.client.close()

    def tail(self, lines: int = 40) -> str:
        """Return the end of the server's log without its audit records, to explain a failure."""
        text = self.log.read_text(errors="replace") if self.log.exists() else ""
        return "\n".join([line for line in text.splitlines() if '"committed"' not in line][-lines:])

    # What an app does.

    def ask(self, text: str, session: str | None = None) -> dict[str, Any]:
        """Send one message and return the response."""
        body = {"input": text, **({"sessionId": session} if session else {})}
        return _json(self.client.post("/responses", json=body))

    def stream(self, text: str, session: str | None = None) -> Stream:
        """Send one message and read its events as they arrive."""
        body = {"input": text, "stream": True, **({"sessionId": session} if session else {})}
        return self._open("POST", "/responses", json=body)

    def reconnect(self, response: dict[str, Any], after: int | None = None) -> Stream:
        """Continue a response's stream after the last event the app saw."""
        query = {"sessionId": response["sessionId"], **({} if after is None else {"after": after})}
        return self._open("GET", f"/responses/{response['id']}/events", params=query)

    def _open(self, method: str, path: str, **options: Any) -> Stream:
        answer = self.client.send(self.client.build_request(method, path, **options), stream=True)
        if answer.status_code != 200:
            answer.read()
            raise AssertionError(f"{method} {path} returned {answer.status_code}: {answer.text}")
        self._streams.append(Stream(answer))
        return self._streams[-1]

    def poll(self, response: dict[str, Any]) -> httpx.Response:
        """Ask for a response once."""
        return self.client.get(f"/responses/{response['id']}", params={"sessionId": response["sessionId"]})

    def result(self, response: dict[str, Any], timeout: float = 20) -> dict[str, Any]:
        """Poll a response until it stops working, as the docs tell an app to do."""
        last: dict[str, Any] = {}

        def settled() -> bool:
            last.clear()
            last.update(_json(self.poll(response)))
            return last["status"] != "in_progress"

        eventually(settled, lambda: f"the response never finished: {last}", timeout)
        return last

    def decide(self, response: dict[str, Any], decision: str) -> httpx.Response:
        """Answer the approval that a response asks for."""
        return self.client.post(
            f"/approvals/{response['requiredAction']['id']}", json={"decision": decision}
        )

    def begin_decision(self, response: dict[str, Any], decision: str) -> threading.Thread:
        """Answer an approval without waiting, because the server is about to crash."""

        def send() -> None:
            try:
                self.decide(response, decision)
            except httpx.TransportError:
                pass

        thread = threading.Thread(target=send, daemon=True)
        thread.start()
        return thread

    def cancel(self, response: dict[str, Any]) -> httpx.Response:
        """Stop a response."""
        return self.client.post(
            f"/responses/{response['id']}/cancel", params={"sessionId": response["sessionId"]}
        )

    def signal(self, response: dict[str, Any], name: str, payload: Any) -> httpx.Response:
        """Send a signal to a waiting response."""
        return self.client.post(
            f"/responses/{response['id']}/signals/{name}",
            params={"sessionId": response["sessionId"]}, json={"payload": payload},
        )


def model_environment(world: World) -> dict[str, str]:
    """Point an ordinary agent at the test's model."""
    return {"OPENAI_BASE_URL": f"{world.url}/v1", "OPENAI_MODEL": "test-model", "OPENAI_API_KEY": "test"}


def eventually(
    check: Callable[[], bool], message: str | Callable[[], str], timeout: float = 20, pause: float = 0.05
) -> None:
    """Wait for something that happens in another process."""
    deadline = time.monotonic() + timeout
    while not check():
        if time.monotonic() > deadline:
            raise AssertionError(message if isinstance(message, str) else message())
        time.sleep(pause)


def _json(response: httpx.Response) -> dict[str, Any]:
    if response.status_code != 200:
        raise AssertionError(f"{response.request.method} {response.url} returned {response.status_code}: {response.text}")
    return response.json()

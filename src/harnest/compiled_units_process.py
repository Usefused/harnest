"""Run compiled unit binaries over the JSON protocol in exec or serve mode."""

from __future__ import annotations

import asyncio
import atexit
import json
import os
import signal
import subprocess
import sys
import time
import uuid
import weakref
from collections.abc import Iterable, Mapping, Sequence
from pathlib import Path
from typing import Any

from .compiled_units_errors import CompiledUnitError, CompiledUnitTimeout
from .compiled_units_exchange import HostHandler, converse
from .logging import get_logger


PROTOCOL_VERSION = 1
MAX_RESPONSE_BYTES = 4 * 1024 * 1024
MAX_LOG_BYTES = 1024 * 1024
_OUTCOMES = ("done", "suspend", "failed", "describe", "call")
# Only what a compiled program needs to start; Harnest credentials never pass.
_PASSTHROUGH_ENVIRONMENT = (
    "PATH", "HOME", "TMPDIR", "TEMP", "TMP", "SYSTEMROOT", "LANG", "LC_ALL", "TZ",
)
_LOGGER = get_logger("compiled_units")
_SERVE_PROCESSES: "weakref.WeakSet[_ServeProcess]" = weakref.WeakSet()


def unit_environment(
    mode: str, extra: Mapping[str, str], secrets: Iterable[str] = ()
) -> dict[str, str]:
    """Build the environment a unit process starts with.

    Units see what the agent's Python code would: config.yaml's
    spec.environment and the resolved spec.secrets, plus basic system variables.
    """

    environment = {
        name: os.environ[name] for name in _PASSTHROUGH_ENVIRONMENT if name in os.environ
    }
    environment.update(extra)
    environment.update({name: os.environ[name] for name in secrets if name in os.environ})
    environment["HARNEST_UNIT_MODE"] = mode
    return environment


def make_request(op: str, unit: str | None = None, **fields: Any) -> dict[str, Any]:
    """Return one protocol request with a fresh correlation id."""

    request: dict[str, Any] = {"v": PROTOCOL_VERSION, "id": uuid.uuid4().hex, "op": op}
    if unit is not None:
        request["unit"] = unit
    request.update({key: value for key, value in fields.items() if value is not None})
    return request


def decode_response(raw: bytes, request_id: str | None) -> dict[str, Any]:
    """Validate one message line: a final response or a call back into Harnest."""

    if len(raw) > MAX_RESPONSE_BYTES:
        raise CompiledUnitError("compiled unit response exceeds 4 MiB")
    try:
        response = json.loads(raw)
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise CompiledUnitError(f"compiled unit wrote invalid JSON: {exc}") from exc
    if not isinstance(response, dict) or response.get("v") != PROTOCOL_VERSION:
        raise CompiledUnitError("compiled unit response is not protocol version 1")
    if request_id is not None and response.get("id") != request_id:
        raise CompiledUnitError("compiled unit answered a different request")
    _check_kind(response)
    return response


def _check_kind(message: Mapping[str, Any]) -> None:
    """Require exactly one outcome, or a well-formed call back into Harnest."""

    if sum(key in message for key in _OUTCOMES) != 1:
        raise CompiledUnitError(
            "compiled unit response must contain exactly one of done, suspend, failed, describe"
        )
    if "call" in message and not isinstance(message["call"], dict):
        raise CompiledUnitError("compiled unit call must be an object")


def describe_sync(
    command: Sequence[str], environment: Mapping[str, str], root: Path
) -> dict[str, Any]:
    """Ask a freshly built unit program for its units during compilation."""

    request = make_request("describe")
    try:
        completed = subprocess.run(
            list(command), input=json.dumps(request).encode(), capture_output=True,
            env=dict(environment), cwd=root, timeout=30, check=False,
        )
    except subprocess.TimeoutExpired as exc:
        raise CompiledUnitError("compiled unit did not answer describe within 30s") from exc
    if not completed.stdout.strip():
        detail = completed.stderr.decode(errors="replace")[-2000:]
        raise CompiledUnitError(f"compiled unit exited without describing itself:\n{detail}")
    return decode_response(completed.stdout.strip(), request["id"])


class UnitRunner:
    """Call one language's unit program in the configured process mode.

    ``command`` is the argument list that starts the program, such as the Go
    binary alone or ``node`` plus the bundled module.
    """

    def __init__(
        self,
        command: Sequence[str],
        *,
        mode: str,
        max_concurrency: int,
        environment: Mapping[str, str],
        root: Path | None = None,
    ) -> None:
        if mode not in {"exec", "serve"}:
            raise ValueError("compiled unit mode must be exec or serve")
        self.command = tuple(command)
        self.mode = mode
        self._environment = dict(environment)
        # Units run from the agent root, like Python tools, so relative paths match.
        self._root = root or Path(self.command[0]).parent
        self._serve = (
            _ServeProcess(self.command, self._environment, max_concurrency, self._root)
            if mode == "serve" else None
        )

    def close(self) -> None:
        """Stop a serve-mode process; exec mode holds nothing between calls."""

        if self._serve is not None:
            self._serve.terminate()

    async def call(
        self, request: dict[str, Any], timeout: float, host: HostHandler | None = None
    ) -> dict[str, Any]:
        """Send one request, answer its calls back into Harnest, and return the outcome."""

        if self._serve is not None:
            return await self._serve.call(request, timeout, host)
        return await _exec_call(self.command, self._environment, self._root, request, timeout, host)


async def _exec_call(
    command: Sequence[str],
    environment: Mapping[str, str],
    root: Path,
    request: dict[str, Any],
    timeout: float,
    host: HostHandler | None,
) -> dict[str, Any]:
    """Start one process for the call and keep stdin open until it answers."""

    process = await asyncio.create_subprocess_exec(
        *command, stdin=asyncio.subprocess.PIPE, stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.PIPE, env=dict(environment), cwd=str(root),
        limit=MAX_RESPONSE_BYTES + 1024, **_isolation_options(),
    )
    assert process.stdin is not None and process.stdout is not None and process.stderr is not None
    logs = asyncio.create_task(_read_capped(process.stderr, MAX_LOG_BYTES))
    stdout, unit = process.stdout, request.get("unit")

    async def receive() -> dict[str, Any]:
        while True:
            line = await _readline(stdout)
            if not line:
                code = await process.wait()
                raise CompiledUnitError(f"compiled unit {unit!r} exited with code {code} before answering")
            if line.strip():
                return decode_response(line.strip(), request["id"])

    try:
        await _write_line(process, request)
        response = await converse(request, receive, lambda message: _write_line(process, message), host, timeout)
    except BaseException:
        _kill(process)
        raise
    finally:
        await _finish_exec(process, logs, unit)
    return response


async def _write_line(process: asyncio.subprocess.Process, message: Mapping[str, Any]) -> None:
    """Write one protocol line to a unit process."""

    assert process.stdin is not None
    try:
        process.stdin.write(json.dumps(message).encode() + b"\n")
        await process.stdin.drain()
    except (BrokenPipeError, ConnectionResetError) as exc:
        raise CompiledUnitError("compiled unit process stopped") from exc


async def _finish_exec(process: asyncio.subprocess.Process, logs: asyncio.Task[bytes], unit: Any) -> None:
    """Close stdin so the unit exits, then collect its logs."""

    assert process.stdin is not None
    if not process.stdin.is_closing():
        process.stdin.close()
    await process.wait()
    _log_output(unit, await logs)


async def _read_capped(stream: asyncio.StreamReader, cap: int) -> bytes:
    """Keep at most ``cap`` bytes but drain the rest so the child never blocks."""

    kept = bytearray()
    while chunk := await stream.read(64 * 1024):
        if len(kept) < cap:
            kept.extend(chunk[: cap - len(kept)])
    return bytes(kept)


def _isolation_options() -> dict[str, Any]:
    """Start POSIX children in their own session so a timeout kills the tree."""

    return {} if sys.platform == "win32" else {"start_new_session": True}


def _kill(process: asyncio.subprocess.Process | subprocess.Popen[bytes]) -> None:
    """Kill the whole process group where supported, otherwise the process."""

    if process.returncode is not None:
        return
    try:
        if sys.platform == "win32":
            process.kill()
        else:
            os.killpg(process.pid, signal.SIGKILL)
    except ProcessLookupError:
        pass


def _log_output(unit: Any, stderr: bytes) -> None:
    """Forward a unit's stderr to Harnest logging, truncated per call."""

    text = stderr.decode(errors="replace").strip()
    if not text:
        return
    if len(stderr) >= MAX_LOG_BYTES:
        text += "\n[truncated]"
    _LOGGER.info("compiled unit %s: %s", unit or "program", text)


class _ServeProcess:
    """One long-lived unit process shared by concurrent calls."""

    def __init__(
        self, command: Sequence[str], environment: Mapping[str, str], max_concurrency: int, root: Path
    ) -> None:
        self._command = tuple(command)
        self._root = root
        self._environment = dict(environment)
        self._limit = max_concurrency
        self._process: asyncio.subprocess.Process | None = None
        self._loop: asyncio.AbstractEventLoop | None = None
        self._slots: asyncio.Semaphore | None = None
        self._start_lock: asyncio.Lock | None = None
        self._lock_loop: asyncio.AbstractEventLoop | None = None
        # Each in-flight call reads its own messages: calls back, then the outcome.
        self._pending: dict[str, asyncio.Queue[dict[str, Any] | BaseException]] = {}
        self._started_at = 0.0
        self._quick_exits = 0
        _SERVE_PROCESSES.add(self)

    async def call(
        self, request: dict[str, Any], timeout: float, host: HostHandler | None = None
    ) -> dict[str, Any]:
        """Send one line and converse until the response with the same id."""

        await self._ensure_started()
        assert self._slots is not None
        slot = _Slot(self._slots)
        await slot.acquire()
        try:
            return await self._send(request, timeout, host, slot)
        finally:
            slot.release()

    async def _send(
        self, request: dict[str, Any], timeout: float, host: HostHandler | None, slot: "_Slot"
    ) -> dict[str, Any]:
        """Register the inbox before writing so a fast answer is never lost."""

        process = self._process
        assert process is not None
        inbox: asyncio.Queue[dict[str, Any] | BaseException] = asyncio.Queue()
        self._pending[request["id"]] = inbox

        async def receive() -> dict[str, Any]:
            item = await inbox.get()
            if isinstance(item, BaseException):
                raise item
            return item

        try:
            await _write_line(process, request)
            # A slow call cannot be killed without stopping its neighbours, so
            # on timeout serve mode abandons the reply and keeps the process.
            return await converse(
                request, receive, lambda message: _write_line(process, message), host, timeout, slot
            )
        finally:
            self._pending.pop(request["id"], None)

    async def _ensure_started(self) -> None:
        """Start once even when the first calls arrive together."""

        loop = asyncio.get_running_loop()
        if self._start_lock is None or self._lock_loop is not loop:
            # Created synchronously, so concurrent first calls share one lock.
            self._start_lock, self._lock_loop = asyncio.Lock(), loop
        async with self._start_lock:
            await self._start_if_needed(loop)

    async def _start_if_needed(self, loop: asyncio.AbstractEventLoop) -> None:
        """Start lazily, and restart after an exit or on a new event loop."""

        alive = self._process is not None and self._process.returncode is None
        if alive and self._loop is loop:
            return
        if self._process is not None:
            self._note_exit()
            _kill(self._process)
        self._loop, self._slots = loop, asyncio.Semaphore(self._limit)
        self._process = await asyncio.create_subprocess_exec(
            *self._command, stdin=asyncio.subprocess.PIPE,
            stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.PIPE,
            env=self._environment, cwd=str(self._root),
            limit=MAX_RESPONSE_BYTES + 1024, **_isolation_options(),
        )
        self._started_at = time.monotonic()
        loop.create_task(self._read_responses(self._process))
        loop.create_task(self._read_logs(self._process))

    def _note_exit(self) -> None:
        """Refuse to restart a process that keeps exiting straight away."""

        quick = time.monotonic() - self._started_at < 1.0
        self._quick_exits = self._quick_exits + 1 if quick else 0
        if self._quick_exits >= 3:
            raise CompiledUnitError(
                "compiled unit process keeps exiting immediately; check its logs"
            )

    async def _read_responses(self, process: asyncio.subprocess.Process) -> None:
        """Resolve waiting calls by id until the process closes stdout."""

        assert process.stdout is not None
        try:
            while line := await _readline(process.stdout):
                self._resolve(line)
            await process.wait()
        except asyncio.CancelledError:
            # A short-lived event loop must reap its own subprocess and pipes.
            # Waiting until interpreter shutdown leaves the transport orphaned.
            if process.returncode is None:
                _kill(process)
            await process.wait()
            raise
        for inbox in list(self._pending.values()):
            inbox.put_nowait(CompiledUnitError(f"compiled unit process exited with code {process.returncode}"))

    def _resolve(self, line: bytes) -> None:
        """Deliver one message to its call; messages for abandoned calls are dropped."""

        try:
            message = decode_response(line.strip(), None)
        except CompiledUnitError as exc:
            _LOGGER.warning("ignored compiled unit output: %s", exc)
            return
        inbox = self._pending.get(str(message.get("id")))
        if inbox is not None:
            inbox.put_nowait(message)

    async def _read_logs(self, process: asyncio.subprocess.Process) -> None:
        """Forward stderr lines as they arrive."""

        assert process.stderr is not None
        while line := await _readline(process.stderr):
            _log_output("serve", line[:MAX_LOG_BYTES])

    def terminate(self) -> None:
        """Stop the process at interpreter exit."""

        if self._process is not None:
            _kill(self._process)


class _Slot:
    """One serve-mode concurrency slot, lent out while its call waits on Harnest."""

    def __init__(self, semaphore: asyncio.Semaphore) -> None:
        self._semaphore = semaphore
        self._held = False

    async def acquire(self) -> None:
        if not self._held:
            await self._semaphore.acquire()
            self._held = True

    def release(self) -> None:
        if self._held:
            self._semaphore.release()
            self._held = False


async def _readline(stream: asyncio.StreamReader) -> bytes:
    """Read one line, treating an over-long line as the end of the stream."""

    try:
        return await stream.readline()
    except (asyncio.LimitOverrunError, ValueError):
        _LOGGER.warning("compiled unit wrote a line longer than 4 MiB; stopping reads")
        return b""


@atexit.register
def _stop_serve_processes() -> None:
    """Never leave serve-mode children running after Harnest exits."""

    for process in list(_SERVE_PROCESSES):
        process.terminate()


__all__ = [
    "CompiledUnitError",
    "CompiledUnitTimeout",
    "MAX_RESPONSE_BYTES",
    "PROTOCOL_VERSION",
    "UnitRunner",
    "decode_response",
    "describe_sync",
    "make_request",
    "unit_environment",
]

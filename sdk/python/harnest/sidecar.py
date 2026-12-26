"""Stdlib-only bidirectional SidecarProtocol v1 NDJSON client for `harnest sidecar`."""

from __future__ import annotations

import asyncio
import atexit
import json
import os
import shutil
import sys
import threading
import weakref
from pathlib import Path
from typing import Any, Awaitable, Callable

PROTOCOL_VERSION = 1

EventCallback = Callable[[dict[str, Any]], Any]
ReverseCallHandler = Callable[[dict[str, Any]], Awaitable[dict[str, Any]]]

_ACTIVE_CLIENTS: weakref.WeakSet[SidecarClient] = weakref.WeakSet()


class SidecarError(RuntimeError):
    """Raised when the Go sidecar returns a structured RPC error or terminates unexpectedly."""

    def __init__(self, code: str, message: str) -> None:
        super().__init__(f"{code}: {message}")
        self.code = code
        self.message = message


def resolve_sidecar_binary(explicit: str | None = None) -> str:
    """Resolve the `harnest` sidecar executable across explicit arg, env, install stamp, bundle, and PATH."""
    # Honor an explicit caller-supplied binary path first.
    if explicit and str(explicit).strip():
        return str(explicit).strip()
    env_bin = os.environ.get("HARNEST_BINARY", "").strip()
    # Allow enterprise environments to choose the executable via HARNEST_BINARY.
    if env_bin:
        return env_bin
    stamped = _load_stamped_binary()
    # Prefer the executable stamped by offline `harnest sdk install python` when present on disk.
    if stamped and os.path.isfile(stamped) and os.access(stamped, os.X_OK):
        return stamped
    exe_name = "harnest.exe" if os.name == "nt" else "harnest"
    bundled = Path(__file__).resolve().parent / "bin" / exe_name
    # Use a wheel-bundled binary when installed from a platform distribution.
    if bundled.is_file() and os.access(bundled, os.X_OK):
        return str(bundled)
    found = shutil.which("harnest")
    if found:
        return found
    raise FileNotFoundError(
        "Could not locate `harnest` sidecar binary. Run `harnest sdk install python`, set HARNEST_BINARY, or add `harnest` to PATH."
    )


def _load_stamped_binary() -> str:
    """Read DEFAULT_BINARY stamped by offline `harnest sdk install python` when present."""
    try:
        from ._sidecar_binary import DEFAULT_BINARY  # type: ignore[import-not-found]
    except Exception:
        return ""
    return str(DEFAULT_BINARY or "").strip()


def resolve_company_cli(pack: str | os.PathLike[str]) -> str:
    """Find a company CLI by its command name or path."""
    name = os.fspath(pack).strip()
    if not name:
        raise ValueError("pack needs the name or path of your company CLI, such as pack=\"acme\"")
    path = Path(name).expanduser()
    if path.is_file():
        return str(path.resolve())
    found = shutil.which(name)
    if found:
        return found
    raise FileNotFoundError(f"Could not find the company CLI {name!r}. Install it on PATH, or pass its path as pack=.")


_background: tuple[int, asyncio.AbstractEventLoop] | None = None
_background_lock = threading.Lock()


def background_loop() -> asyncio.AbstractEventLoop:
    """Return an event loop on its own thread, so that code of any thread or loop can use the same sidecar."""
    global _background
    with _background_lock:
        # A forked server process inherits this variable, but not the thread behind it.
        if _background is None or _background[0] != os.getpid():
            loop = asyncio.new_event_loop()
            threading.Thread(target=loop.run_forever, name="harnest-sidecar", daemon=True).start()
            _background = (os.getpid(), loop)
        return _background[1]


def _cleanup_all_clients() -> None:
    """Best-effort interpreter-exit termination so sync callers never leak orphan sidecar processes."""
    for client in list(_ACTIVE_CLIENTS):
        client._kill_process_sync()


atexit.register(_cleanup_all_clients)


class SidecarClient:
    """Lazy, event-loop-aware multiplexer speaking SidecarProtocol v1 over isolated stdio pipes."""

    def __init__(
        self,
        *,
        binary: str | None = None,
        cwd: str | os.PathLike[str] | None = None,
        env: dict[str, str] | None = None,
        on_call: ReverseCallHandler | None = None,
    ) -> None:
        self._explicit_binary = binary
        self._cwd = os.fspath(cwd) if cwd is not None else None
        self._env = dict(env) if env is not None else None
        self._on_call = on_call

        self._loop: asyncio.AbstractEventLoop | None = None
        self._proc: asyncio.subprocess.Process | None = None
        self._reader_task: asyncio.Task[None] | None = None
        self._stderr_task: asyncio.Task[None] | None = None
        self._write_lock: asyncio.Lock | None = None
        self._start_lock: asyncio.Lock | None = None
        self._pending: dict[str, asyncio.Future[Any]] = {}
        self._event_handlers: dict[str, EventCallback] = {}
        self._reverse_tasks: set[asyncio.Task[None]] = set()
        self._seq = 0
        self._stderr_tail: list[str] = []
        _ACTIVE_CLIENTS.add(self)

    def set_call_handler(self, handler: ReverseCallHandler) -> None:
        """Register or replace the async handler servicing reverse unit.invoke calls."""
        self._on_call = handler

    async def __aenter__(self) -> SidecarClient:
        await self.start()
        return self

    async def __aexit__(self, _exc_type: Any, _exc: Any, _tb: Any) -> None:
        await self.close()

    async def start(self) -> None:
        """Spawn the Go sidecar subprocess lazily on the active asyncio event loop."""
        loop = asyncio.get_running_loop()
        # Reset stale state only when no loop was bound yet or the prior event loop has closed.
        if self._loop is None or self._loop.is_closed():
            self._kill_process_sync()
            self._reset_loop_state(loop)
        elif self._loop is not loop:
            # Never terminate an active sidecar owned by another running event loop (e.g., worker threads).
            raise SidecarError("cross_loop_call", "SidecarClient is bound to another active event loop")
        assert self._start_lock is not None
        async with self._start_lock:
            if self._proc is not None and self._proc.returncode is None:
                return
            await self._spawn_process()

    def _reset_loop_state(self, loop: asyncio.AbstractEventLoop) -> None:
        """Bind fresh asyncio locks and correlation tables to loop."""
        self._loop = loop
        self._proc = None
        self._reader_task = None
        self._stderr_task = None
        self._write_lock = asyncio.Lock()
        self._start_lock = asyncio.Lock()
        self._pending = {}
        self._event_handlers = {}
        self._reverse_tasks = set()
        self._stderr_tail = []

    async def _spawn_process(self) -> None:
        """Launch `<binary> sidecar` with isolated pipes so user stdout never corrupts framing."""
        bin_path = resolve_sidecar_binary(self._explicit_binary)
        args = ["sidecar"]
        if self._cwd:
            args.extend(["--cwd", self._cwd])
        proc_env = dict(os.environ)
        # Merge caller env overrides onto the inherited process environment when specified.
        if self._env is not None:
            proc_env.update(self._env)
        # Default HARNEST_PYTHON to this interpreter so the pack's Python code finds the packages of this environment.
        if not str(proc_env.get("HARNEST_PYTHON") or "").strip() and sys.executable:
            proc_env["HARNEST_PYTHON"] = sys.executable
        self._proc = await asyncio.create_subprocess_exec(
            bin_path,
            *args,
            stdin=asyncio.subprocess.PIPE,
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.PIPE,
            cwd=self._cwd,
            env=proc_env,
            limit=16 * 1024 * 1024,
        )
        self._reader_task = asyncio.create_task(self._read_loop())
        self._stderr_task = asyncio.create_task(self._drain_stderr())

    async def request(
        self,
        op: str,
        params: dict[str, Any] | None = None,
        *,
        on_event: EventCallback | None = None,
    ) -> Any:
        """Send one SidecarProtocol request and await its terminal result, delivering live stream events."""
        await self.start()
        self._seq += 1
        req_id = f"req_{self._seq}"
        fut: asyncio.Future[Any] = asyncio.get_running_loop().create_future()
        self._pending[req_id] = fut
        if on_event is not None:
            self._event_handlers[req_id] = on_event
        try:
            await self._write_envelope({"v": PROTOCOL_VERSION, "id": req_id, "op": op, "params": params or {}})
            return await fut
        finally:
            self._pending.pop(req_id, None)
            self._event_handlers.pop(req_id, None)

    async def hello(self) -> dict[str, Any]:
        """Handshake with the sidecar. A company CLI also describes its pack."""
        out = await self.request("sidecar.hello")
        return out if isinstance(out, dict) else {}

    async def close(self) -> None:
        """Gracefully shut down the sidecar subprocess and drain background reader tasks."""
        proc = self._proc
        if proc is None:
            return
        if proc.returncode is None and self._loop is asyncio.get_running_loop():
            try:
                await asyncio.wait_for(self._write_envelope({"v": PROTOCOL_VERSION, "id": "shutdown", "op": "sidecar.shutdown"}), timeout=1.0)
            except Exception:
                pass
            if proc.stdin is not None:
                try:
                    proc.stdin.close()
                except Exception:
                    pass
            try:
                await asyncio.wait_for(proc.wait(), timeout=2.0)
            except Exception:
                self._kill_process_sync()
        else:
            self._kill_process_sync()
        for task in (self._reader_task, self._stderr_task, *list(self._reverse_tasks)):
            if task is not None and not task.done():
                task.cancel()
        self._proc = None
        self._reader_task = None
        self._stderr_task = None
        self._fail_pending("sidecar client closed")

    def _kill_process_sync(self) -> None:
        """Force-terminate the underlying sidecar subprocess synchronously if still running."""
        proc = self._proc
        if proc is None or proc.returncode is not None:
            return
        try:
            proc.terminate()
        except Exception:
            pass

    async def _write_envelope(self, env: dict[str, Any]) -> None:
        """Serialize one JSONL envelope to sidecar stdin under lock so concurrent frames never interleave."""
        proc = self._proc
        if proc is None or proc.stdin is None or self._write_lock is None:
            raise SidecarError("sidecar_closed", "sidecar process is not running")
        line = (json.dumps(env, separators=(",", ":")) + "\n").encode("utf-8")
        async with self._write_lock:
            proc.stdin.write(line)
            await proc.stdin.drain()

    async def _drain_stderr(self) -> None:
        """Capture recent sidecar stderr lines for actionable diagnostics on unexpected exit."""
        proc = self._proc
        if proc is None or proc.stderr is None:
            return
        try:
            while True:
                line = await proc.stderr.readline()
                if not line:
                    break
                text = line.decode("utf-8", errors="replace").rstrip()
                self._stderr_tail.append(text)
                if len(self._stderr_tail) > 20:
                    self._stderr_tail.pop(0)
        except asyncio.CancelledError:
            return

    async def _read_loop(self) -> None:
        """Demultiplex sidecar stdout frames into stream events, reverse calls, and request replies."""
        proc = self._proc
        if proc is None or proc.stdout is None:
            return
        try:
            while True:
                raw = await proc.stdout.readline()
                if not raw:
                    break
                text = raw.decode("utf-8", errors="replace").strip()
                if not text:
                    continue
                env = json.loads(text)
                await self._dispatch_inbound(env)
        except asyncio.CancelledError:
            return
        except Exception as exc:
            self._fail_pending(f"sidecar read failed: {exc}")
            return
        suffix = f" ({' | '.join(self._stderr_tail[-3:])})" if self._stderr_tail else ""
        self._fail_pending(f"sidecar exited unexpectedly{suffix}")

    async def _dispatch_inbound(self, env: dict[str, Any]) -> None:
        """Route one decoded envelope from the Go sidecar."""
        req_id = str(env.get("id") or "")
        # Deliver intermediate streaming events without resolving the request future.
        if env.get("event") is not None:
            cb = self._event_handlers.get(req_id)
            if cb is not None:
                res = cb(env["event"])
                if asyncio.iscoroutine(res):
                    await res
            return
        # Spawn reverse unit.invoke calls concurrently so the reader loop never stalls.
        if env.get("call") is not None:
            task = asyncio.create_task(self._handle_reverse_call(req_id, env["call"]))
            self._reverse_tasks.add(task)
            task.add_done_callback(self._reverse_tasks.discard)
            return
        fut = self._pending.get(req_id)
        if fut is None or fut.done():
            return
        if env.get("error") is not None:
            err = env["error"]
            fut.set_exception(SidecarError(str(err.get("code") or "sidecar_error"), str(err.get("message") or "")))
        else:
            fut.set_result(env.get("result"))

    async def _handle_reverse_call(self, call_id: str, call: dict[str, Any]) -> None:
        """Execute one outbound Go reverse call and transmit its ReverseReply envelope."""
        if self._on_call is None:
            reply: dict[str, Any] = {"ok": False, "error": {"message": "no host unit handler registered"}}
        else:
            try:
                reply = await self._on_call(call)
            except Exception as exc:
                reply = {"ok": False, "error": {"message": str(exc) or type(exc).__name__}}
        try:
            await self._write_envelope({"v": PROTOCOL_VERSION, "id": call_id, "reply": reply})
        except Exception:
            pass

    def _fail_pending(self, reason: str) -> None:
        """Fail all in-flight futures when the sidecar closes or terminates."""
        err = SidecarError("sidecar_closed", reason)
        for fut in list(self._pending.values()):
            if not fut.done():
                fut.set_exception(err)
        self._pending.clear()

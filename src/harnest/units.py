"""Public sidecar client and discovery helpers for compiled Harnest units."""

from __future__ import annotations

import asyncio
from collections.abc import Iterator, Mapping
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
from contextvars import ContextVar, copy_context
from pathlib import Path
import re
from typing import TYPE_CHECKING, Any

from .compiled_units_errors import CompiledUnitError

if TYPE_CHECKING:
    from .compiled_units import CompiledUnits
    from .compiled_units_bindings import UnitDescriptor, UnitInvoker


_LANGUAGE_NAME = re.compile(r"^[a-z][a-z0-9_-]{0,62}$")
# Build metadata files written alongside compiled unit binaries under .harnest/units/<lang>/.
_METADATA_FILES = frozenset({
    "build.json",
    "build.mod",
    "build.sum",
    "main.go",
    "main.mjs",
    "overlay.json",
})
_ACTIVE_UNITS: ContextVar[CompiledUnits | None] = ContextVar("harnest_active_units", default=None)


class UnitHookError(RuntimeError):
    """Raised when a private compiled unit hook is missing, invalid, or fails."""


@contextmanager
def _bind_active_units(units: CompiledUnits | None) -> Iterator[CompiledUnits | None]:
    """Bind loaded compiled units to the active execution context for hook dispatch."""

    token = _ACTIVE_UNITS.set(units)
    try:
        yield units
    finally:
        _ACTIVE_UNITS.reset(token)


def _active_units() -> CompiledUnits | None:
    """Return the compiled units currently bound to this execution context."""

    return _ACTIVE_UNITS.get()


def unit_binary(language: str, *, project_root: str | Path | None = None) -> Path:
    """Resolve the packaged or built binary for one compiled-unit language.

    Checks active/loaded ``CompiledUnits``, ``config.yaml``'s
    ``spec.units.<language>.artifact``, and ``<root>/.harnest/units/<language>/``
    in order without requiring callers to hardcode build paths.
    """

    validated = _validate_language(language)
    # Prefer an already-loaded unit binary when the runtime or compiler holds one.
    loaded = _loaded_binary(validated, project_root)
    if loaded is not None:
        return loaded
    root = _resolve_project_root(project_root)
    # Check config.yaml custom artifact locations before falling back to folder conventions.
    configured = _configured_binary(root, validated)
    if configured is not None:
        return configured
    # Check the conventional .harnest/units/<language>/ staging folder.
    packaged = _packaged_binary(root, validated)
    if packaged is not None:
        return packaged
    raise FileNotFoundError(
        f"no built or configured unit binary found for language {validated!r} under {root}"
    )


def registered_hooks(*, project_root: str | Path | None = None) -> tuple[str, ...]:
    """Return the sorted names of discovered private ``kind: hook`` units."""

    units = _resolve_units(project_root)
    # An agent without compiled units simply exposes no private hooks.
    if units is None:
        return ()
    return tuple(sorted(units.hooks))


def invoke_hook(
    name: str,
    inputs: Mapping[str, Any] | None = None,
    *,
    language: str | None = None,
    project_root: str | Path | None = None,
    timeout: float | None = None,
) -> Any:
    """Synchronously invoke a registered private ``kind: hook`` unit.

    Safe to call at module import, compile time, or synchronous startup. Reuses
    a live serve-mode runner when running on another thread, and otherwise runs
    a clean one-shot exec call without disturbing an unstarted serve runner.
    """

    payload = _prepare_inputs(inputs)
    limit = _validate_timeout(timeout)
    units = _resolve_units(project_root)
    descriptor, invoker = _resolve_hook(units, name, language)
    return _invoke_sync(invoker, descriptor, payload, limit)


async def ainvoke_hook(
    name: str,
    inputs: Mapping[str, Any] | None = None,
    *,
    language: str | None = None,
    project_root: str | Path | None = None,
    timeout: float | None = None,
) -> Any:
    """Asynchronously invoke a registered private ``kind: hook`` unit.

    Reuses the active ``CompiledUnits`` and its serve-mode ``UnitRunner`` when
    loaded, preserving invocation context, host-service callbacks, and deadlines.
    """

    payload = _prepare_inputs(inputs)
    limit = _validate_timeout(timeout)
    units = _resolve_units(project_root)
    descriptor, invoker = _resolve_hook(units, name, language)
    try:
        # Hooks are private host callbacks and never suspend for human tool approval.
        return await invoker.invoke(descriptor, payload, approvals=False, timeout=limit)
    except CompiledUnitError as exc:
        raise UnitHookError(str(exc)) from exc


def _validate_language(language: str) -> str:
    """Reject empty or path-like language identifiers before inspecting disk paths."""

    # Enforce the same canonical language pattern used by config.yaml validation.
    if not isinstance(language, str) or not _LANGUAGE_NAME.fullmatch(language):
        raise ValueError(f"invalid unit language {language!r}")
    return language


def _prepare_inputs(inputs: Mapping[str, Any] | None) -> dict[str, Any]:
    """Normalize optional hook inputs into a plain JSON-object mapping."""

    # Omitted inputs default to an empty JSON object matching protocol conventions.
    if inputs is None:
        return {}
    # Reject non-mapping payloads before sending malformed protocol requests.
    if not isinstance(inputs, Mapping):
        raise UnitHookError("hook inputs must be a mapping")
    return dict(inputs)


def _validate_timeout(timeout: float | None) -> float | None:
    """Validate an optional per-call timeout override."""

    # Reject non-positive timeouts early rather than letting the runner stall or fail opaquely.
    if timeout is not None and timeout <= 0:
        raise UnitHookError("hook timeout must be positive")
    return float(timeout) if timeout is not None else None


def _resolve_project_root(project_root: str | Path | None) -> Path:
    """Locate the agent directory from an explicit path, bound units, or working directory."""

    # Respect an explicit caller root, normalizing file paths (like __file__) to their parent.
    if project_root is not None:
        path = Path(project_root).resolve()
        return path.parent if path.is_file() else path
    active = _ACTIVE_UNITS.get()
    # Prefer the bound runtime application's root when executing inside an active invocation.
    if active is not None and active.root is not None:
        return active.root
    from .compiled_units import current_unit_compilation

    session = current_unit_compilation()
    # Reuse the compiler's root when hooks run during compilation or module import.
    if session is not None:
        return session.root
    return _discover_root_from_cwd()


def _discover_root_from_cwd() -> Path:
    """Walk upward from the working directory to find a loaded or configured agent root."""

    from .compiled_units import loaded_compiled_units

    cwd = Path.cwd().resolve()
    for candidate in (cwd, *cwd.parents):
        # Match an already-loaded agent root or conventional agent directory markers.
        if loaded_compiled_units(candidate) is not None:
            return candidate
        if (candidate / "config.yaml").is_file() or (candidate / ".harnest" / "units").is_dir():
            return candidate
    return cwd


def _active_or_cached_units(project_root: str | Path | None) -> CompiledUnits | None:
    """Return already-loaded units for the target root without triggering a build."""

    from .compiled_units import current_unit_compilation, loaded_compiled_units

    active = _ACTIVE_UNITS.get()
    # When no explicit root is given, an explicitly bound unit set takes precedence.
    if project_root is None:
        if active is not None:
            return active
        session = current_unit_compilation()
        if session is not None and session.loaded is not None:
            return session.loaded
    root = _resolve_project_root(project_root)
    # Reuse bound units when they belong to the explicitly requested root.
    if active is not None and active.root == root:
        return active
    return loaded_compiled_units(root)


def _resolve_units(project_root: str | Path | None) -> CompiledUnits | None:
    """Return active, cached, or freshly loaded compiled units for hook invocation."""

    from .compiled_units import current_unit_compilation, load_compiled_units

    existing = _active_or_cached_units(project_root)
    # Reuse already-loaded units to share serve-mode runners and avoid redundant builds.
    if existing is not None:
        return existing
    try:
        # Inside an active compile session without an explicit root, load through that session.
        if project_root is None and (session := current_unit_compilation()) is not None:
            return session.load()
        return load_compiled_units(_resolve_project_root(project_root))
    except CompiledUnitError as exc:
        raise UnitHookError(str(exc)) from exc


def _resolve_hook(
    units: CompiledUnits | None, name: str, language: str | None
) -> tuple[UnitDescriptor, UnitInvoker]:
    """Locate a private hook descriptor and invoker, rejecting non-hooks and mismatches."""

    # Require an explicit hook registration; model tools, tasks, and crons are never invoked here.
    if units is None or name not in units.hooks:
        raise UnitHookError(f"no compiled hook named {name!r} is registered")
    descriptor = units.hook_descriptor(name)
    if descriptor is None:
        raise UnitHookError(f"no compiled hook named {name!r} is registered")
    # Enforce an explicit language filter when callers disambiguate sidecar binaries.
    if language is not None:
        try:
            expected = _validate_language(language)
        except ValueError as exc:
            raise UnitHookError(str(exc)) from exc
        if descriptor.language != expected:
            raise UnitHookError(
                f"compiled hook {name!r} is registered for {descriptor.language!r}, not {expected!r}"
            )
    return descriptor, units.hooks[name]


def _loaded_binary(language: str, project_root: str | Path | None) -> Path | None:
    """Return a binary path from already-loaded units when present on disk."""

    units = _active_or_cached_units(project_root)
    if units is None:
        return None
    candidate = units.binaries.get(language)
    # Verify the recorded path still exists before trusting cached metadata.
    if candidate is not None and candidate.is_file():
        return candidate.resolve()
    return None


def _configured_binary(root: Path, language: str) -> Path | None:
    """Resolve a custom unit binary declared in config.yaml spec.units.<language>.artifact."""

    from .compiled_units import _config_spec
    from .compiled_units_config import configured_units

    try:
        defaults = configured_units(_config_spec(root))
    except CompiledUnitError:
        return None
    settings = defaults.get(language)
    # Only custom programs declare an explicit artifact path in config.yaml.
    if not settings or "artifact" not in settings:
        return None
    artifact = settings["artifact"]
    # Prefer the relocated packaged binary under .harnest/units/<language>/ over the build output.
    relocated = _safe_project_file(root, Path(".harnest", "units", language, Path(artifact).name))
    if relocated is not None:
        return relocated
    return _safe_project_file(root, Path(artifact))


def _packaged_binary(root: Path, language: str) -> Path | None:
    """Resolve a built or packaged unit program inside .harnest/units/<language>/."""

    from .compiled_units import _BUILDERS

    directory = root / ".harnest" / "units" / language
    # Avoid scanning nonexistent or symlinked unit directories.
    if not directory.is_dir() or directory.is_symlink():
        return None
    builder = _BUILDERS.get(language)
    # Built-in languages use a deterministic program filename per platform.
    if builder is not None:
        candidate = _safe_project_file(root, Path(".harnest", "units", language, builder.PROGRAM))
        if candidate is not None:
            return candidate
    candidates = [entry for entry in sorted(directory.iterdir()) if _is_packaged_program(entry)]
    # Return the binary only when the directory identifies one unambiguous program file.
    if len(candidates) == 1:
        return candidates[0].resolve()
    return None


def _is_packaged_program(entry: Path) -> bool:
    """Report whether an entry inside .harnest/units/<lang>/ is a regular program artifact."""

    return (
        entry.is_file()
        and not entry.is_symlink()
        and entry.name not in _METADATA_FILES
        and not entry.name.endswith(".tmp")
    )


def _safe_project_file(root: Path, relative: Path) -> Path | None:
    """Return a regular file inside root while rejecting symlinked path components."""

    current = root
    for part in relative.parts:
        current = current / part
        # Mirror compiled_units_custom's symlink guard so discovery never escapes the project.
        if current.is_symlink():
            return None
    return current.resolve() if current.is_file() else None


def _running_loop() -> asyncio.AbstractEventLoop | None:
    """Return the active event loop for this thread, or None if synchronous."""

    try:
        return asyncio.get_running_loop()
    except RuntimeError:
        return None


def _live_serve_loop(invoker: UnitInvoker) -> asyncio.AbstractEventLoop | None:
    """Return the running event loop owning an alive serve-mode process, if any."""

    serve = invoker.runner._serve
    # Only route into serve mode when a live child process is attached to an active loop.
    if serve is None or serve._process is None or serve._process.returncode is not None:
        return None
    loop = serve._loop
    if loop is None or loop.is_closed() or not loop.is_running():
        return None
    return loop


def _invoke_sync(
    invoker: UnitInvoker,
    descriptor: UnitDescriptor,
    payload: dict[str, Any],
    timeout: float | None,
) -> Any:
    """Execute one hook synchronously across sync startup, cross-thread, or active-loop callers."""

    current_loop = _running_loop()
    serve_loop = _live_serve_loop(invoker)
    try:
        # Reuse a live serve-mode runner when called synchronously from another thread.
        if serve_loop is not None and serve_loop is not current_loop:
            future = asyncio.run_coroutine_threadsafe(
                invoker.invoke(descriptor, payload, approvals=False, timeout=timeout),
                serve_loop,
            )
            return future.result()
        # Use a one-shot exec invoker so sync calls never start and tear down a serve-mode process.
        exec_invoker = invoker.with_exec_runner()
        # Run directly when no event loop is active on the current thread.
        if current_loop is None:
            return asyncio.run(
                exec_invoker.invoke(descriptor, payload, approvals=False, timeout=timeout)
            )
        # Offload to a worker thread with copied context when called inside a running event loop.
        return _run_in_worker_thread(exec_invoker, descriptor, payload, timeout)
    except CompiledUnitError as exc:
        raise UnitHookError(str(exc)) from exc


def _run_in_worker_thread(
    invoker: UnitInvoker,
    descriptor: UnitDescriptor,
    payload: dict[str, Any],
    timeout: float | None,
) -> Any:
    """Run one exec-mode hook call in an isolated worker thread preserving ContextVars."""

    context = copy_context()

    def _entry() -> Any:
        """Execute the hook coroutine inside the worker thread's fresh event loop."""

        return asyncio.run(invoker.invoke(descriptor, payload, approvals=False, timeout=timeout))

    with ThreadPoolExecutor(max_workers=1) as executor:
        return executor.submit(context.run, _entry).result()


__all__ = [
    "UnitHookError",
    "ainvoke_hook",
    "invoke_hook",
    "registered_hooks",
    "unit_binary",
]

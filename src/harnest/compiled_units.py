"""Discover non-Python units in an agent and register them like Python ones.

Built-in language units and user-supplied protocol programs sit beside
Python files in the same folders. All units of one language are built into one
program that Harnest calls over a JSON protocol (see
``sdk/protocol/PROTOCOL.md``). This module reads the per-language settings in
``config.yaml``, builds or reuses each program, validates what it reports, and
hands the compiler ordinary tools, ``CompiledTask`` records, and
``CompiledCron`` records.
"""

from __future__ import annotations

import json
import shutil
import threading
from collections.abc import Callable, Iterable, Iterator, Mapping, Sequence
from contextlib import contextmanager
from contextvars import ContextVar
from dataclasses import dataclass, field
from importlib import import_module
from pathlib import Path
from types import ModuleType
from typing import Any, cast

from .compiled_units_bindings import (
    EffectApplier,
    UnitDescriptor,
    UnitInvoker,
    cron_records,
    task_record,
    tool_callable,
)
from .compiled_units_build import UNIT_FOLDERS, UnitBuild, UnitFile, sdk_digest
from .compiled_units_config import LANGUAGES, UnitDefaults, UnitOverrides, configured_units, unit_suffixes
from .compiled_units_custom import DESCRIPTOR_SUFFIX, CustomProgram, has_custom_units, programs
from .compiled_units_host import HostServices
from .compiled_units_process import CompiledUnitError, UnitRunner, unit_environment
from .cron import CompiledCron
from .task import CompiledTask


# Only names from the shipped schema can select a builder, never user input.
_BUILDERS = {name: import_module(f".compiled_units_{name}", __package__) for name in LANGUAGES}
COMPILED_UNIT_SUFFIXES = frozenset().union(*(entry.suffixes for entry in LANGUAGES.values()))
_DEFAULT_TIMEOUT_SECONDS = 60
_DEFAULT_MAX_CONCURRENCY = 8
_LOCK = threading.Lock()
_LOADED: dict[Path, "CompiledUnits"] = {}


@dataclass(frozen=True, slots=True)
class UnitSettings:
    """One language's process settings, environment, and secret names."""

    mode: str = "exec"
    timeout_seconds: int = _DEFAULT_TIMEOUT_SECONDS
    max_concurrency: int = _DEFAULT_MAX_CONCURRENCY
    secrets: frozenset[str] = frozenset()
    environment: Mapping[str, str] = field(default_factory=dict)


@dataclass(slots=True)
class CompiledUnits:
    """Every compiled unit of one agent, across languages, ready to register."""

    signature: tuple[Any, ...]
    descriptors: tuple[UnitDescriptor, ...]
    invokers: dict[str, UnitInvoker]
    effects: EffectApplier
    tools: tuple[Callable[..., Any], ...] = ()
    hooks: dict[str, UnitInvoker] = field(default_factory=dict)
    binaries: dict[str, Path] = field(default_factory=dict)
    root: Path | None = None
    host: HostServices = field(default_factory=HostServices)
    _records: dict[str, tuple[tuple[CompiledTask, ...], tuple[CompiledCron, ...]]] = field(
        default_factory=dict
    )

    @property
    def runners(self) -> Mapping[str, UnitRunner]:
        """Return each language's active process runner."""

        return {language: invoker.runner for language, invoker in self.invokers.items()}

    def hook_descriptor(self, name: str) -> UnitDescriptor | None:
        """Return the descriptor for a private hook by name, or None if absent."""

        # Restrict lookup to private hook descriptors so tools/tasks/crons stay isolated.
        for item in self.descriptors:
            if item.kind == "hook" and item.name == name:
                return item
        return None

    def invoker_for(self, name: str) -> UnitInvoker:
        """Return the invoker that runs the named unit's language program."""

        descriptor = next(item for item in self.descriptors if item.name == name)
        return self.invokers[descriptor.language]

    def tasks_and_crons(
        self, application_name: str
    ) -> tuple[tuple[CompiledTask, ...], tuple[CompiledCron, ...]]:
        """Return task and cron records under this application's stable names."""

        if application_name not in self._records:
            self._records[application_name] = _task_records(
                self.descriptors, self.invokers, application_name
            )
        return self._records[application_name]

    def bind_tasks(self, tasks: Mapping[str, Any]) -> None:
        """Let defer_task effects reach Python and compiled tasks by short name."""

        self.effects.bind_tasks(tasks)

    def bind_tools(self, tools: Mapping[str, Callable[..., Any]]) -> None:
        """Let units call the agent's tools, in any language, through Harnest."""

        self.host.bind_tools(tools)

    def close(self) -> None:
        """Stop serve-mode processes; exec mode holds nothing between calls."""

        for invoker in self.invokers.values():
            invoker.runner.close()


@dataclass
class UnitCompilation:
    """Share one build and its local tool bindings across a compilation."""

    root: Path
    spec: Mapping[str, Any]
    defaults: UnitDefaults
    custom: tuple[CustomProgram, ...] = ()
    loaded: CompiledUnits | None = None
    complete: bool = False
    root_tools: tuple[Callable[..., Any], ...] = ()

    def discover(self, directory: Path) -> dict[ModuleType, tuple[UnitFile, ...]]:
        """Only use shipped builders for languages without a custom program."""
        return {
            builder: files for name, builder in _BUILDERS.items()
            if "artifact" not in self.defaults.get(name, cast(UnitOverrides, {})) and (files := builder.unit_files(directory))
        }

    def load(self) -> CompiledUnits | None:
        """Build once for this compilation and share the registered units with each discovery pass."""
        if self.complete:
            return self.loaded
        found = self.discover(self.root)
        files = [file for group in found.values() for file in group]
        environment = _environment(self.spec)
        self.custom = tuple(programs(self.root, self.defaults, environment))
        files.extend(file for program in self.custom for file in program.build.files)
        reject_duplicate_names(self.root, files)
        if files:
            builds = [builder.build_units(self.root, group, environment) for builder, group in found.items()]
            builds.extend(program.build for program in self.custom)
            built = [(build, read_settings(self.spec, build.language)) for build in builds]
            self.loaded = _reuse_or_load(self.root, built)
        self.complete = True
        return self.loaded


_CURRENT: ContextVar[UnitCompilation | None] = ContextVar("unit_compilation", default=None)


@contextmanager
def unit_compilation(root: Path) -> Iterator[UnitCompilation]:
    """Scope build results to a single compile, including its packaging step."""
    root = root.resolve()
    current = _CURRENT.get()
    if current is not None and current.root == root:
        yield current
        return
    spec = _config_spec(root)
    session = UnitCompilation(root, spec, configured_units(spec))
    token = _CURRENT.set(session)
    try:
        yield session
    finally:
        _CURRENT.reset(token)


def compiled_suffixes() -> frozenset[str]:
    """Limit project-specific file conventions to the current compilation."""
    current = _CURRENT.get()
    if current is None:
        return COMPILED_UNIT_SUFFIXES
    return COMPILED_UNIT_SUFFIXES.union(
        {DESCRIPTOR_SUFFIX}, *(unit_suffixes(name, values) for name, values in current.defaults.items())
    )


def has_compiled_units(root: Path) -> bool:
    """Discover active units without executing a build or an agent program."""
    with unit_compilation(root) as session:
        return bool(session.discover(root)) or has_custom_units(root, session.defaults)


def loaded_compiled_units(root: Path) -> CompiledUnits | None:
    """Return already-loaded compiled units for root without triggering a build."""

    resolved = root.resolve()
    with _LOCK:
        return _LOADED.get(resolved)


def current_unit_compilation() -> UnitCompilation | None:
    """Return the active compile-time unit session, when one is bound."""

    return _CURRENT.get()


def load_compiled_units(root: Path) -> CompiledUnits | None:
    """Load all units in one agent, sharing effects and a runner per language."""
    with unit_compilation(root) as session:
        return session.load()


def _reuse_or_load(root: Path, built: Sequence[tuple[UnitBuild, UnitSettings]]) -> CompiledUnits:
    """Return the loaded units for unchanged programs, replacing stale ones."""

    signature = tuple((build.language, build.key, settings) for build, settings in built)
    with _LOCK:
        existing = _LOADED.get(root)
        # config.yaml settings change the runner without changing the program.
        if existing is not None and existing.signature == signature:
            return existing
        if existing is not None:
            # A reload replaced a program; old serve processes must not linger.
            existing.close()
        loaded = _load(root, built, signature)
        _LOADED[root] = loaded
        return loaded


def _build_binary(build: UnitBuild) -> Path | None:
    """Resolve the built program binary path for one language build."""

    # Prefer the explicit binary path recorded by the builder over command heuristics.
    if build.binary is not None:
        return build.binary
    # Fall back to the script/executable argument when a builder omits binary.
    if build.command:
        return Path(build.command[-1] if len(build.command) > 1 else build.command[0])
    return None


def _load(
    root: Path, built: Sequence[tuple[UnitBuild, UnitSettings]], signature: tuple[Any, ...]
) -> CompiledUnits:
    """Validate every language's units and create their Python callables."""

    effects, host = EffectApplier(), HostServices()
    invokers: dict[str, UnitInvoker] = {}
    binaries: dict[str, Path] = {}
    descriptors: list[UnitDescriptor] = []
    for build, settings in built:
        runner = UnitRunner(
            build.command, mode=settings.mode, max_concurrency=settings.max_concurrency,
            environment=unit_environment(settings.mode, settings.environment, settings.secrets), root=root,
        )
        invokers[build.language] = UnitInvoker(
            runner=runner, effects=effects, default_timeout=float(settings.timeout_seconds), host=host
        )
        binary = _build_binary(build)
        # Track each language's materialized binary for host-side discovery via harnest.units.
        if binary is not None:
            binaries[build.language] = binary
        descriptors.extend(validate_units(build.units, build.files, build.language))
    ordered = tuple(sorted(descriptors, key=lambda item: item.name))
    # Only model-callable tools enter tools; private hooks must never be exposed to the LLM.
    tools = tuple(
        tool_callable(item, invokers[item.language]) for item in ordered if item.kind == "tool"
    )
    # Private hooks stay isolated in their own host-invoked mapping.
    hooks = {item.name: invokers[item.language] for item in ordered if item.kind == "hook"}
    return CompiledUnits(
        signature=signature, descriptors=ordered, invokers=invokers, effects=effects, tools=tools,
        hooks=hooks, binaries=binaries, root=root, host=host,
    )


def reject_duplicate_names(root: Path, files: Iterable[UnitFile]) -> None:
    """One unit name per folder, whichever languages the files are written in."""

    claimed: dict[tuple[str, str], list[str]] = {}
    for folder in UNIT_FOLDERS:
        for path in sorted((root / folder).glob("*.py")) if (root / folder).is_dir() else ():
            if not path.name.startswith(("_", ".")):
                claimed.setdefault((folder, path.stem), []).append(f"{folder}/{path.name}")
    for item in files:
        claimed.setdefault((item.folder, item.name), []).append(item.location)
    for (_, name), locations in sorted(claimed.items()):
        if len(locations) > 1:
            raise CompiledUnitError(f"{' and '.join(locations)} both declare {name!r}; keep one")


def _task_records(
    descriptors: Sequence[UnitDescriptor],
    invokers: Mapping[str, UnitInvoker],
    application_name: str,
) -> tuple[tuple[CompiledTask, ...], tuple[CompiledCron, ...]]:
    """Create task records for tasks/ units and task-plus-cron pairs for cron/."""

    tasks: list[CompiledTask] = []
    crons: list[CompiledCron] = []
    for item in descriptors:
        invoker = invokers[item.language]
        try:
            if item.kind == "task":
                tasks.append(task_record(item, invoker, application_name))
            elif item.kind == "cron":
                target, cron = cron_records(item, invoker, application_name)
                tasks.append(target)
                crons.append(cron)
        except ValueError as exc:
            raise CompiledUnitError(f"{item.source}: {exc}") from exc
    return tuple(tasks), tuple(crons)


def validate_units(
    reported: Sequence[Mapping[str, Any]],
    files: Sequence[UnitFile],
    language: str,
) -> tuple[UnitDescriptor, ...]:
    """Check a program reported exactly its authored files, each in its folder."""

    by_name = {item.get("name"): item for item in reported if isinstance(item, Mapping)}
    expected = {item.name: item for item in files}
    if len(reported) != len(by_name):
        raise CompiledUnitError(f"{language} program reported duplicate or invalid unit names")
    if set(by_name) != set(expected):
        raise CompiledUnitError(
            f"{language} units reported {sorted(map(str, by_name))}, expected {sorted(expected)}"
        )
    return tuple(
        _descriptor(by_name[name], expected[name], language) for name in sorted(expected)
    )


def _descriptor(raw: Mapping[str, Any], source: UnitFile, language: str) -> UnitDescriptor:
    """Turn one reported unit into a descriptor, checking its kind and input."""

    location = source.location
    if raw.get("kind") != source.kind:
        raise CompiledUnitError(
            f"{location} declares a {raw.get('kind')} but files in {source.folder}/ must declare a {source.kind}"
        )
    schema = raw.get("input_schema")
    if not isinstance(schema, Mapping) or schema.get("type") != "object":
        raise CompiledUnitError(f"{location} must take an object input")
    return UnitDescriptor(
        name=source.name, kind=source.kind, description=str(raw.get("description") or ""),
        input_schema=schema, resumable=bool(raw.get("resumable")),
        options=raw.get("options") or {}, source=location, language=language,
    )


def read_settings(spec: Mapping[str, Any], language: str) -> UnitSettings:
    """Read spec.units.<language>, spec.secrets, and spec.environment."""

    values = configured_units(spec).get(language, cast(UnitOverrides, {}))
    default_mode = LANGUAGES[language].default_mode if language in LANGUAGES else "exec"
    secrets = frozenset(
        item["environmentVariable"]
        for item in spec.get("secrets") or ()
        if isinstance(item, Mapping) and isinstance(item.get("environmentVariable"), str)
    )
    return UnitSettings(
        mode=values.get("mode", default_mode),
        timeout_seconds=values.get("timeoutSeconds", _DEFAULT_TIMEOUT_SECONDS),
        max_concurrency=values.get("maxConcurrency", _DEFAULT_MAX_CONCURRENCY),
        secrets=secrets, environment=_environment(spec),
    )


def _environment(spec: Mapping[str, Any]) -> dict[str, str]:
    """Share declared non-secret variables with describe and invocation."""
    return {str(key): str(value) for key, value in (spec.get("environment") or {}).items()}


def _config_spec(root: Path) -> Mapping[str, Any]:
    """Load the spec mapping, treating a missing config as empty."""

    import yaml

    from .server_config import _UniqueKeyLoader

    config = root / "config.yaml"
    if not config.is_file():
        return {}
    document = yaml.load(config.read_text(encoding="utf-8"), Loader=_UniqueKeyLoader) or {}
    spec = document.get("spec") if isinstance(document, Mapping) else None
    return spec if isinstance(spec, Mapping) else {}


def copy_built_units(source: Path, destination: Path, session: UnitCompilation) -> None:
    """Copy just the current platform's program for each selected language."""

    # Selection may omit a whole language. Never infer active units from a
    # previous build, or even from files excluded from the staged source.
    for program in session.custom:
        program.stage(source, destination)
    for builder in session.discover(destination):
        relative = Path(".harnest", "units", builder.LANGUAGE)
        (destination / relative).mkdir(parents=True, exist_ok=True)
        for name in ("build.json", builder.PROGRAM):
            shutil.copy2(source / relative / name, destination / relative / name)


def stage_compiler_sdks(destination: Path) -> None:
    """Separate build-only libraries before sealing a portable runtime pack."""

    package = Path(__file__).parent
    libraries = package / "_unit_sdk"
    fingerprints = {
        name: sdk_digest(name, builder.sdk_files) for name, builder in _BUILDERS.items()
    }
    (package / "_unit_sdk.json").write_text(json.dumps(fingerprints, sort_keys=True), encoding="utf-8")
    destination.parent.mkdir(parents=True, exist_ok=True)
    libraries.rename(destination)


def sync_libraries(root: Path) -> dict[str, str]:
    """Write every bundled language library into .harnest/sdk for editors."""

    return {name: str(builder.sync_sdk(root)) for name, builder in _BUILDERS.items()}


__all__ = [
    "COMPILED_UNIT_SUFFIXES",
    "CompiledUnitError",
    "CompiledUnits",
    "LANGUAGES",
    "UnitCompilation",
    "UnitSettings",
    "compiled_suffixes",
    "current_unit_compilation",
    "unit_compilation",
    "copy_built_units",
    "has_compiled_units",
    "load_compiled_units",
    "loaded_compiled_units",
    "read_settings",
    "reject_duplicate_names",
    "sync_libraries",
    "validate_units",
]

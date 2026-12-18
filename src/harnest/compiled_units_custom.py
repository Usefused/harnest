"""Build, describe and package user-supplied programs for the compiled-unit protocol."""

from __future__ import annotations

import hashlib
import json
import shutil
import subprocess
import tempfile
from collections.abc import Iterator, Mapping, Sequence
from dataclasses import dataclass
from pathlib import Path
from typing import Any

from .compiled_units_build import UNIT_FOLDERS, UnitBuild, UnitFile, candidate_files, unit_name
from .compiled_units_config import UnitDefaults, UnitOverrides, unit_suffixes
from .compiled_units_process import CompiledUnitError, describe_sync, unit_environment
from .source_tree import ignored_source_path


_FOLDERS = {kind: folder for folder, kind in UNIT_FOLDERS.items()}
DESCRIPTOR_SUFFIX = ".unit"


def _project_path(root: Path, relative: str) -> Path:
    """Check every component, including links that still point into the project."""
    path = root
    for part in Path(relative).parts:
        path = path / part
        if path.is_symlink():
            raise CompiledUnitError(f"custom unit path cannot contain symlinks: {relative}")
    return path


def _digest(path: Path) -> str:
    """Hash the actual artifact so a rebuild can replace a running process."""
    if not path.is_file():
        raise CompiledUnitError(f"expected a regular unit artifact at {path}")
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def _target(language: str, settings: UnitOverrides) -> Path:
    """Preserve the artifact filename without depending on the build tree."""
    artifact = settings.get("artifact")
    if not artifact:
        raise CompiledUnitError(f"{language} needs an artifact to load packaged units")
    return Path(".harnest", "units", language, Path(artifact).name)


def _command(settings: UnitOverrides, program: Path) -> tuple[str, ...]:
    """Insert a relocated program as one argument even when its path contains spaces."""
    return tuple(str(program) if arg == "{artifact}" else arg
                 for arg in settings.get("command", ["{artifact}"]))


def _active(root: Path, language: str, settings: UnitOverrides) -> bool:
    """Do not activate a pack default or resurrect a stale build after source removal."""
    if "sourceDir" in settings:
        return _project_path(root, settings["sourceDir"]).is_dir()
    if "build" not in settings:
        return True
    return any(candidate_files(root, unit_suffixes(language, settings)))


def has_custom_units(root: Path, defaults: UnitDefaults) -> bool:
    """Detect custom programs without running their build commands."""
    return any(candidate_files(root, [DESCRIPTOR_SUFFIX])) or any(
        "artifact" in values and _active(root, key, values) for key, values in defaults.items()
    )


def _run_build(root: Path, language: str, command: list[str]) -> None:
    """Run the team's build once per source compilation, with no agent secrets injected."""
    try:
        result = subprocess.run(
            command, cwd=root, env=unit_environment("exec", {}), stdin=subprocess.DEVNULL,
            capture_output=True, timeout=300, check=False,
        )
    except (OSError, subprocess.TimeoutExpired) as exc:
        raise CompiledUnitError(f"{language} unit build failed: {exc}") from exc
    if result.returncode:
        detail = (result.stderr or result.stdout)[-2000:].decode(errors="replace")
        raise CompiledUnitError(f"{language} unit build exited {result.returncode}: {detail}")


def _copy_program(source: Path, target: Path) -> None:
    """Replace the destination atomically and never propagate privileged mode bits."""
    target.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=target.parent) as temp:
        staged = Path(temp) / "program"
        shutil.copyfile(source, staged)
        staged.chmod(0o755 if source.stat().st_mode & 0o111 else 0o644)
        staged.replace(target)


def _materialize(root: Path, language: str, settings: UnitOverrides, relative: Path) -> Path:
    """Build in a private copy so generated files never change the engine's source digest."""
    if "artifact" not in settings:
        raise CompiledUnitError(f"{language} needs an artifact")
    output = _project_path(root, settings["artifact"])
    program = _project_path(root, relative.as_posix())
    if "build" not in settings:
        if not output.is_file():
            raise CompiledUnitError(f"{language} unit artifact is missing: {output}")
        _copy_program(output, program)
        return program

    def ignore(directory: str, names: list[str]) -> set[str]:
        """Leave behind secrets, caches and stale outputs, and never follow source links."""
        base = Path(directory)
        return {name for name in names if base / name == output or (base / name).is_symlink()
                or ignored_source_path((base / name).relative_to(root))}

    with tempfile.TemporaryDirectory(prefix="harnest-unit-") as directory:
        work = Path(directory) / "project"
        shutil.copytree(root, work, ignore=ignore)
        _run_build(work, language, settings["build"])
        artifact = _project_path(work, settings["artifact"])
        if not artifact.is_file():
            raise CompiledUnitError(f"{language} build did not produce {settings['artifact']}")
        _copy_program(artifact, program)
    return program


def _describe(
    root: Path, language: str, command: Sequence[str], environment: Mapping[str, str],
) -> list[dict[str, Any]]:
    """Require a protocol description before registering or packaging a custom program."""
    try:
        response = describe_sync(command, unit_environment("exec", environment), root)
    except OSError as exc:
        raise CompiledUnitError(f"cannot launch {language} unit program: {exc}") from exc
    description = response.get("describe")
    units = description.get("units") if isinstance(description, dict) else None
    if not isinstance(units, list) or not units:
        raise CompiledUnitError(f"{language} program must describe a nonempty list of units")
    return units


def _declaration(root: Path, language: str, item: dict[str, Any]) -> UnitFile:
    """Bind each reported name to one immutable declaration for the engine manifest."""
    if not isinstance(item, dict) or not isinstance(item.get("name"), str):
        raise CompiledUnitError(f"{language} unit descriptor needs a name")
    name = item["name"]
    kind = item.get("kind")
    # Reject unknown unit kinds before writing declarations or binding callables.
    if not isinstance(kind, str) or kind not in _FOLDERS:
        raise CompiledUnitError(f"{language} unit {name!r} must be a tool, task, cron or hook")
    folder = _FOLDERS[kind]
    path = root / folder / (name + DESCRIPTOR_SUFFIX)
    unit_name(path, folder, name)
    if not isinstance(item.get("description"), str) or not item["description"].strip():
        raise CompiledUnitError(f"{language} unit {name!r} needs a description")
    if name.startswith("_"):
        raise CompiledUnitError(f"{language} unit names must start with a letter")
    _validate_options(name, item)
    return UnitFile(name, kind, folder, path)


def _validate_options(name: str, item: dict[str, Any]) -> None:
    """Reject malformed protocol fields before exposing a callable to a framework."""
    options = item.get("options", {})
    if not isinstance(options, dict):
        raise CompiledUnitError(f"{name} options must be an object")
    for key, values in (("resumable", item), ("durable", options)):
        if key in values and not isinstance(values[key], bool):
            raise CompiledUnitError(f"{name} {key} must be boolean")
    schema = item.get("input_schema")
    if not isinstance(schema, dict) or schema.get("type") != "object":
        raise CompiledUnitError(f"{name} must take an object input")
    if not isinstance(schema.get("properties", {}), dict) or not isinstance(schema.get("required", []), list):
        raise CompiledUnitError(f"{name} has an invalid input_schema")


@dataclass(frozen=True)
class CustomProgram:
    """Carry the exact program inspected by this compilation into the artifact."""

    build: UnitBuild
    program: Path
    relative: Path
    digest: str

    def stage(self, source: Path, destination: Path) -> None:
        """Bind tasks and schedules to generated declarations without shipping build inputs."""
        target = destination / self.relative
        _copy_program(self.program, target)
        if _digest(target) != self.digest:
            raise CompiledUnitError(f"{self.build.language} unit artifact changed during compilation")
        for file, descriptor in zip(self.build.files, self.build.units, strict=True):
            declaration = destination / file.location
            declaration.parent.mkdir(parents=True, exist_ok=True)
            data = {"language": self.build.language, "sha256": self.digest, "unit": descriptor}
            declaration.write_text(json.dumps(data, sort_keys=True) + "\n", encoding="utf-8")
            # The engine independently compares each staged record with its
            # source, including generated declarations in the compiler cache.
            cache = _project_path(source, ".harnest/units/.declarations/" + file.location)
            _copy_program(declaration, cache)


def _packaged(root: Path, defaults: UnitDefaults) -> dict[str, tuple[str, list[dict[str, Any]]]]:
    """Read manifest-bound declarations on startup without running any build commands."""
    groups: dict[str, list[dict[str, Any]]] = {}
    digests: dict[str, str] = {}
    for _, _, path in candidate_files(root, [DESCRIPTOR_SUFFIX]):
        try:
            record = json.loads(path.read_text(encoding="utf-8"))
            language = record["language"]
            if language not in defaults:
                raise ValueError("unconfigured program")
            item = record["unit"]
            if _declaration(root, language, item).path != path:
                raise ValueError("mismatched unit name")
            if digests.setdefault(language, record["sha256"]) != record["sha256"]:
                raise ValueError("inconsistent artifact digest")
        except (KeyError, ValueError, TypeError) as exc:
            raise CompiledUnitError(f"invalid packaged unit {path}: {exc}") from exc
        groups.setdefault(language, []).append(item)
    return {language: (digests[language], items) for language, items in groups.items()}


def programs(
    root: Path, defaults: UnitDefaults, environment: Mapping[str, str],
) -> Iterator[CustomProgram]:
    """Resolve active programs from packaged declarations or the team's build outputs."""
    packaged = _packaged(root, defaults)
    for language, settings in defaults.items():
        if "artifact" not in settings:
            continue
        relative = _target(language, settings)
        if packaged:
            # Pack defaults for other languages stay inert in a compiled artifact.
            if language not in packaged:
                continue
            program = _project_path(root, relative.as_posix())
            expected, descriptors = packaged[language]
            digest = _digest(program)
            if digest != expected:
                raise CompiledUnitError(f"{language} artifact digest does not match the packaged units")
        else:
            if not _active(root, language, settings):
                continue
            program = _materialize(root, language, settings, relative)
            digest = _digest(program)
            descriptors = _describe(root, language, _command(settings, program), environment)
        files = tuple(_declaration(root, language, item) for item in descriptors)
        command = _command(settings, program)
        key = json.dumps([digest, command, descriptors], sort_keys=True)
        build = UnitBuild(language, key, command, tuple(descriptors), files, binary=program)
        yield CustomProgram(build, program, relative, digest)

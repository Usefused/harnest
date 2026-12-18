"""Shared pieces for building compiled units in any language.

Each language builder finds its unit files, builds one program for them, and
returns a ``UnitBuild``: the command that starts the program and the units it
reported. This module holds what every builder needs: unit-file records, the
build cache record, library copying, and stable hashing.
"""

from __future__ import annotations

import hashlib
import json
import os
import platform
import re
import shutil
import sys
from collections.abc import Callable, Iterable, Iterator
from dataclasses import dataclass
from pathlib import Path
from typing import Any

from .compiled_units_process import CompiledUnitError


# Map conventional root agent folders to protocol unit kinds; hooks stay private to the host.
UNIT_FOLDERS = {"tools": "tool", "tasks": "task", "cron": "cron", "hooks": "hook"}
_UNIT_NAME = re.compile(r"^[a-z_][a-z0-9_]*$")


@dataclass(frozen=True, slots=True)
class UnitFile:
    """One authored unit file and what static reading learned about it."""

    name: str
    kind: str
    folder: str
    path: Path
    variable: str = ""
    doc: str = ""

    @property
    def location(self) -> str:
        """The file's path relative to the agent, as error messages show it."""

        return f"{self.folder}/{self.path.name}"


@dataclass(frozen=True, slots=True)
class UnitBuild:
    """One language's built program and the units it reported."""

    language: str
    key: str
    command: tuple[str, ...]
    units: tuple[dict[str, Any], ...]
    files: tuple[UnitFile, ...]
    binary: Path | None = None


def candidate_files(root: Path, suffixes: Iterable[str]) -> Iterator[tuple[str, str, Path]]:
    """Yield (folder, kind, path) for files with the given suffixes, sorted."""

    for folder, kind in UNIT_FOLDERS.items():
        directory = root / folder
        if not directory.is_dir():
            continue
        paths = sorted(path for suffix in suffixes for path in directory.glob(f"*{suffix}"))
        for path in paths:
            if not path.name.startswith(("_", ".")):
                yield folder, kind, path


def unit_name(path: Path, folder: str, stem: str | None = None) -> str:
    """Return the unit name a file declares, requiring snake_case like Python."""

    name = stem if stem is not None else path.stem
    if not _UNIT_NAME.fullmatch(name):
        raise CompiledUnitError(
            f"{folder}/{path.name}: unit file names must be lowercase snake_case, like refund_order"
        )
    return name


def cached_units(units_dir: Path, key: str, outputs: Iterable[Path]) -> tuple[dict[str, Any], ...] | None:
    """Reuse a previous build of exactly these inputs when its outputs exist."""

    try:
        record = json.loads((units_dir / "build.json").read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return None
    if record.get("key") != key or not all(path.is_file() for path in outputs):
        return None
    return tuple(record.get("units") or ())


def write_record(units_dir: Path, key: str, units: Iterable[dict[str, Any]]) -> None:
    """Record a build so later compiles and artifact startup skip rebuilding."""

    record = {"key": key, "platform": platform_name(), "units": list(units)}
    (units_dir / "build.json").write_text(json.dumps(record, indent=2) + "\n", encoding="utf-8")


def platform_name() -> str:
    """Name the OS and CPU a program is built on."""

    machine = platform.machine().lower()
    return f"{sys.platform}/{ {'x86_64': 'amd64', 'aarch64': 'arm64'}.get(machine, machine) }"


def digest_pairs(pairs: Iterable[tuple[str, bytes]]) -> str:
    """Hash (name, contents) pairs in the order given."""

    digest = hashlib.sha256()
    for name, contents in pairs:
        digest.update(name.encode() + b"\0" + hashlib.sha256(contents).digest())
    return digest.hexdigest()


_SDK_INDEX = Path(__file__).with_name("_unit_sdk.json")


def _packed_digest(language: str) -> str | None:
    """Portable runtimes keep only SDK fingerprints in their verified package tree."""

    if not _SDK_INDEX.is_file():
        return None
    return json.loads(_SDK_INDEX.read_text(encoding="utf-8"))[language]


def sdk_digest(language: str, files: Callable[[], Iterable[tuple[str, Path]]]) -> str:
    """Check the build key without requiring compiler files to launch a prebuilt program."""

    return _packed_digest(language) or digest_pairs((name, path.read_bytes()) for name, path in files())


def sync_library(files: Iterable[tuple[str, Path]], target: Path) -> Path:
    """Copy a bundled language library into an agent when missing or stale."""

    files = list(files)
    fingerprint = digest_pairs((name, path.read_bytes()) for name, path in files)
    # A pack's build-only folder can travel separately from its sealed runtime.
    # Reject mismatched sources before writing or compiling anything from them.
    expected = _packed_digest(target.name)
    if expected is not None and expected != fingerprint:
        raise CompiledUnitError(f"{target.name} unit library does not match the runtime pack")
    marker = target / ".harnest-sdk"
    if marker.is_file() and marker.read_text(encoding="utf-8").strip() == fingerprint:
        return target
    if target.exists():
        shutil.rmtree(target)
    for relative, path in files:
        destination = target / relative
        destination.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(path, destination)
    marker.write_text(fingerprint + "\n", encoding="utf-8")
    return target


def bundled_library(language: str) -> Path:
    """Locate a language library shipped with this Harnest installation."""

    if _SDK_INDEX.is_file():
        compiler = os.environ.get("HARNEST_UNIT_SDK_DIR")
        if compiler and (Path(compiler) / language).is_dir():
            return Path(compiler) / language
        raise CompiledUnitError(f"rebuilding {language} units needs the runtime pack's compiler files")
    packaged = Path(__file__).with_name("_unit_sdk") / language
    if packaged.is_dir():
        return packaged
    # Source checkouts keep the libraries at the repository root.
    checkout = Path(__file__).resolve().parents[2] / "sdk" / language
    if checkout.is_dir():
        return checkout
    raise CompiledUnitError(f"this Harnest installation does not include the {language} unit library")


__all__ = [
    "UNIT_FOLDERS",
    "UnitBuild",
    "UnitFile",
    "bundled_library",
    "cached_units",
    "candidate_files",
    "digest_pairs",
    "platform_name",
    "sdk_digest",
    "sync_library",
    "unit_name",
    "write_record",
]

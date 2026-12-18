"""Build an agent's Go tools, tasks, cron jobs, and private hooks into one unit binary.

Go files live beside Python ones in ``tools/``, ``tasks/``, ``cron/``, and
``hooks/`` and share code through ``lib/``. Harnest generates the program's ``main`` package,
places it in the user's module with ``go build -overlay``, and builds with a
private ``-modfile`` so the bundled unit library is always the one that matches
this Harnest version. Standalone units use a private module when the agent
has no ``go.mod``. The authored module is never rewritten.
"""

from __future__ import annotations

import json
import os
import re
import shutil
import subprocess
import sys
from collections.abc import Iterator, Mapping, Sequence
from pathlib import Path

from .compiled_units_build import (
    UnitBuild,
    UnitFile,
    bundled_library,
    cached_units,
    candidate_files,
    digest_pairs,
    platform_name,
    sdk_digest,
    sync_library,
    unit_name,
    write_record,
)
from .compiled_units_config import LANGUAGES
from .compiled_units_models import models_digest, write_go_models
from .compiled_units_process import CompiledUnitError, describe_sync, unit_environment
from .source_tree import IGNORED_SOURCE_DIRECTORIES, ignored_source_path


LANGUAGE = "go"
SUFFIXES = LANGUAGES[LANGUAGE].suffixes
PROGRAM = "units.exe" if sys.platform == "win32" else "units"
SDK_MODULE = "github.com/usefused/harnest/sdk/go"
_PRIVATE_MODULE = "harnest.local/agent"
_MAIN_PACKAGE = "harnest_units_main"
_BUILD_TIMEOUT_SECONDS = 600
_MODULE_LINE = re.compile(r"^module\s+(\S+)", re.MULTILINE)
_PACKAGE_LINE = re.compile(r"^package\s+(\w+)", re.MULTILINE)


def unit_files(root: Path) -> tuple[UnitFile, ...]:
    """Find and statically check every Go unit file in the root folders."""

    return tuple(
        _read_unit_file(path, folder, kind)
        for folder, kind, path in candidate_files(root, SUFFIXES)
        if not path.name.endswith("_test.go")
    )


def build_units(
    root: Path, files: Sequence[UnitFile], environment: Mapping[str, str]
) -> UnitBuild:
    """Return a cached build when sources are unchanged, otherwise rebuild."""

    units_dir = root / ".harnest" / "units" / LANGUAGE
    main_source = render_main(_module_path(root), files)
    key = _build_key(root, main_source)
    binary = units_dir / PROGRAM
    units = cached_units(units_dir, key, [binary])
    if units is None:
        go = _go_toolchain(root)
        build_root = _write_build_inputs(go, root, units_dir, sync_sdk(root), main_source)
        _go_build(go, build_root, units_dir, binary)
        described = describe_sync([str(binary)], unit_environment("exec", environment), root)
        if "failed" in described:
            raise CompiledUnitError(described["failed"].get("message", "describe failed"))
        units = tuple(described["describe"].get("units") or ())
        write_record(units_dir, key, units)
    return UnitBuild(
        language=LANGUAGE, key=key, command=(str(binary),), units=units, files=tuple(files),
        binary=binary,
    )


def _read_unit_file(path: Path, folder: str, kind: str) -> UnitFile:
    """Check the naming convention that links a file to its declaration."""

    name = unit_name(path, folder)
    text = path.read_text(encoding="utf-8")
    package = _PACKAGE_LINE.search(text)
    if package is None or package.group(1) != folder:
        raise CompiledUnitError(f"{folder}/{path.name} must start with `package {folder}`")
    variable = go_identifier(name)
    declaration = re.search(rf"^var\s+{variable}\s*=", text, re.MULTILINE)
    if declaration is None:
        raise CompiledUnitError(
            f"{folder}/{path.name} must declare `var {variable} = unit.{kind.capitalize()}(...)`"
        )
    return UnitFile(
        name=name, kind=kind, folder=folder, path=path, variable=variable,
        doc=_doc_comment(text, declaration.start()),
    )


def go_identifier(name: str) -> str:
    """Map a snake_case file name to the exported Go variable it must declare."""

    return "".join(part[:1].upper() + part[1:] for part in name.split("_") if part)


def _doc_comment(text: str, position: int) -> str:
    """Return the // comment lines written directly above a declaration."""

    lines = text[:position].rstrip("\n").split("\n")
    comment: list[str] = []
    for line in reversed(lines):
        stripped = line.strip()
        if not stripped.startswith("//"):
            break
        comment.append(stripped[2:].strip())
    return " ".join(reversed(comment)).strip()


def render_main(module: str, files: Sequence[UnitFile]) -> str:
    """Generate the entry point that registers every unit under its file name."""

    folders = sorted({item.folder for item in files})
    imports = "".join(f'\th{folder} "{module}/{folder}"\n' for folder in folders)
    registrations = "".join(
        f"\t\tunit.Named({json.dumps(item.name)}, h{item.folder}.{item.variable})"
        f".WithDoc({json.dumps(item.doc)}),\n"
        for item in files
    )
    return (
        "// Code generated by Harnest. DO NOT EDIT.\n\n"
        "package main\n\n"
        f'import (\n\tunit "{SDK_MODULE}/unit"\n{imports})\n\n'
        f"func main() {{\n\tunit.Run(\n{registrations}\t)\n}}\n"
    )


def _module_path(root: Path) -> str:
    """Prefer the authored module path so local imports keep working."""

    go_mod = root / "go.mod"
    if not go_mod.is_file():
        return _PRIVATE_MODULE
    match = _MODULE_LINE.search(go_mod.read_text(encoding="utf-8"))
    if match is None:
        raise CompiledUnitError("go.mod has no module line")
    return match.group(1)


def _build_key(root: Path, main_source: str) -> str:
    """Hash everything that can change the binary, including the bundled library."""

    return digest_pairs([
        ("main.go", main_source.encode()),
        ("library", sdk_digest(LANGUAGE, sdk_files).encode()),
        ("platform", platform_name().encode()),
        ("models", models_digest(root).encode()),
        *_go_sources(root),
    ])


def _go_sources(root: Path) -> Iterator[tuple[str, bytes]]:
    """Yield authored Go inputs in a stable order, skipping generated state."""

    candidates = [root / "go.mod", root / "go.sum", *_walk_go_files(root)]
    for path in sorted(set(candidates)):
        relative = path.relative_to(root)
        if path.is_file() and not ignored_source_path(relative):
            yield relative.as_posix(), path.read_bytes()


def _walk_go_files(root: Path) -> Iterator[Path]:
    """Walk the agent tree, pruning environments and generated state early."""

    for directory, subdirectories, names in os.walk(root):
        # Pruning in place keeps large virtual environments out of the walk.
        subdirectories[:] = [
            name for name in subdirectories
            if name not in IGNORED_SOURCE_DIRECTORIES and name != "node_modules"
        ]
        for name in names:
            if Path(name).suffix in SUFFIXES:
                yield Path(directory) / name


def _go_toolchain(root: Path) -> str:
    """Find Go, explaining what to do when a prebuilt binary is out of date."""

    go = shutil.which("go")
    if go is None:
        built = root / ".harnest" / "units" / "go" / "build.json"
        hint = (
            " The prebuilt units in this artifact were built for a different platform or source."
            if built.exists() else ""
        )
        raise CompiledUnitError(
            "Go units need the Go toolchain (go 1.22 or newer) on PATH to build." + hint
        )
    return go


def sdk_files() -> Iterator[tuple[str, Path]]:
    """Yield the library files a user build needs (no tests or tooling)."""

    source = bundled_library(LANGUAGE)
    yield "go.mod", source / "go.mod"
    for path in sorted((source / "unit").glob("*.go")):
        if not path.name.endswith("_test.go"):
            yield f"unit/{path.name}", path


def sync_sdk(root: Path) -> Path:
    """Write the bundled library, plus types generated from models/, to .harnest/sdk/go."""

    library = sync_library(sdk_files(), root / ".harnest" / "sdk" / LANGUAGE)
    write_go_models(root, library)
    return library


def _module_overlay(root: Path, units_dir: Path) -> tuple[Path, dict[str, str]]:
    """Build standalone files in a private module, isolated from enclosing repositories."""

    if (root / "go.mod").is_file():
        return root, {}
    # Even -modfile needs a real module root. An overlay avoids copying sources.
    module = units_dir / "module"
    module.mkdir(exist_ok=True)
    (module / "go.mod").write_text(f"module {_PRIVATE_MODULE}\n\ngo 1.22\n", encoding="utf-8")
    return module, {str(module / path.relative_to(root)): str(path) for path in _walk_go_files(root)}


def _write_build_inputs(go: str, root: Path, units_dir: Path, sdk: Path, main_source: str) -> Path:
    """Prepare the build overlay and return the module root for the Go toolchain."""

    if (root / _MAIN_PACKAGE).exists():
        raise CompiledUnitError(f"{_MAIN_PACKAGE}/ is reserved for Harnest's generated Go entry point")
    units_dir.mkdir(parents=True, exist_ok=True)
    (units_dir / "main.go").write_text(main_source, encoding="utf-8")
    build_root, replacements = _module_overlay(root, units_dir)
    replacements[str(build_root / _MAIN_PACKAGE / "main.go")] = str(units_dir / "main.go")
    (units_dir / "overlay.json").write_text(json.dumps({"Replace": replacements}), encoding="utf-8")
    shutil.copyfile(build_root / "go.mod", units_dir / "build.mod")
    if (build_root / "go.sum").is_file():
        shutil.copyfile(build_root / "go.sum", units_dir / "build.sum")
    else:
        (units_dir / "build.sum").unlink(missing_ok=True)
    _point_modfile_at_sdk(go, build_root, units_dir / "build.mod", sdk)
    return build_root


def _point_modfile_at_sdk(go: str, root: Path, modfile: Path, sdk: Path) -> None:
    """Make relative replacements absolute and pin the bundled library."""

    described = json.loads(_run_go(go, ["mod", "edit", "-json", str(modfile)], root))
    edits = []
    for replacement in described.get("Replace") or ():
        new_path = replacement["New"]["Path"]
        # A -modfile lives elsewhere, so ./ and ../ targets must become absolute.
        if new_path.startswith(("./", "../")) and replacement["Old"]["Path"] != SDK_MODULE:
            old = replacement["Old"]["Path"] + (
                "@" + replacement["Old"]["Version"] if replacement["Old"].get("Version") else ""
            )
            edits.append(f"-replace={old}={(root / new_path).resolve()}")
    required = {item["Path"] for item in described.get("Require") or ()}
    if SDK_MODULE not in required:
        edits.append(f"-require={SDK_MODULE}@v0.0.0")
    # The bundled copy always wins so the protocol matches this Harnest version.
    edits.append(f"-replace={SDK_MODULE}={sdk}")
    _run_go(go, ["mod", "edit", *edits, str(modfile)], root)


def _go_build(go: str, root: Path, units_dir: Path, binary: Path) -> None:
    """Compile the generated entry point into one static binary."""

    temporary = units_dir / (binary.name + ".tmp")
    _run_go(
        go,
        [
            "build", "-trimpath", f"-modfile={units_dir / 'build.mod'}",
            f"-overlay={units_dir / 'overlay.json'}", "-o", str(temporary),
            f"./{_MAIN_PACKAGE}",
        ],
        root,
    )
    os.replace(temporary, binary)


def _run_go(go: str, arguments: list[str], root: Path) -> str:
    """Run the Go toolchain and surface its own error text."""

    environment = dict(os.environ)
    # A user's go.work could silently swap modules; static binaries run anywhere.
    environment.setdefault("CGO_ENABLED", "0")
    environment["GOWORK"] = "off"
    try:
        completed = subprocess.run(
            [go, *arguments], cwd=root, env=environment, capture_output=True,
            text=True, timeout=_BUILD_TIMEOUT_SECONDS, check=False,
        )
    except subprocess.TimeoutExpired as exc:
        raise CompiledUnitError("building Go units took longer than 10 minutes") from exc
    if completed.returncode != 0:
        raise CompiledUnitError(f"go {arguments[0]} failed:\n{completed.stderr.strip()}")
    return completed.stdout


__all__ = [
    "PROGRAM",
    "LANGUAGE",
    "SDK_MODULE",
    "SUFFIXES",
    "build_units",
    "go_identifier",
    "render_main",
    "sdk_files",
    "sync_sdk",
    "unit_files",
]

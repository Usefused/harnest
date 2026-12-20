#!/usr/bin/env python3
"""Prepare the Python launcher and offline native build inputs for each release target."""

import argparse
import json
import os
from pathlib import Path
import subprocess
import tempfile
from typing import Any
import zipfile

ROOT = Path(__file__).resolve().parents[1]
TARGETS = tuple(f"{system}-{architecture}" for system in ("darwin", "linux", "windows")
                for architecture in ("amd64", "arm64"))
MAIN = "./cmd/harnest-agent"
FEATURES = "harnest.dev/harnest/internal/nativefeatures"


def package_inputs(env: dict[str, str]) -> list[dict[str, Any]]:
    """Ask Go for target-selected sources and archives in dependency order."""
    result = subprocess.check_output(
        ["go", "list", "-trimpath", "-buildvcs=false", "-export", "-deps",
         "-json=ImportPath,Dir,GoFiles,Export,Deps,Imports,Module", MAIN], cwd=ROOT, env=env,
    ).decode()
    decoder = json.JSONDecoder()
    packages = []
    offset = 0
    while offset < len(result):
        item, offset = decoder.raw_decode(result, offset)
        if item.get("Export"):
            packages.append(item)
        while offset < len(result) and result[offset].isspace():
            offset += 1
    return packages


def add_package(archive: zipfile.ZipFile, index: int, pkg: dict[str, Any]) -> dict[str, Any]:
    """Recompile feature-dependent packages and reuse every other target archive."""
    path = pkg["ImportPath"]
    entry = {"path": path, "object": f"p{index}.a"}
    module = pkg.get("Module", {})
    if module.get("Version"):
        entry["module"] = "\t".join((module["Path"], module["Version"], module.get("Sum", "")))
    # All importers must see the same export fingerprint as the specialized package.
    if path != FEATURES and FEATURES not in pkg.get("Deps", []):
        archive.write(pkg["Export"], entry["object"])
        return {**entry, "imports": pkg.get("Imports", [])}
    files = []
    for name in pkg["GoFiles"]:
        source = f"src/{index}/{name}"
        archive.write(Path(pkg["Dir"]) / name, source)
        files.append(source)
    return {**entry, "files": files}


def add_tools(archive: zipfile.ZipFile, env: dict[str, str], temporary: Path) -> None:
    """Ship the matching target compiler and linker, even for cross-built releases."""
    host = json.loads(subprocess.check_output(
        ["go", "env", "-json", "GOHOSTOS", "GOHOSTARCH", "GOTOOLDIR", "GOROOT"], cwd=ROOT,
    ))
    archive.write(Path(host["GOROOT"]) / "LICENSE", "go-LICENSE")
    suffix = ".exe" if env["GOOS"] == "windows" else ""
    for name in ("compile", "link"):
        tool = name + suffix
        source = Path(host["GOTOOLDIR"]) / tool
        if (host["GOHOSTOS"], host["GOHOSTARCH"]) != (env["GOOS"], env["GOARCH"]):
            source = temporary / tool
            subprocess.run(
                ["go", "build", "-trimpath", "-ldflags=-s -w", "-o", str(source), f"cmd/{name}"],
                cwd=ROOT, env=env, check=True,
            )
        archive.write(source, tool)


def build_launcher(target: str, destination: Path) -> None:
    """Publish a single target archive without leaving partially written release inputs."""
    system, architecture = target.split("-")
    environment = dict(os.environ, GOOS=system, GOARCH=architecture, CGO_ENABLED="0")
    with tempfile.TemporaryDirectory(dir=destination) as directory:
        temporary = Path(directory)
        launcher = temporary / "pack"
        subprocess.run(
            ["go", "build", "-trimpath", "-buildvcs=false", "-tags=harnest_pack",
             "-ldflags=-s -w", "-o", str(launcher), MAIN],
            cwd=ROOT, env=environment, check=True,
        )
        bundle = temporary / "launcher.zip"
        with zipfile.ZipFile(bundle, "w", zipfile.ZIP_DEFLATED, compresslevel=3) as archive:
            archive.write(launcher, "pack")
            add_tools(archive, environment, temporary)
            packages = [add_package(archive, i, pkg)
                        for i, pkg in enumerate(package_inputs(environment))]
            archive.writestr("packages.json", json.dumps(packages))
        bundle.replace(destination / f"agent_{system}_{architecture}")


def main() -> None:
    """Build all release targets, or only the targets selected by a native smoke job."""
    parser = argparse.ArgumentParser()
    parser.add_argument("--target", action="append", choices=TARGETS)
    parser.add_argument("--output-directory", type=Path,
                        default=ROOT / "internal" / "agentlauncher" / "assets")
    arguments = parser.parse_args()
    destination = arguments.output_directory.resolve()
    destination.mkdir(parents=True, exist_ok=True)
    for target in arguments.target or TARGETS:
        build_launcher(target, destination)


if __name__ == "__main__":
    main()

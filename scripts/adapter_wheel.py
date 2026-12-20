"""Build official adapter distributions from the canonical framework packages and release metadata."""

from __future__ import annotations

import json
from pathlib import Path
import tomllib
from typing import Any

from hatchling.builders.hooks.plugin.interface import BuildHookInterface
from hatchling.metadata.plugin.interface import MetadataHookInterface


def _adapter(root: str) -> Path:
    """Locate a catalogue entry without importing the SDK or the framework during builds."""
    project = Path(root)
    name = project.name.removeprefix("harnest-")
    return project.parents[1] / "src" / "harnest" / "frameworks" / name


class AdapterMetadata(MetadataHookInterface):
    """Keep the adapter, SDK and provider constraints synchronized for releases and snapshots."""

    def update(self, metadata: dict[str, Any]) -> None:
        """Use the shared runtime extra and only this adapter's declared dependencies."""
        project = Path(self.root).parents[1] / "pyproject.toml"
        version = tomllib.loads(project.read_text(encoding="utf-8"))["project"]["version"]
        spec = json.loads((_adapter(self.root) / "framework.json").read_text(encoding="utf-8"))
        metadata["version"] = version
        metadata["dependencies"] = [f"harnest[runtime]=={version}", *spec["requirements"]]
        metadata["optional-dependencies"] = {"mcp": [*spec.get("mcp_requirements", []), "mcp>=1.26,<2"]}


class AdapterFiles(BuildHookInterface):
    """Keep implementation modules at their original Python import paths."""

    def initialize(self, version: str, build_data: dict[str, Any]) -> None:
        """Hand runtime modules to the adapter wheel without overlapping SDK-owned files."""
        package = _adapter(self.root)
        for path in package.rglob("*.py"):
            # The SDK owns discovery and public storage types even on framework-free hosts.
            if path.parent == package and path.name in {"__init__.py", "storage.py"}:
                continue
            build_data["force_include"][str(path)] = path.relative_to(package.parents[2]).as_posix()

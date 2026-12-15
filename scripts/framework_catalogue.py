"""Generate the Go CLI's catalogue of default framework adapters.

The Go CLI validates ``config.yaml`` and builds environments before any Python
is installed, so it embeds ``internal/frameworks/frameworks.json``. That file
is generated from the Python sources of truth: the release settings in
``src/harnest/frameworks/frameworks.json`` plus the ``framework.json`` each
default adapter ships beside its adapter module.

Run ``python scripts/framework_catalogue.py`` after changing either, or
``--check`` to fail when the embedded catalogue is stale (``make quality`` and
``test_framework_adapters`` do this).
"""

from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path
from typing import Any

ROOT = Path(__file__).resolve().parents[1]
RELEASE = ROOT / "src" / "harnest" / "frameworks" / "frameworks.json"
CATALOGUE = ROOT / "internal" / "frameworks" / "frameworks.json"
CATALOGUE_SCHEMA_VERSION = 1


def _adapter_metadata_path(adapter: str) -> Path:
    """Locate ``framework.json`` beside a default adapter, reading source files only."""

    module_name, _, _ = adapter.partition(":")
    package = module_name.rpartition(".")[0]
    return ROOT / "src" / Path(*package.split(".")) / "framework.json"


def build_catalogue() -> dict[str, Any]:
    """Return the catalogue document the Go CLI embeds."""

    release = json.loads(RELEASE.read_text(encoding="utf-8"))
    frameworks = [
        json.loads(_adapter_metadata_path(adapter).read_text(encoding="utf-8"))
        for adapter in release["default_adapters"]
    ]
    return {
        "schema_version": CATALOGUE_SCHEMA_VERSION,
        "default_framework": release["default_framework"],
        "shared_runtime_requirements": release["shared_runtime_requirements"],
        "frameworks": frameworks,
    }


def render_catalogue() -> str:
    """Render the catalogue with a stable layout so the check is byte-exact."""

    return json.dumps(build_catalogue(), indent=2) + "\n"


def main(argv: list[str] | None = None) -> int:
    """Write the catalogue, or with ``--check`` report whether it is current."""

    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--check", action="store_true", help="fail if the embedded catalogue is stale")
    arguments = parser.parse_args(argv)
    rendered = render_catalogue()
    if arguments.check:
        if CATALOGUE.read_text(encoding="utf-8") != rendered:
            print(f"{CATALOGUE.relative_to(ROOT)} is stale; run python scripts/framework_catalogue.py", file=sys.stderr)
            return 1
        return 0
    CATALOGUE.write_text(rendered, encoding="utf-8")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

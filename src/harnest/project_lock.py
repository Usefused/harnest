"""Record and enforce the framework selected by a project's isolated environment."""

from __future__ import annotations

import argparse
import os
import re
from pathlib import Path
import stat
import tempfile
from typing import Any

import yaml
from packaging.version import Version, InvalidVersion

from .frameworks.registry import default_adapter_names, framework_metadata, framework_names
from .compatibility import FrameworkCompatibilityError, validate_framework_compatibility

# Current project lock schema version owned here so pruned runtimes never import harnest.upgrade.
PROJECT_SCHEMA = 8

# Same shapes the Go CLI and project-lock.schema.json accept for plugin pins.
_PLUGIN_NAME = re.compile(r"[a-z][a-z0-9_-]{0,62}")
_DISTRIBUTION = re.compile(r"[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?")
_CAPABILITY = re.compile(r"[a-z][a-z0-9-]{0,62}")
_MODULE = re.compile(r"[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)*")
_DISPLAY_NAME = re.compile(r"[^\x00-\x1f\x7f]{1,200}")
_PIN_KEYS = frozenset({"name", "distribution", "version"})
_PLUGIN_KEYS = frozenset({"display_name", "capabilities", "doctor_modules"})


def read_project_lock(root: Path) -> dict[str, Any]:
    """Read a bounded regular lock without following authored links or dropping keys."""
    path = root / "harnest.lock"
    if not path.exists() and not path.is_symlink():
        return {"apiVersion": "harnest.dev/v1alpha1", "kind": "ProjectLock", "projectSchema": PROJECT_SCHEMA}
    info = path.lstat()
    if not stat.S_ISREG(info.st_mode) or info.st_size > 65536:
        raise FrameworkCompatibilityError("harnest.lock must be a regular file of at most 64KiB")
    # Reuse duplicate-key rejection so pins cannot mean different things to Go and Python.
    from .server_config import _UniqueKeyLoader
    value = yaml.load(path.read_text(encoding="utf-8"), Loader=_UniqueKeyLoader)
    if not isinstance(value, dict) or value.get("apiVersion") != "harnest.dev/v1alpha1" or value.get("kind") != "ProjectLock":
        raise FrameworkCompatibilityError("invalid Harnest project lock")
    schema = value.get("projectSchema")
    if type(schema) is not int or not 0 <= schema <= PROJECT_SCHEMA:
        raise FrameworkCompatibilityError(
            f"unsupported harnest.lock projectSchema {schema!r}; this Harnest "
            f"install supports schema 0-{PROJECT_SCHEMA}. Run `harnest env sync` "
            "to update this agent's runtime, or point --python/HARNEST_PYTHON at "
            "an interpreter with a matching harnest install."
        )
    return value


def framework_pin(value: dict[str, Any]) -> dict[str, Any] | None:
    """Accept an exact public version, never a dependency specifier or URL.

    A plugin framework's pin may also carry ``plugin``: the display name,
    capabilities and doctor modules its adapter declared, recorded so the Go CLI
    can read them without importing the adapter.
    """
    pin = value.get("framework")
    if pin is None:
        return None
    if not isinstance(pin, dict) or set(pin) - {"plugin"} != _PIN_KEYS:
        raise FrameworkCompatibilityError("harnest.lock framework requires name, distribution, and version")
    _validate_plugin_metadata(pin)
    if not _pin_distribution_matches(pin):
        raise FrameworkCompatibilityError("harnest.lock framework distribution does not match its name")
    try:
        if not isinstance(pin["version"], str) or str(Version(pin["version"])) != pin["version"]:
            raise InvalidVersion("not a canonical version")
    except InvalidVersion as error:
        raise FrameworkCompatibilityError("harnest.lock framework version must be an exact canonical version") from error
    return pin


def _validate_plugin_metadata(pin: dict[str, Any]) -> None:
    """Reject recorded plugin metadata the Go CLI could misread.

    Doctor modules are imported by ``harnest doctor``, so they must be dotted
    module names; capabilities and names stay plain identifiers.
    """
    plugin = pin.get("plugin")
    if plugin is None:
        return
    if pin["name"] in default_adapter_names():
        raise FrameworkCompatibilityError("harnest.lock plugin metadata is only recorded for plugin frameworks")
    if not isinstance(plugin, dict) or set(plugin) != _PLUGIN_KEYS:
        raise FrameworkCompatibilityError("harnest.lock framework plugin requires display_name, capabilities, and doctor_modules")
    if not (isinstance(plugin["display_name"], str) and _DISPLAY_NAME.fullmatch(plugin["display_name"])):
        raise FrameworkCompatibilityError("harnest.lock framework plugin display_name must be one line of text")
    if not _matching_strings(plugin["capabilities"], _CAPABILITY):
        raise FrameworkCompatibilityError("harnest.lock framework plugin capabilities must be capability names")
    if not _valid_doctor_modules(plugin["doctor_modules"]):
        raise FrameworkCompatibilityError("harnest.lock framework plugin doctor_modules must name modules and distributions")


def _matching_strings(value: Any, pattern: re.Pattern[str]) -> bool:
    """Report whether value is a list of strings that each match pattern."""
    return isinstance(value, list) and all(isinstance(item, str) and pattern.fullmatch(item) for item in value)


def _valid_doctor_modules(value: Any) -> bool:
    """Report whether value lists ``{module, distribution}`` pairs with safe names."""
    if not isinstance(value, list):
        return False
    return all(
        isinstance(item, dict) and set(item) == {"module", "distribution"}
        and isinstance(item["module"], str) and _MODULE.fullmatch(item["module"])
        and isinstance(item["distribution"], str) and _DISTRIBUTION.fullmatch(item["distribution"])
        for item in value
    )


def _pin_distribution_matches(pin: dict[str, Any]) -> bool:
    """Check a pin's distribution against its registered framework.

    A plugin framework that is not installed here (for example after switching
    back to a default framework) cannot be checked against its adapter, so a
    well-formed pin is accepted and the next resolution replaces it.
    """
    from .compatibility import FRAMEWORK_COMPATIBILITY
    contract = FRAMEWORK_COMPATIBILITY.get(pin["name"]) if isinstance(pin["name"], str) else None
    if contract is not None:
        return pin["distribution"] == contract.distribution
    return bool(_PLUGIN_NAME.fullmatch(str(pin["name"])) and _DISTRIBUTION.fullmatch(str(pin["distribution"])))


def verify_framework_lock(root: Path, resolved: Any) -> None:
    """Reject drift before importing authored code; old schema-only locks remain valid."""
    pin = framework_pin(read_project_lock(root))
    if pin is not None and pin != _resolved_pin(resolved):
        raise FrameworkCompatibilityError(
            "installed framework differs from harnest.lock; run harnest env sync "
            "to install the locked version (or remove the framework entry to resolve a new version)"
        )


def _resolved_pin(resolved: Any) -> dict[str, Any]:
    """Keep the authored lock independent of transient installation paths.

    Default frameworks keep the three-key pin; the Go CLI reads their metadata
    from its embedded catalogue. A plugin also records what its adapter
    declared, because Go cannot read the adapter's framework.json.
    """
    pin: dict[str, Any] = {"name": resolved.framework, "distribution": resolved.distribution,
                           "version": str(Version(resolved.distribution_version))}
    if resolved.framework not in default_adapter_names():
        pin["plugin"] = _plugin_metadata(resolved.framework)
    return pin


def _plugin_metadata(framework: str) -> dict[str, Any]:
    """Return the adapter-declared facts the Go CLI needs for one plugin framework."""
    metadata = framework_metadata()[framework]
    return {
        "display_name": metadata.display_name,
        # Sorted so an unchanged plugin always writes a byte-identical lock.
        "capabilities": sorted(capability.value for capability in metadata.capabilities),
        "doctor_modules": [
            {"module": item.module, "distribution": item.distribution} for item in metadata.doctor_modules
        ],
    }


def resolve_project_lock(root: Path, framework: str, *, frozen: bool = False) -> None:
    """Publish the successfully installed version atomically, preserving schema metadata."""
    value = read_project_lock(root)
    previous = framework_pin(value)
    resolved = _resolved_pin(validate_framework_compatibility(framework))
    if previous == resolved:
        return
    if frozen or (previous is not None and previous["name"] == framework and not _same_release(previous, resolved)):
        raise FrameworkCompatibilityError("framework resolution differs from harnest.lock; frozen sync requires an existing matching pin")
    value["framework"] = resolved
    path = root / "harnest.lock"
    fd, temporary = tempfile.mkstemp(prefix=".harnest-lock-", dir=root)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as stream:
            yaml.safe_dump(value, stream, sort_keys=False)
        os.replace(temporary, path)
    finally:
        if os.path.exists(temporary):
            os.unlink(temporary)


def _same_release(previous: dict[str, Any], resolved: dict[str, Any]) -> bool:
    """Report whether two pins name the same installed version.

    Only the recorded plugin metadata differs then (for example a lock written
    before plugin metadata was recorded), so a normal sync may refresh it.
    """
    return all(previous[key] == resolved[key] for key in _PIN_KEYS)


def main() -> None:
    """Run inside the installed project interpreter, never the CLI bootstrap Python."""
    parser = argparse.ArgumentParser()
    parser.add_argument("directory", type=Path)
    parser.add_argument("framework", choices=framework_names())
    parser.add_argument("--frozen", action="store_true")
    args = parser.parse_args()
    resolve_project_lock(args.directory, args.framework, frozen=args.frozen)


if __name__ == "__main__":
    main()

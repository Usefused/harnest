"""Contract check that framework adapter authors run in their own test suites.

``assert_framework_adapter`` applies the same rules the registry applies when
Harnest loads an adapter, plus an import-weight check the registry cannot make
cheaply, so a plugin fails in its author's CI rather than in a user's project.
"""

from __future__ import annotations

import json
import os
import subprocess
import sys
from importlib import import_module

from .frameworks.base import FrameworkAdapter, FrameworkMetadata, adapter_contract_gaps
from .frameworks.registry import _discovery, _read_metadata, _RegistrationError

# Imports the adapter module in a fresh interpreter and prints which of the
# given SDK modules that pulled in. A subprocess keeps the caller's own imports
# (often the SDK itself, in an adapter's test suite) from hiding the problem.
_IMPORT_PROBE = (
    "import importlib, json, sys\n"
    "importlib.import_module(sys.argv[1])\n"
    "print(json.dumps([name for name in sys.argv[2:] if name in sys.modules]))\n"
)


def _adapter_path(adapter: str | type[FrameworkAdapter]) -> str:
    """Normalize a class, ``module:Class`` path or registered framework name to a path."""

    if isinstance(adapter, type):
        return f"{adapter.__module__}:{adapter.__qualname__}"
    if ":" in adapter:
        return adapter
    registration = _discovery().registrations.get(adapter)
    if registration is None:
        raise AssertionError(f"{adapter!r} is not a registered framework or a 'package.module:Class' path")
    return registration.adapter


def _sdk_modules_imported(module_name: str, metadata: FrameworkMetadata) -> list[str]:
    """Return the declared SDK modules that importing the adapter module loads."""

    # The adapter's own package (and its parents) always load with it and are
    # not an SDK, so a plugin that lists its own package is not flagged.
    modules = [
        item.module
        for item in metadata.doctor_modules
        if not (module_name == item.module or module_name.startswith(item.module + "."))
    ]
    if not modules:
        return []
    environment = {**os.environ, "PYTHONPATH": os.pathsep.join(path for path in sys.path if path)}
    completed = subprocess.run(
        [sys.executable, "-c", _IMPORT_PROBE, module_name, *modules],
        capture_output=True, text=True, env=environment, check=False,
    )
    if completed.returncode != 0:
        raise AssertionError(f"importing {module_name} failed: {completed.stderr.strip()[-2000:]}")
    return list(json.loads(completed.stdout.strip().splitlines()[-1]))


def assert_framework_adapter(adapter: str | type[FrameworkAdapter]) -> FrameworkMetadata:
    """Assert that a framework adapter satisfies Harnest's adapter contract.

    ``adapter`` is the adapter class, its entry-point value
    (``"harnest_crewai.adapter:CrewAIFramework"``) or a registered framework
    name. The check reads ``framework.json`` with the registry's own validator,
    requires a concrete ``FrameworkAdapter`` subclass whose capability hooks are
    overridden, and requires that importing the adapter module does not import
    the SDK modules listed in ``doctor_modules``. Raises ``AssertionError``
    listing every problem; returns the validated metadata.
    """

    path = _adapter_path(adapter)
    try:
        metadata = _read_metadata(path)
    except _RegistrationError as error:
        raise AssertionError(f"{path}: {error}") from error
    module_name, _, class_name = path.partition(":")
    problems = list(adapter_contract_gaps(getattr(import_module(module_name), class_name, None), metadata.capabilities))
    imported = _sdk_modules_imported(module_name, metadata)
    if imported:
        problems.append(f"importing {module_name} imports SDK modules {imported}; import them inside hook bodies")
    if problems:
        raise AssertionError(f"{path} " + "; ".join(problems))
    return metadata


__all__ = ["assert_framework_adapter"]

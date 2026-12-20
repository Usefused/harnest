"""The registry of framework adapters: Harnest's defaults plus installed plugins.

Every adapter registers the same way and owns its metadata. An adapter is a
``FrameworkAdapter`` subclass in a package that ships ``framework.json`` (name,
distribution, version range, requirements, capabilities) next to it. Harnest
finds adapters in two places, in this order:

1. ``default_adapters`` in this package's ``frameworks.json``: the adapters a
   Harnest release ships (today ADK and LangGraph). Adding a default is one
   line there. They are listed in the file rather than declared as entry
   points so a source checkout run with ``PYTHONPATH=src`` still finds them.
2. The ``harnest.frameworks`` entry-point group: adapters installed from other
   distributions. The entry-point name is the framework name and its value is
   ``module:Class``, for example ``crewai = "harnest_crewai.adapter:CrewAIFramework"``.

Both paths read and validate ``framework.json`` identically. The Go CLI embeds a
generated catalogue of the defaults (``scripts/framework_catalogue.py``) because
it validates projects before any Python environment exists; plugin frameworks
are named in ``config.yaml`` together with the package that provides them.
"""

from __future__ import annotations

import importlib
import json
import logging
from collections.abc import Iterator, Mapping
from dataclasses import dataclass
from functools import cache, cached_property
from importlib import metadata as importlib_metadata
from importlib import resources
from types import MappingProxyType
from typing import Any

from .base import (
    Capability,
    DoctorModule,
    FrameworkAdapter,
    FrameworkDependencyError,
    FrameworkMetadata,
    FrameworkName,
    UnknownFrameworkError,
    adapter_contract_gaps,
)

ENTRY_POINT_GROUP = "harnest.frameworks"
"""Entry-point group through which installed distributions register adapters."""

METADATA_FILE = "framework.json"
"""File each adapter package ships beside its adapter module."""

_REQUIRED_KEYS = frozenset({"name", "display_name", "distribution", "versions", "requirements", "capabilities"})
_OPTIONAL_KEYS = frozenset({"install_extra", "mcp_requirements", "doctor_modules"})

_logger = logging.getLogger(__name__)


class _MissingAdapter(FrameworkDependencyError):
    """The SDK knows this framework, but its optional implementation is absent."""


class _RegistrationError(ValueError):
    """One adapter could not be registered; the message names the adapter."""


@dataclass(frozen=True)
class _Registration:
    """One discovered adapter: where its class lives and what it declared."""

    adapter: str
    source: str
    metadata: FrameworkMetadata
    is_default: bool

    @cached_property
    def probe_adapter(self) -> FrameworkAdapter | None:
        """Remember optional load failures for the lifetime of this registration."""

        # Built-in failures are release defects. Explicit selection also stays
        # strict because it calls get_framework directly, bypassing this cache.
        try:
            return get_framework(self.metadata.name)
        except _MissingAdapter:
            return None
        except Exception as error:
            if self.is_default:
                raise
            # adapter.py and its constructor run later than package discovery.
            # Avoid retrying a broken import on every tool argument or exception.
            _logger.warning(
                "Skipping framework plugin %r from %s during runtime checks: %s",
                self.metadata.name, self.source, str(error) or type(error).__name__,
            )
            return None


@dataclass(frozen=True, slots=True)
class _Discovery:
    """Usable registrations plus plugins that were found but rejected."""

    registrations: Mapping[FrameworkName, _Registration]
    rejected: Mapping[FrameworkName, str]


@cache
def _document() -> Mapping[str, Any]:
    """Read the packaged release settings once per process."""

    text = resources.files(__package__).joinpath("frameworks.json").read_text("utf-8")
    return json.loads(text)


def _string_list(entry: Mapping[str, Any], key: str) -> tuple[str, ...]:
    """Return a list-of-strings field, rejecting any other shape."""

    value = entry.get(key, [])
    if not isinstance(value, list) or not all(isinstance(item, str) for item in value):
        raise _RegistrationError(f"{key} must be a list of strings")
    return tuple(value)


def _doctor_modules(entry: Mapping[str, Any]) -> tuple[DoctorModule, ...]:
    """Return the modules ``harnest doctor`` checks for this framework."""

    value = entry.get("doctor_modules", [])
    if not isinstance(value, list):
        raise _RegistrationError("doctor_modules must be a list")
    try:
        return tuple(DoctorModule(module=item["module"], distribution=item["distribution"]) for item in value)
    except (KeyError, TypeError) as error:
        raise _RegistrationError("each doctor_modules entry needs module and distribution") from error


def _capabilities(entry: Mapping[str, Any]) -> frozenset[Capability]:
    """Return declared capabilities; an unknown name means the adapter targets a newer Harnest."""

    names = _string_list(entry, "capabilities")
    try:
        return frozenset(Capability(name) for name in names)
    except ValueError as error:
        raise _RegistrationError(f"declares an unknown capability: {error}") from error


def _metadata_entry(entry: Any) -> FrameworkMetadata:
    """Convert one ``framework.json`` document into immutable metadata."""

    if not isinstance(entry, dict):
        raise _RegistrationError(f"{METADATA_FILE} must hold one JSON object")
    missing = _REQUIRED_KEYS - set(entry)
    unknown = set(entry) - _REQUIRED_KEYS - _OPTIONAL_KEYS
    if missing or unknown:
        raise _RegistrationError(f"{METADATA_FILE} is missing {sorted(missing)} or has unknown keys {sorted(unknown)}")
    texts = {key: entry[key] for key in ("name", "display_name", "distribution", "versions")}
    if not all(isinstance(value, str) and value for value in texts.values()):
        raise _RegistrationError("name, display_name, distribution and versions must be non-empty strings")
    install_extra = entry.get("install_extra", "")
    if not isinstance(install_extra, str):
        raise _RegistrationError("install_extra must be a string")
    return FrameworkMetadata(
        name=texts["name"],
        display_name=texts["display_name"],
        distribution=texts["distribution"],
        versions=texts["versions"],
        install_extra=install_extra,
        requirements=_string_list(entry, "requirements"),
        mcp_requirements=_string_list(entry, "mcp_requirements"),
        doctor_modules=_doctor_modules(entry),
        capabilities=_capabilities(entry),
    )


def _read_metadata(adapter: str) -> FrameworkMetadata:
    """Read ``framework.json`` from the package that holds the adapter module.

    Only the package is imported, never the adapter module, so listing
    frameworks stays cheap; adapters keep their package ``__init__`` light.
    """

    module_name, separator, class_name = adapter.partition(":")
    package, _, _ = module_name.rpartition(".")
    if not separator or not class_name or not package:
        raise _RegistrationError(f"adapter {adapter!r} must be 'package.module:Class'")
    try:
        text = resources.files(package).joinpath(METADATA_FILE).read_text("utf-8")
        return _metadata_entry(json.loads(text))
    except (ImportError, OSError, json.JSONDecodeError) as error:
        raise _RegistrationError(f"cannot read {METADATA_FILE} from {package}: {error}") from error


def _register(found: dict[FrameworkName, _Registration], adapter: str, source: str, name: str | None) -> None:
    """Add one adapter after checking its declared name and uniqueness."""

    metadata = _read_metadata(adapter)
    # An entry-point name that disagrees with the metadata would make config.yaml
    # and the installed adapter name different frameworks.
    if name is not None and metadata.name != name:
        raise _RegistrationError(f"entry point {name!r} declares framework {metadata.name!r} in {METADATA_FILE}")
    existing = found.get(metadata.name)
    if existing is not None:
        raise _RegistrationError(f"framework {metadata.name!r} is already provided by {existing.source}")
    found[metadata.name] = _Registration(adapter=adapter, source=source, metadata=metadata, is_default=name is None)


def _plugin_entry_points() -> list[importlib_metadata.EntryPoint]:
    """Return installed adapter entry points in a stable order."""

    points = importlib_metadata.entry_points(group=ENTRY_POINT_GROUP)
    # Several installs of one distribution (editable plus site) repeat entries.
    unique = {(point.name, point.value): point for point in points}
    return [unique[key] for key in sorted(unique)]


def _entry_point_source(point: importlib_metadata.EntryPoint) -> str:
    """Name the distribution that declared an entry point, for error messages."""

    distribution = getattr(point, "dist", None)
    return f"distribution {distribution.name!r}" if distribution is not None else f"entry point {point.name!r}"


@cache
def _discovery() -> _Discovery:
    """Discover defaults, then plugins, once per process.

    A default that fails to register is a release defect and raises. Log each
    failed plugin independently and retain its failure for explicit selection.
    """

    found: dict[FrameworkName, _Registration] = {}
    for adapter in _document()["default_adapters"]:
        _register(found, adapter, "Harnest", None)
    rejected: dict[FrameworkName, str] = {}
    for point in _plugin_entry_points():
        source = _entry_point_source(point)
        try:
            _register(found, point.value, source, point.name)
        except Exception as error:
            # Reading resources runs third-party package initializers, which can
            # raise arbitrary exceptions. Let process-control signals propagate.
            detail = str(error) or type(error).__name__
            reason = f"framework plugin {point.name!r} from {source} is unusable: {detail}"
            _logger.warning("%s", reason)
            rejected.setdefault(point.name, reason)
    return _Discovery(registrations=MappingProxyType(found), rejected=MappingProxyType(rejected))


@cache
def framework_metadata() -> Mapping[FrameworkName, FrameworkMetadata]:
    """Return metadata for every registered framework: defaults first, then plugins by name."""

    return MappingProxyType({name: item.metadata for name, item in _discovery().registrations.items()})


def shared_runtime_requirements() -> tuple[str, ...]:
    """Return runtime requirements every framework environment installs."""

    return tuple(_document()["shared_runtime_requirements"])


def default_framework() -> FrameworkName:
    """Return ``default_framework`` from frameworks.json, used when no framework is named."""

    return require_framework(_document()["default_framework"], "default framework")


def default_adapter_names() -> tuple[FrameworkName, ...]:
    """Return the frameworks this Harnest release ships, in catalogue order."""

    return tuple(name for name, item in _discovery().registrations.items() if item.is_default)


def framework_names() -> tuple[FrameworkName, ...]:
    """Return registered framework names in stable CLI order."""

    return tuple(framework_metadata())


def _unknown(name: object, subject: str = "framework") -> UnknownFrameworkError:
    """Explain why a name is unusable: a rejected plugin's reason, or the supported choices."""

    rejected = _discovery().rejected.get(name) if isinstance(name, str) else None
    if rejected is not None:
        return UnknownFrameworkError(rejected)
    choices = " or ".join(framework_names())
    return UnknownFrameworkError(
        f"{subject} must be {choices}, or a framework installed through the "
        f"{ENTRY_POINT_GROUP!r} entry-point group; got {name!r}"
    )


def require_framework(name: object, subject: str = "framework") -> FrameworkName:
    """Return a registered framework name, or reject it naming what was checked."""

    if isinstance(name, str) and name in framework_metadata():
        return name
    raise _unknown(name, subject)


def adapter_package(name: FrameworkName) -> str:
    """Return the import name of the package that holds a framework's adapter.

    Files an adapter ships beside ``framework.json`` (such as its ``harnest
    init`` scaffold) are read from this package.
    """

    registration = _discovery().registrations.get(name) if isinstance(name, str) else None
    if registration is None:
        raise _unknown(name)
    module_name, _, _ = registration.adapter.partition(":")
    return module_name.rpartition(".")[0]


def _adapter_class(registration: _Registration) -> type[FrameworkAdapter]:
    """Import a registered adapter class and check it against the adapter contract.

    A plugin's entry point could name any object, or an adapter that declares a
    capability it never implemented. Rejecting it here names the adapter and its
    distribution, instead of failing later inside whichever feature a user hit.
    """

    module_name, _, class_name = registration.adapter.partition(":")
    try:
        module = importlib.import_module(module_name)
    except ModuleNotFoundError as error:
        # Only the absent adapter itself is optional. Surface broken transitive imports.
        if not registration.is_default or error.name != module_name:
            raise
        extra = registration.metadata.install_extra
        raise _MissingAdapter(
            f"{registration.metadata.display_name} requires pip install 'harnest[{extra}]'"
        ) from error
    adapter_class = getattr(module, class_name)
    gaps = adapter_contract_gaps(adapter_class, registration.metadata.capabilities)
    if gaps:
        raise UnknownFrameworkError(f"{registration.adapter} from {registration.source} " + "; ".join(gaps))
    return adapter_class


@cache
def get_framework(name: FrameworkName) -> FrameworkAdapter:
    """Return the adapter for one framework without importing its SDK."""

    registration = _discovery().registrations.get(name) if isinstance(name, str) else None
    if registration is None:
        raise _unknown(name)
    return _adapter_class(registration)(registration.metadata)


def iter_probe_adapters() -> Iterator[FrameworkAdapter]:
    """Yield loadable adapters in discovery order for cross-framework type checks."""

    for registration in _discovery().registrations.values():
        # Only loading is optional. Callers must see errors from the hooks themselves.
        adapter = registration.probe_adapter
        if adapter is not None:
            yield adapter


# Resolved once so function signatures can use it as their default.
DEFAULT_FRAMEWORK: FrameworkName = default_framework()


__all__ = [
    "DEFAULT_FRAMEWORK",
    "ENTRY_POINT_GROUP",
    "adapter_package",
    "default_adapter_names",
    "default_framework",
    "framework_metadata",
    "framework_names",
    "get_framework",
    "shared_runtime_requirements",
]

"""Validate optional compiled-unit process overrides shared by agents and packs."""

from __future__ import annotations

import json
import re
from collections.abc import Mapping
from dataclasses import dataclass
from importlib import resources
from pathlib import Path, PurePosixPath
from typing import Annotated, Any, Literal

from pydantic import ConfigDict, Field, TypeAdapter, ValidationError, with_config
from typing_extensions import TypedDict

from .compiled_units_errors import CompiledUnitError
from .source_tree import ignored_source_path


@dataclass(frozen=True, slots=True)
class UnitLanguage:
    """Compiler conventions shared with the engine through the agent schema."""

    suffixes: frozenset[str]
    default_mode: str


def _registered_languages() -> dict[str, UnitLanguage]:
    """Read the same schema from an installed wheel or a developer checkout."""

    schema = resources.files("harnest").joinpath("config.schema.json")
    if not schema.is_file():
        schema = Path(__file__).resolve().parents[2] / "schemas" / "config.schema.json"
    spec = json.loads(schema.read_text(encoding="utf-8"))["properties"]["spec"]
    return {
        name: UnitLanguage(frozenset(fields["x-suffixes"]), fields["x-defaultMode"])
        for name, fields in spec["properties"]["units"]["properties"].items()
    }


LANGUAGES = _registered_languages()


_Argument = Annotated[str, Field(min_length=1, pattern=r"^[^\x00\r\n]+$")]
_Arguments = Annotated[list[_Argument], Field(min_length=1)]
_Suffix = Annotated[str, Field(pattern=r"^\.[a-z][a-z0-9_-]*$")]


@with_config(ConfigDict(extra="forbid", strict=True))
class UnitOverrides(TypedDict, total=False):
    """Keep absent fields absent so packs never claim a built-in default."""

    build: _Arguments
    artifact: str
    command: _Arguments
    suffixes: Annotated[list[_Suffix], Field(min_length=1)]
    sourceDir: str
    mode: Literal["exec", "serve"]
    timeoutSeconds: Annotated[int, Field(ge=1, le=3600)]
    maxConcurrency: Annotated[int, Field(ge=1, le=256)]


UnitDefaults = dict[str, UnitOverrides]
_DEFAULTS = TypeAdapter(UnitDefaults)


def _relative(value: str, field: str) -> None:
    """Restrict build paths to portable project files outside ignored state."""
    path = PurePosixPath(value)
    if not path.parts or path.is_absolute() or str(path) != value or ".." in path.parts:
        raise ValueError(f"{field} must be a canonical project-relative path")
    if any(char in value for char in "\\:\x00\r\n") or any(ignored_source_path(Path(part)) for part in path.parts):
        raise ValueError(f"{field} must be a portable, non-secret project path")


def unit_suffixes(name: str, settings: UnitOverrides) -> frozenset[str]:
    """Use the language key as the extension unless a team specifies its own."""
    if "suffixes" in settings:
        return frozenset(settings["suffixes"])
    return LANGUAGES[name].suffixes if name in LANGUAGES else frozenset({"." + name})


def _validate_program(name: str, settings: UnitOverrides) -> None:
    """Only an explicit artifact may opt a language into user-owned packaging."""
    if "artifact" not in settings:
        if name not in LANGUAGES:
            raise ValueError(f"unknown unit language {name!r}, supply an artifact")
        if settings.keys() & {"build", "command", "suffixes", "sourceDir"}:
            raise ValueError(f"{name} needs an artifact for custom builds")
        return
    _relative(settings["artifact"], f"{name}.artifact")
    if "sourceDir" in settings:
        _relative(settings["sourceDir"], f"{name}.sourceDir")
    if "command" in settings and "{artifact}" not in settings["command"]:
        raise ValueError(f"{name}.command must contain a separate {{artifact}} argument")


def validate_languages(units: UnitDefaults) -> UnitDefaults:
    """Validate custom programs without letting configuration select Python imports."""
    owners = {suffix: key for key, entry in LANGUAGES.items() for suffix in entry.suffixes}
    owners.update({".py": "Python", ".unit": "Harnest"})
    for name, settings in units.items():
        if not re.fullmatch(r"[a-z][a-z0-9_-]{0,62}", name):
            raise ValueError(f"invalid unit language {name!r}")
        _validate_program(name, settings)
        for suffix in unit_suffixes(name, settings):
            if owners.setdefault(suffix, name) != name:
                raise ValueError(f"{name} cannot claim {suffix} owned by {owners[suffix]}")
    return units


def unit_defaults(values: Any) -> UnitDefaults:
    """Give agents and Python packs the same strict validation as YAML packs."""
    try:
        return validate_languages(_DEFAULTS.validate_python(values))
    except ValidationError as exc:
        issue = exc.errors(include_input=False)[0]
        path = ".".join(map(str, issue["loc"]))
        raise ValueError(f"{path}: {issue['msg']}") from exc


def configured_units(spec: Mapping[str, Any]) -> UnitDefaults:
    """Validate the whole configuration before executing any build command."""
    try:
        return unit_defaults(spec.get("units", {}))
    except ValueError as exc:
        raise CompiledUnitError(f"config.yaml spec.units.{exc}") from exc

"""Validate optional compiled-unit process overrides shared by agents and packs."""

from __future__ import annotations

import json
from dataclasses import dataclass
from importlib import resources
from pathlib import Path
from typing import Annotated, Any, Literal

from pydantic import ConfigDict, Field, TypeAdapter, ValidationError
from typing_extensions import TypedDict

from .compiled_units_errors import CompiledUnitError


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


class UnitOverrides(TypedDict, total=False):
    """Keep absent fields absent so packs never claim a built-in default."""

    __pydantic_config__ = ConfigDict(extra="forbid", strict=True)

    mode: Literal["exec", "serve"]
    timeoutSeconds: Annotated[int, Field(ge=1, le=3600)]
    maxConcurrency: Annotated[int, Field(ge=1, le=256)]


UnitDefaults = dict[str, UnitOverrides]
_OVERRIDES = TypeAdapter(UnitOverrides)


def validate_languages(units: UnitDefaults) -> UnitDefaults:
    """Reject unrecognized agent and pack keys before selecting a builder."""

    for name in units:
        if name not in LANGUAGES:
            raise ValueError(f"unknown unit language {name!r}, expected one of {', '.join(LANGUAGES)}")
    return units


def unit_overrides(values: Any, language: str) -> UnitOverrides:
    """Check the selected language only and report errors at the agent's YAML path."""

    try:
        return _OVERRIDES.validate_python(values)
    except ValidationError as exc:
        issue = exc.errors(include_input=False)[0]
        path = ".".join(("spec", "units", language, *map(str, issue["loc"])))
        raise CompiledUnitError(f"config.yaml {path}: {issue['msg']}") from exc

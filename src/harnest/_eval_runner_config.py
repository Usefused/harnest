"""Validate independent judge, runner and exporter declarations without importing user code."""

from __future__ import annotations

from pathlib import Path
from typing import Annotated, Any, Literal

from pydantic import BaseModel, ConfigDict, Field, model_validator
from typing_extensions import Self

from .server_config import _mapping, _read_yaml

BUILTIN_RUNNER = "adk"
"""The reserved name for the framework's built-in evaluation engine."""

Name = Annotated[str, Field(pattern=r"^[a-z][a-z0-9-]{0,62}$")]
JudgeName = Annotated[str, Field(pattern=r"^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$")]
Entrypoint = Annotated[str, Field(pattern=r"^[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*:[A-Za-z_][A-Za-z0-9_]*$")]
Source = Literal["online", "offline"]


class _Spec(BaseModel):
    """Reject ambiguous configuration without reflecting option values in errors."""

    model_config = ConfigDict(extra="forbid", strict=True, hide_input_in_errors=True)


class FactorySpec(_Spec):
    """Describe a factory in an installed package, leaving its options to the owner."""

    entrypoint: Entrypoint
    options: dict[str, Any] = Field(default_factory=dict, repr=False)


class RunnerSpec(FactorySpec):
    """Select an installed suite or the framework's built-in evaluator."""

    name: Name
    entrypoint: Entrypoint = ""

    @model_validator(mode="after")
    def validate_registration(self) -> Self:
        """Keep built-in configuration separate from company runner options."""
        if self.name == BUILTIN_RUNNER:
            if self.model_fields_set != {"name"}:
                raise ValueError("the adk evaluation runner accepts only name")
        elif not self.entrypoint:
            raise ValueError("custom evaluation runner requires a module:function entrypoint")
        return self


class JudgeSpec(_Spec):
    """Map one stable judge name to the implementations approved by the project."""

    default: Name
    implementations: dict[Name, FactorySpec] = Field(min_length=1)

    @model_validator(mode="after")
    def validate_default(self) -> Self:
        """Reject a dangling default even when an override would hide it."""
        if self.default not in self.implementations:
            raise ValueError("unknown default judge implementation")
        return self


class ExporterSpec(FactorySpec):
    """Require explicit permission for each source sent to a destination."""

    name: Name
    sources: list[Source] = Field(min_length=1, max_length=2)

    @model_validator(mode="after")
    def validate_sources(self) -> Self:
        """Keep a source from dispatching the same event twice."""
        if len(set(self.sources)) != len(self.sources):
            raise ValueError("exporter sources must be unique")
        return self


class EvaluationSpec(_Spec):
    """Retain the built-in suite when only judges or exporters are configured."""

    judges: dict[JudgeName, JudgeSpec] = Field(default_factory=dict)
    runners: list[RunnerSpec] = Field(
        default_factory=lambda: [RunnerSpec(name=BUILTIN_RUNNER)], min_length=1
    )
    exporters: list[ExporterSpec] = Field(default_factory=list)

    @model_validator(mode="after")
    def validate_names(self) -> Self:
        """Reject duplicates within each independent component list."""
        for key, items in (("runners", self.runners), ("exporters", self.exporters)):
            if len({item.name for item in items}) != len(items):
                raise ValueError(f"spec.evaluation.{key} requires unique names")
        return self


def read_evaluation(project: Path) -> EvaluationSpec:
    """Read declarations before any package code is allowed to run."""
    config = project / "config.yaml"
    doc = _read_yaml(config, max_bytes=None) if config.exists() or config.is_symlink() else {}
    spec = _mapping(_mapping(doc, str(config)).get("spec", {}), "spec")
    return EvaluationSpec.model_validate(spec.get("evaluation", {}))


def read_runners(project: Path) -> list[RunnerSpec]:
    """Use the same suite selection during discovery and execution."""
    from ._eval_components import components_for

    return components_for(project).runners

"""Validate opt-in skill learning policy for agents and authoring packs."""

from __future__ import annotations

from pathlib import Path
from typing import Literal

from pydantic import BaseModel, ConfigDict, Field, model_validator
from typing_extensions import Self

from .server_config import _mapping, _read_yaml


class SkillPolicy(BaseModel):
    """Require repeated success and at least one independent publication gate."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)
    enabled: bool = True
    requireOutcome: bool = False
    minSuccessfulRuns: int = Field(default=5, ge=2, le=100)
    approval: Literal["required", "automatic"] = "required"
    evaluation: Literal["required", "optional"] = "required"
    scope: Literal["agent", "user", "team", "organization"] = "agent"

    @model_validator(mode="after")
    def _publication_gate(self) -> Self:
        """Never let observations alone publish a skill."""

        if self.approval == "automatic" and self.evaluation == "optional":
            raise ValueError("automatic approval requires evaluation")
        return self


class LearningConfig(BaseModel):
    """Accept a one-line switch or explicit policy with the same defaults."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)
    skills: bool | SkillPolicy

    def policy(self) -> SkillPolicy | None:
        """Keep disabled agents free of extra storage, tools and observers."""

        policy = (
            SkillPolicy(enabled=self.skills)
            if isinstance(self.skills, bool)
            else self.skills
        )
        return policy if policy.enabled else None


def read_skill_policy(root: Path) -> SkillPolicy | None:
    """Resolve learning only from the agent configuration, never request metadata."""

    path = root / "config.yaml"
    if not path.exists():
        return None
    config = _mapping(_read_yaml(path, max_bytes=None), str(path))
    spec = _mapping(config.get("spec", {}), "spec")
    if "learning" not in spec:
        return None
    return LearningConfig.model_validate(spec["learning"]).policy()

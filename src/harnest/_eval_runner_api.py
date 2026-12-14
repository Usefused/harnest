"""Public contracts for evaluation packages, re-exported from harnest.evaluation."""
from __future__ import annotations

from collections.abc import Mapping
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Literal

import httpx

from ._eval_export_api import EvalMetricOutcome


@dataclass(frozen=True, slots=True)
class EvalRunnerContext:
    """One runner's options, agent HTTP client, project inputs, and private report directory."""

    client: httpx.Client
    project_dir: Path
    report_dir: Path
    options: Mapping[str, Any]


@dataclass(frozen=True, slots=True)
class EvalRunnerResult:
    """A verdict, relative report paths and optional outcomes for independent export."""

    status: Literal["passed", "failed", "not_evaluated"]
    artifacts: tuple[str, ...] = ()
    outcomes: tuple[EvalMetricOutcome, ...] = ()

    def __post_init__(self) -> None:
        """Require typed, immutable metric outcomes even if delivery is disabled."""
        if not isinstance(self.outcomes, tuple) or any(
            type(item) is not EvalMetricOutcome for item in self.outcomes
        ):
            raise TypeError("outcomes must be a tuple of EvalMetricOutcome values")

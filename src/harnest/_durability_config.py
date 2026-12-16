"""Define the run recovery options shared by durable agents and graphs."""

from __future__ import annotations

from dataclasses import dataclass, field
import re


@dataclass(frozen=True, kw_only=True)
class RunPolicy:
    """Each durable declaration opts its own runs into checkpointing."""

    _child_path: str = field(default="", init=False, repr=False, compare=False)
    journal_tools: bool = True
    journal_models: bool = False
    retention: str = "7d"
    max_attempts: int = 3
    lease_seconds: int = 30

    def _validate_recovery(self) -> None:
        """Validate before any storage or framework resources are acquired."""
        if type(self.journal_tools) is not bool or type(self.journal_models) is not bool:
            raise TypeError("journal_tools and journal_models must be booleans")
        if type(self.max_attempts) is not int or self.max_attempts < 0:
            raise ValueError("max_attempts must be a nonnegative integer")
        if type(self.lease_seconds) is not int or self.lease_seconds < 1:
            raise ValueError("lease_seconds must be a positive integer")
        if not isinstance(self.retention, str) or not re.fullmatch(r"[1-9][0-9]{0,7}[smhd]", self.retention):
            raise ValueError("retention must be a positive duration ending in s, m, h or d")

    @property
    def seconds(self) -> int:
        """Use one wall-clock retention interval for completed execution records."""
        return int(self.retention[:-1]) * {"s": 1, "m": 60, "h": 3600, "d": 86400}[self.retention[-1]]


DEFAULT_POLICY = RunPolicy(journal_tools=False)
YAML_MIGRATION = (
    "Remove spec.durability from config.yaml. Return the provider from "
    "@lifecycle.storage.durability and declare recoverable work with harnest.durable."
)

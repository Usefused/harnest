"""Asks the project's decision model from any hook or tool.

Build questions with predicate, choice and score, and pass them to decide. The model answers all of them
in one call, and your code decides what to do with the answers.
"""

from __future__ import annotations

from collections.abc import Mapping
from typing import Any, Callable
from dataclasses import dataclass
from datetime import datetime, timezone
from threading import Lock
import inspect

from . import HostError, UnitContext

Question = Mapping[str, Any]


def predicate(name: str, prompt: str) -> Question:
    """Ask a yes/no question. The answer is in "predicate"."""
    return {"kind": "predicate", "name": name.strip(), "prompt": prompt}


def choice(name: str, prompt: str, *choices: str) -> Question:
    """Ask which one of the choices fits. The answer is in "choice"."""
    return {"kind": "choice", "name": name.strip(), "prompt": prompt, "choices": list(choices)}


def score(name: str, prompt: str, min_score: float = 0, max_score: float = 1) -> Question:
    """Ask for a number between min_score and max_score. The answer is in "score"."""
    return {"kind": "score", "name": name.strip(), "prompt": prompt, "min_score": min_score, "max_score": max_score}


async def decide(ctx: UnitContext, input: Any, *questions: Question) -> dict[str, dict[str, Any]]:
    """Ask the decision model questions about input, all in one call. Each answer has the name of its question.

    It needs the model that lifecycle.decision_model connects and nothing else. The model treats input as
    data, so put text from users there and not into a question.
    """
    # The runtime owns the model's connection, which exists only while an agent runs.
    if not isinstance(ctx, UnitContext):
        raise HostError("decide needs the ctx that your hook or tool received", kind="error", op="decision.evaluate")
    reply = await ctx._call_host("decision.evaluate", {"input": input, "questions": [dict(q) for q in questions]})
    return reply["answers"]


@dataclass(frozen=True)
class ThresholdPolicy:
    """Apply an exclusive or inclusive lower score bound."""

    minimum: float
    inclusive: bool = False

    def allows(self, score: float) -> bool:
        """Permit equality only for an inclusive threshold."""
        return score >= self.minimum if self.inclusive else score > self.minimum


@dataclass(frozen=True)
class ChoicePolicy:
    """Resolve canonical choices with an optional fallback."""

    allowed: tuple[str, ...] = ()
    fallback: str = ""

    def resolve(self, choice: str) -> str:
        """Match trimmed choices case-insensitively and preserve their canonical spelling."""
        value = choice.strip()
        # An empty list imposes no restrictions.
        if not self.allowed:
            return value
        for option in self.allowed:
            # Return the exact registered spelling after matching.
            if value.casefold() == option.strip().casefold():
                return option.strip()
        if self.fallback.strip():
            return self.fallback.strip()
        raise ValueError("choice is not permitted")


class DailyBudget:
    """Count judge invocations per UTC day including failed requests."""

    def __init__(self, max_calls: int, now: Callable[[], datetime] = lambda: datetime.now(timezone.utc)):
        """Allow a deterministic clock when testing the UTC boundary."""
        self.max_calls, self.now = max_calls, now
        self._lock = Lock()
        self._day, self._count = None, 0

    def _roll(self) -> None:
        """Reset the counter under the caller's lock when the UTC date changes."""
        today = self.now().astimezone(timezone.utc).date()
        if today != self._day:
            self._day, self._count = today, 0

    def allow(self) -> bool:
        """Reserve one attempt atomically before invoking the judge."""
        with self._lock:
            self._roll()
            # Zero means unlimited, like the Go SDK.
            if self.max_calls > 0 and self._count >= self.max_calls:
                return False
            self._count += 1
            return True

    def remaining(self) -> int:
        """Report available calls, or zero for an unlimited budget."""
        with self._lock:
            self._roll()
            return max(0, self.max_calls - self._count)


class BoundJudge:
    """Bind a provider, a reusable question and an optional daily limit."""

    def __init__(self, provider: Callable[..., Any], template: Question, budget: DailyBudget | None = None):
        """Copy template fields to isolate request overrides."""
        self.provider, self.template, self.budget = provider, dict(template), budget

    async def decide(self, request: Question) -> Any:
        """Apply overrides and invoke a synchronous or asynchronous judge."""
        # Failed calls count against the budget too.
        if self.budget and not self.budget.allow():
            raise RuntimeError("decision daily budget exceeded")
        merged = dict(self.template)
        for key, value in request.items():
            # Empty optional overrides retain the template's defaults.
            if value is None or (key in ("name", "kind", "prompt", "choices") and not value):
                continue
            merged[key] = value
        result = self.provider(merged)
        # Sync judges need no event-loop wrapper.
        return await result if inspect.isawaitable(result) else result

    async def evaluate(self, input: Any) -> Any:
        """Evaluate one input using the bound question."""
        return await self.decide({"input": input})

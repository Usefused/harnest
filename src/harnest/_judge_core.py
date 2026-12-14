"""Execute reusable Python checks and normalize their public judgments."""

from __future__ import annotations

import asyncio
from collections.abc import Awaitable, Callable, Mapping
from dataclasses import dataclass, field
import inspect
from typing import Any, Generic, Protocol, TypeVar, overload

from .decision_types import DecisionTimeoutError, finite, identifier, probability

T = TypeVar("T")
Numeric = TypeVar("Numeric", bound=float | None)
State = Mapping[str, Any]
Check = Callable[[State], T | Awaitable[T]]


class JudgeError(RuntimeError):
    """A check could not run or returned an invalid judgment."""


class _JudgeTimeout(JudgeError, TimeoutError):
    """Keep timeouts distinguishable to scoring workers and catchable by routes."""


@dataclass(frozen=True, slots=True)
class Judgment(Generic[T]):
    """A native routing value and optional unit-interval score and confidence."""

    value: T = field(repr=False)
    score: float | None = None
    confidence: float | None = None

    def __post_init__(self) -> None:
        """Validate the two independent scales without inferring one from the other."""
        for number in (self.score, self.confidence):
            if number is not None:
                probability(number)


def _normalize(value: Any) -> Judgment[Any]:
    """Keep explicit labels, numeric results and abstentions distinct."""
    if isinstance(value, Judgment):
        return value
    if value is None:
        return Judgment(None)
    if not isinstance(value, bool):
        probability(value)
    return Judgment(value, float(value))


async def call(function: Callable[..., Any], value: Any) -> Any:
    """Keep sync work off the event loop and await async callable objects too."""
    if inspect.iscoroutinefunction(function):
        return await function(value)
    result = await asyncio.to_thread(function, value)
    return await result if inspect.isawaitable(result) else result


def validate_timeout(timeout: float) -> None:
    """Require finite positive deadlines even for direct calls."""
    finite(timeout, minimum=0)
    if timeout == 0:
        raise ValueError("judge timeout must be positive")


@dataclass(frozen=True, slots=True)
class BoundJudge(Generic[T]):
    """One named check shared by routes, live metrics and offline suites."""

    name: str
    _check: Check[Any] = field(repr=False)
    version: str = "1"
    metered: bool = True
    timeout_seconds: float = 10
    scorable: bool = True

    def __post_init__(self) -> None:
        """Validate declarations before a consumer reserves any budget."""
        identifier(self.name)
        identifier(self.version)
        validate_timeout(self.timeout_seconds)
        if not callable(self._check):
            raise TypeError("judge requires a callable")
        if not isinstance(self.metered, bool) or not isinstance(self.scorable, bool):
            raise TypeError("judge flags must be booleans")

    async def evaluate(self, state: State) -> Judgment[T]:
        """Run once, preserving cancellation and keeping private errors out of routes."""
        if not isinstance(state, Mapping):
            raise TypeError("judge state must be a mapping")
        try:
            result = await asyncio.wait_for(call(self._check, dict(state)), self.timeout_seconds)
            return _normalize(result)
        except (TimeoutError, DecisionTimeoutError):
            raise _JudgeTimeout("judge timed out") from None
        except Exception:
            raise JudgeError("judge evaluation failed") from None

    async def score(self, state: State) -> float | None:
        """Evaluate once and return the normalized score, or None for abstention."""
        if not self.scorable:
            raise ValueError("choice scoring requires an expected option")
        return (await self.evaluate(state)).score


class JudgeDecorator(Protocol):
    """Preserve the native value type across decorator use."""

    @overload
    def __call__(self, check: Check[Judgment[T]], /) -> BoundJudge[T]: ...

    @overload
    def __call__(self, check: Check[Numeric], /) -> BoundJudge[Numeric]: ...

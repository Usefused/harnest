"""Helpers for any feature's scenarios."""

from __future__ import annotations

from collections.abc import Callable
import functools
from typing import Any
import unittest


def known_bug(reason: str, framework: str | None = None) -> Callable[[Callable[..., None]], Callable[..., None]]:
    """Keep a scenario that the product does not pass yet.

    It is reported as skipped with the reason. Once the product passes, it fails, so the
    mark cannot outlive the bug.
    """

    def mark(scenario: Callable[..., None]) -> Callable[..., None]:
        @functools.wraps(scenario)
        def run(test: Any) -> None:
            if framework not in (None, test.framework):
                return scenario(test)
            try:
                scenario(test)
            except AssertionError as error:
                detail = str(error).splitlines()[0]
                raise unittest.SkipTest(f"known bug: {reason} [{detail}]") from None
            test.fail(f"this works now, so remove known_bug: {reason}")

        return run

    return mark

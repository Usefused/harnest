"""Offline compile-mode state shared between compiler and runtime modules."""

from __future__ import annotations

from collections.abc import Iterator
from contextlib import contextmanager
from contextvars import ContextVar
import os

_COMPILING: ContextVar[bool] = ContextVar("harnest_compiling", default=False)


def is_compiling() -> bool:
    """Report whether Harnest is executing an offline artifact compile pass.

    Returns ``True`` during ``harnest compile`` / ``compile_artifact`` while
    authored modules and models are imported and lowered, and ``False`` during
    runtime loading, serving, and test execution.
    """

    # Honor both the task-local ContextVar and the process environment sentinel
    # so offline compilation is visible across worker threads and subprocesses.
    return _COMPILING.get() or os.environ.get("HARNEST_COMPILING") == "1"


@contextmanager
def _compile_scope() -> Iterator[None]:
    """Activate offline compile mode and restore exact prior state on exit."""

    token = _COMPILING.set(True)
    previous = os.environ.get("HARNEST_COMPILING")
    os.environ["HARNEST_COMPILING"] = "1"
    try:
        yield
    finally:
        _COMPILING.reset(token)
        # Restore either the exact previous value or absence so subsequent
        # runtime loads in the same interpreter never inherit compile mode.
        if previous is None:
            os.environ.pop("HARNEST_COMPILING", None)
        else:
            os.environ["HARNEST_COMPILING"] = previous


__all__ = ["_COMPILING", "_compile_scope", "is_compiling"]

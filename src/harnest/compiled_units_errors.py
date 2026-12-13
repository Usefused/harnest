"""Errors raised when a compiled unit fails, times out, or breaks the protocol."""

from __future__ import annotations


class CompiledUnitError(RuntimeError):
    """A compiled unit failed, crashed, timed out, or broke the protocol."""


class CompiledUnitTimeout(CompiledUnitError):
    """A compiled unit call exceeded its time limit."""


__all__ = ["CompiledUnitError", "CompiledUnitTimeout"]

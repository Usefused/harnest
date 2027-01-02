"""Builds a real company CLI for the pack tests."""

from __future__ import annotations

import functools
import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

QUESTION = "please use my secret code"
CLEAN_QUESTION = "please use my [removed] code"


def skip(reason: str) -> unittest.SkipTest:
    """Skip on a developer's computer. The full checks set HARNEST_REQUIRE_PARITY and must run everything."""
    if os.environ.get("HARNEST_REQUIRE_PARITY"):
        raise AssertionError(reason)
    return unittest.SkipTest(reason)


@functools.lru_cache(maxsize=1)
def company_cli() -> str:
    """Compile the original agent in pack_fixture once, with the harnest command on PATH."""
    harnest = os.environ.get("HARNEST_BINARY") or shutil.which("harnest")
    if not harnest:
        raise skip("the harnest command is not on PATH")
    target = Path(tempfile.mkdtemp(prefix="harnest-pack-test-")) / "acme"
    fixture = Path(__file__).parent / "pack_fixture"
    subprocess.run([harnest, "compile", str(fixture), "--output", str(target)], check=True, capture_output=True, text=True)
    return str(target)

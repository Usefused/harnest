"""Separate compiler assets before sealing a runtime and report the installed version."""

import importlib.metadata
import json
from pathlib import Path
import sys

packages, compiler = map(Path, sys.argv[1:])
sys.path.insert(0, str(packages))
# Older wheels without compiled units keep their original layout.
if (packages / "harnest" / "_unit_sdk").is_dir():
    from harnest.compiled_units import stage_compiler_sdks

    stage_compiler_sdks(compiler)
print(json.dumps(importlib.metadata.version("harnest")))

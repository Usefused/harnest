"""Load extension sources under their wheel identity for offline contract tests."""

from importlib import import_module
from pathlib import Path
import sys
from types import ModuleType

ROOT = Path(__file__).resolve().parents[2] / "official-extensions"


def extension_module(name: str, module: str = "extension") -> ModuleType:
    """Make source imports match a standalone wheel without activating an agent."""
    package = f"harnest_extension_{name}"
    if package not in sys.modules:
        source = ModuleType(package)
        source.__path__ = [str(ROOT / name)]
        sys.modules[package] = source
    return import_module(f"{package}.{module}")

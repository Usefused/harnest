"""Framework adapters: one package per supported agent framework.

Each adapter ships a ``framework.json`` with its metadata. Harnest's defaults
are listed in ``frameworks.json``; other distributions add adapters through the
``harnest.frameworks`` entry-point group (see ``registry.py``).
:func:`get_framework` returns the adapter that implements
:class:`FrameworkAdapter` for one framework. Shared Harnest code calls adapter
hooks instead of branching on framework names.

To add a framework, start with the module docstring of ``base.py``: it lists
every hook, when Harnest calls it, and the steps to register a new adapter.
``adk/adapter.py`` and ``langgraph/adapter.py`` are complete examples.
"""

from .base import (
    AdvancedTarget,
    AdvancedTargetError,
    Capability,
    FrameworkAdapter,
    FrameworkConventionError,
    FrameworkDependencyError,
    FrameworkMetadata,
    FrameworkName,
    RuntimeSessions,
    UnknownFrameworkError,
    UnsupportedFrameworkFeature,
)
from .registry import (
    DEFAULT_FRAMEWORK,
    default_framework,
    framework_metadata,
    framework_names,
    get_framework,
    require_framework,
    shared_runtime_requirements,
)

__all__ = [
    "AdvancedTarget",
    "AdvancedTargetError",
    "Capability",
    "FrameworkAdapter",
    "FrameworkConventionError",
    "FrameworkDependencyError",
    "FrameworkMetadata",
    "FrameworkName",
    "RuntimeSessions",
    "UnknownFrameworkError",
    "UnsupportedFrameworkFeature",
    "DEFAULT_FRAMEWORK",
    "default_framework",
    "framework_metadata",
    "framework_names",
    "get_framework",
    "require_framework",
    "shared_runtime_requirements",
]

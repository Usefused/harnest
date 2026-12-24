"""Unified Fused Harnest Python SDK: native authoring, embedded Runtime, and sidecar governance.

Optional framework governance submodules (`harnest.adk`, `harnest.langgraph`) are lazy-loaded
only when explicitly imported so core `harnest` keeps zero third-party dependencies.
"""

from __future__ import annotations

from typing import Any

from unit import (
    Agent,
    AssetsProxy,
    BuiltinStep,
    Credential,
    CredentialsProxy,
    END,
    Graph,
    HostError,
    JournalProxy,
    LIFECYCLE_PHASES,
    MCPHandle,
    MemoryProxy,
    Model,
    REDACTED_CREDENTIAL_VALUE,
    RetryableError,
    START,
    SkillsProxy,
    StateProxy,
    Suspension,
    TasksProxy,
    UIProxy,
    UnitContext,
    UnitDefinition,
    build_app_description,
    capture_workflow,
    cron,
    decide_skill,
    draft_skill,
    hook,
    lifecycle,
    register_decision_model,
    register_skills_improvement,
    register_small_model,
    reset_app_registry,
    retryable,
    same_tool_sequence,
    save_proposal,
    serve_protocol,
    task,
    tool,
)

from .governance import (
    ApprovalHandler,
    ApprovalRequest,
    ApprovalRequiredError,
    GovernanceCore,
    PolicyDeniedError,
)
from .runtime import RunResult, Runtime, govern
from .sidecar import SidecarClient, SidecarError, resolve_sidecar_binary


def __getattr__(name: str) -> Any:
    """Lazy-load optional pack.py helpers so native-only bundles without pack.py import cleanly."""
    if name in ("GovernancePack", "Pack", "PackContext"):
        from . import pack as _pack_mod

        return getattr(_pack_mod, name)
    raise AttributeError(f"module {__name__!r} has no attribute {name!r}")

__all__ = [
    "Agent",
    "ApprovalHandler",
    "ApprovalRequest",
    "ApprovalRequiredError",
    "AssetsProxy",
    "BuiltinStep",
    "Credential",
    "CredentialsProxy",
    "END",
    "GovernanceCore",
    "GovernancePack",
    "Graph",
    "HostError",
    "JournalProxy",
    "LIFECYCLE_PHASES",
    "MCPHandle",
    "MemoryProxy",
    "Model",
    "Pack",
    "PackContext",
    "PolicyDeniedError",
    "REDACTED_CREDENTIAL_VALUE",
    "RetryableError",
    "RunResult",
    "Runtime",
    "START",
    "SidecarClient",
    "SidecarError",
    "SkillsProxy",
    "StateProxy",
    "Suspension",
    "TasksProxy",
    "UIProxy",
    "UnitContext",
    "UnitDefinition",
    "build_app_description",
    "capture_workflow",
    "cron",
    "decide_skill",
    "draft_skill",
    "govern",
    "hook",
    "lifecycle",
    "register_decision_model",
    "register_skills_improvement",
    "register_small_model",
    "reset_app_registry",
    "resolve_sidecar_binary",
    "retryable",
    "same_tool_sequence",
    "save_proposal",
    "serve_protocol",
    "task",
    "tool",
]

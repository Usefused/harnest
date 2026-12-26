"""The Harnest Python SDK: write agents, run them in your app, and add a company's pack to ADK and LangGraph apps.

`harnest.adk` and `harnest.langgraph` load only when used, so `harnest` itself needs no other packages.
"""

from __future__ import annotations

from typing import Any

from unit import (
    END,
    LIFECYCLE_PHASES,
    REDACTED_CREDENTIAL_VALUE,
    START,
    Agent,
    AssetsProxy,
    Credential,
    CredentialsProxy,
    CronProxy,
    Graph,
    HostError,
    JournalProxy,
    MCPHandle,
    MemoryProxy,
    Model,
    RetryableError,
    SkillsProxy,
    StateProxy,
    Suspension,
    TaskHandle,
    TasksProxy,
    UIProxy,
    UnitContext,
    UnitDefinition,
    build_app_description,
    cron,
    hook,
    lifecycle,
    reset_app_registry,
    retryable,
    serve_protocol,
    task,
    tool,
)

from unit.decisions import choice, decide, predicate, score
from unit.features import (
    capture_workflow,
    decide_skill,
    draft_skill,
    same_tool_sequence,
    every_turns,
    extract_memory,
    judge_run,
    near_context_limit,
    record_scores,
    register_compaction,
    register_decision_model,
    register_evals_improvement,
    register_memory,
    register_skills_improvement,
    register_small_model,
    release_skill,
    sample_runs,
    save_proposal,
    summarize_history,
)

from .governance import (
    ApprovalHandler,
    ApprovalRequest,
    ApprovalRequiredError,
    GovernanceCore,
    PolicyDeniedError,
)
from .runtime import RunResult, Runtime, govern, run_governed
from .sidecar import SidecarClient, SidecarError, resolve_sidecar_binary


from unit.app import register_provider, configure_app, register_factory, run_factory_phase, run_all_factory_phases
from unit.decisions import BoundJudge, DailyBudget, ChoicePolicy, ThresholdPolicy
from unit.portable import TokenPolicy, OutputPolicy, SkillSelection, Retry, Compaction, ProviderKind, RuntimeOptions, FeedbackConfig

__all__ = [
    "choice",
    "decide",
    "predicate",
    "score",
    "Agent",
    "ApprovalHandler",
    "ApprovalRequest",
    "ApprovalRequiredError",
    "AssetsProxy",
    "Credential",
    "CredentialsProxy",
    "CronProxy",
    "END",
    "GovernanceCore",
    "Graph",
    "HostError",
    "JournalProxy",
    "LIFECYCLE_PHASES",
    "MCPHandle",
    "MemoryProxy",
    "Model",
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
    "TaskHandle",
    "TasksProxy",
    "UIProxy",
    "UnitContext",
    "UnitDefinition",
    "build_app_description",
    "register_factory", "run_factory_phase", "run_all_factory_phases", "BoundJudge", "DailyBudget", "ChoicePolicy", "ThresholdPolicy",
    "configure_app", "register_provider", "TokenPolicy", "OutputPolicy", "SkillSelection", "Retry", "Compaction", "ProviderKind", "RuntimeOptions", "FeedbackConfig",
    "cron",
    "govern",
    "run_governed",
    "hook",
    "lifecycle",
    "reset_app_registry",
    "resolve_sidecar_binary",
    "retryable",
    "serve_protocol",
    "task",
    "tool",
]

# Lifecycle features and Harnest's version of each of their steps.
__all__ += [
    "capture_workflow",
    "decide_skill",
    "draft_skill",
    "same_tool_sequence",
    "every_turns",
    "extract_memory",
    "judge_run",
    "near_context_limit",
    "record_scores",
    "register_compaction",
    "register_decision_model",
    "register_evals_improvement",
    "register_memory",
    "register_skills_improvement",
    "register_small_model",
    "sample_runs",
    "release_skill",
    "save_proposal",
    "summarize_history",
]

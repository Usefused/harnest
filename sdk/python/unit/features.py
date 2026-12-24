"""Lifecycle features for Python projects: memory, compaction, online evals and learning skills from workflows.

Every step of a feature is a function. Leave a step out to use Harnest's version, replace it with
your own, or wrap Harnest's version by awaiting it inside your own function.
"""

from __future__ import annotations

from collections.abc import Awaitable, Callable, Mapping
from typing import Any

from . import HostError, UnitContext, hook
from .app import Model, _register_callable_unit, get_app_registry

Step = Callable[[UnitContext, Any], Any]


def _builtin(step: str, name: str, options: Mapping[str, Any] | None = None) -> Callable[[UnitContext, Any], Awaitable[Any]]:
    """Create Harnest's version of a step. Calling it from another step runs it in the Harnest runtime."""
    chosen = dict(options or {})

    async def run(ctx: UnitContext, value: Any) -> Any:
        # The runtime owns the models and stores that the step needs.
        if not isinstance(ctx, UnitContext):
            raise HostError(f"{name} needs the ctx that your step received", kind="error", op="step.run")
        args: dict[str, Any] = {"step": step, "input": value}
        if chosen:
            args["with"] = chosen
        return await ctx._call_host("step.run", args)

    run.__name__ = name
    # The compiler reads this marker and never calls into Python for an unchanged step.
    run.harnest_step = {"builtin": name, **({"with": chosen} if chosen else {})}  # type: ignore[attr-defined]
    return run


def every_turns(turns: int) -> Step:
    """Store memory after this many user messages, and when a conversation goes idle."""
    return _builtin("memory.when", "every_turns", {"turns": turns})


def near_context_limit(ratio: float) -> Step:
    """Shorten a conversation once it fills this part of the context, such as 0.8."""
    return _builtin("compaction.when", "near_context_limit", {"ratio": ratio})


def sample_runs(rate: float) -> Step:
    """Score this part of all finished runs, such as 0.1 for one in ten."""
    return _builtin("evals_improvement.select", "sample_runs", {"rate": rate})


# Ask the small model for the captured details and an updated summary.
extract_memory = _builtin("memory.extract", "extract_memory")
# Write a snapshot to Harnest's memory store for the user of the current run.
save_memory = _builtin("memory.save", "save_memory")
# Read the newest details about the user of the current run.
load_memory = _builtin("memory.load", "load_memory")
# Ask the small model to update the summary with older messages.
summarize_history = _builtin("compaction.summarize", "summarize_history")
# Ask the decision model every check in one call.
judge_run = _builtin("evals_improvement.judge", "judge_run")
# Store the scores and send them to the evaluation exporter, when there is one.
record_scores = _builtin("evals_improvement.on_result", "record_scores")
# Ask the decision model which known group of runs does the same job.
match_workflow = _builtin("skills_improvement.match", "match_workflow")
# Ask the small model to write a skill for a repeated workflow.
draft_skill = _builtin("skills_improvement.draft", "draft_skill")
# Store a draft until a person approves it.
save_proposal = _builtin("skills_improvement.on_proposal", "save_proposal")


def register_small_model(model: Model) -> None:
    """Connect the model that writes summaries, memory and skill drafts."""
    _register_role("small", model)


def register_decision_model(model: Model) -> None:
    """Connect the model that answers yes/no and choice questions about finished runs."""
    _register_role("decision", model)


def _register_role(role: str, model: Model) -> None:
    """Remember a background model, which must name its own connection."""
    roles = get_app_registry().model_roles
    if role in roles:
        raise ValueError(f"the {role} model is registered more than once")
    # Falling back to the agent's variables would send background work to the agent's model.
    if not (model.authored["model"] or model.authored["modelEnv"]):
        raise ValueError(f"the {role} model needs model or model_env")
    roles[role] = model


def register_memory(
    *,
    capture: Mapping[str, str] | None = None,
    idle_minutes: float | None = None,
    max_bytes: int | None = None,
    when: Step | None = None,
    extract: Step | None = None,
    save: Step | None = None,
    load: Step | None = None,
) -> None:
    """Remember details about each signed-in user. capture names each kind of detail and describes it."""
    _register_feature(
        "memory",
        {"capture": capture, "idleMinutes": idle_minutes, "maxBytes": max_bytes},
        {
            "when": when or every_turns(10),
            "extract": extract or extract_memory,
            "save": save or save_memory,
            "load": load or load_memory,
        },
    )


def register_compaction(
    *, keep_messages: int | None = None, when: Step | None = None, summarize: Step | None = None
) -> None:
    """Shorten long conversations with a saved summary. The full conversation stays stored."""
    _register_feature(
        "compaction",
        {"keepMessages": keep_messages},
        {"when": when or near_context_limit(0.8), "summarize": summarize or summarize_history},
    )


def register_evals_improvement(
    *,
    checks: Mapping[str, str] | None = None,
    select: Step | None = None,
    judge: Step | None = None,
    on_result: Step | None = None,
) -> None:
    """Score finished runs in the background. checks names each yes/no question about a run."""
    _register_feature(
        "evals_improvement",
        {"checks": checks},
        {"select": select or sample_runs(0.1), "judge": judge or judge_run, "on_result": on_result or record_scores},
    )


def register_skills_improvement(
    *,
    similar_runs: int | None = None,
    match: Step | None = None,
    draft: Step | None = None,
    on_proposal: Step | None = None,
) -> None:
    """Turn workflows that the agent repeats into skill drafts. A person always approves them."""
    _register_feature(
        "skills_improvement",
        {"similarRuns": similar_runs},
        {
            "match": match or match_workflow,
            "draft": draft or draft_skill,
            "on_proposal": on_proposal or save_proposal,
        },
    )


def _register_feature(name: str, settings: Mapping[str, Any], steps: Mapping[str, Step]) -> None:
    """Describe a feature for the compiler and register a unit for every replaced step."""
    registry = get_app_registry()
    # Two files that both turn on a feature would silently replace each other.
    if name in registry.features:
        raise ValueError(f"{name} is registered more than once")
    spec: dict[str, Any] = {"steps": {step: _describe_step(name, step, fn) for step, fn in steps.items()}}
    chosen = {key: dict(value) if isinstance(value, Mapping) else value for key, value in settings.items() if value is not None}
    if chosen:
        spec["settings"] = chosen
    registry.features[name] = spec


def _describe_step(feature: str, step: str, fn: Step) -> dict[str, Any]:
    """Return the builtin behind fn, or register fn as the unit that runs the step."""
    builtin = getattr(fn, "harnest_step", None)
    if builtin is not None:
        return dict(builtin)
    # The name comes from the step, so files may reuse function names.
    unit = f"{feature}_{step}"
    if unit in get_app_registry().units:
        raise ValueError(f"hook {unit!r} has the name of a lifecycle step")
    _register_callable_unit(
        hook(fn, name=unit, description=f"Runs {feature}.{step}."), expected_kind="hook"
    )
    return {"unit": unit}

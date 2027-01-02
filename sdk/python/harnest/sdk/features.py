"""Lifecycle features for Python projects: memory, compaction, online evals and learning skills from workflows.

Every step of a feature is a function. Leave a step out to use Harnest's version, replace it with
your own, or wrap Harnest's version by awaiting it inside your own function. A step can also be the
name of a hook in another lifecycle file, written in any language.
"""

from __future__ import annotations

from collections.abc import Awaitable, Callable, Mapping
from typing import Any

from . import HostError, UnitContext, UnitDefinition, hook
from .app import Model, _register_callable_unit, get_app_registry

Step = Callable[[UnitContext, Any], Any] | UnitDefinition | str


def _builtin(
    step: str, name: str, options: Mapping[str, Any] | None = None, *, one_of_many: bool = False
) -> Callable[[UnitContext, Any], Awaitable[Any]]:
    """Create Harnest's version of a step. Calling it from another step runs it in the Harnest runtime."""
    chosen = dict(options or {})

    async def run(ctx: UnitContext, value: Any) -> Any:
        # The runtime owns the models and stores that the step needs.
        if not isinstance(ctx, UnitContext):
            raise HostError(f"{name} needs the ctx that your step received", kind="error", op="step.run")
        args: dict[str, Any] = {"step": step, "input": value}
        # Only a step with several Harnest versions has to say which one it means.
        if one_of_many:
            args["builtin"] = name
        if chosen:
            args["with"] = chosen
        return await ctx._call_host("step.run", args)

    run.__name__ = name
    # The compiler reads this marker and never calls into Python for an unchanged step.
    run.harnest_step = {"builtin": name, **({"with": chosen} if chosen else {})}  # type: ignore[attr-defined]
    return run


def every_turns(turns: int) -> Step:
    """Look for memories after this many user messages, and when a conversation goes idle."""
    return _builtin("memory.when", "every_turns", {"turns": turns})


def near_context_limit(ratio: float) -> Step:
    """Shorten a conversation once it fills this part of the context, such as 0.8."""
    return _builtin("compaction.when", "near_context_limit", {"ratio": ratio})


def decide_skill(runs: int = 5) -> Step:
    """Ask the decision model which runs are alike and whether they are worth a skill after this many of them."""
    return _builtin("skills_improvement.decide", "decide_skill", {"runs": runs}, one_of_many=True)


def same_tool_sequence(runs: int = 5) -> Step:
    """Group runs that used the same tools in the same order. This needs no decision model."""
    return _builtin("skills_improvement.decide", "same_tool_sequence", {"runs": runs}, one_of_many=True)


def sample_runs(rate: float) -> Step:
    """Score this part of all finished runs, such as 0.1 for one in ten."""
    return _builtin("evals_improvement.select", "sample_runs", {"rate": rate})


# Ask the small model for the captured details and an updated summary.
extract_memory = _builtin("memory.extract", "extract_memory")
# Ask the small model to update the summary with older messages.
summarize_history = _builtin("compaction.summarize", "summarize_history")
# Ask the decision model every check in one call.
judge_run = _builtin("evals_improvement.judge", "judge_run")
# Store the scores and send them to the evaluation exporter, when there is one.
record_scores = _builtin("evals_improvement.on_result", "record_scores")
# Keep completed runs that used at least two tools, all of which worked.
capture_workflow = _builtin("skills_improvement.capture", "capture_workflow")
# Ask the small model to write the skill, without details of individual users.
draft_skill = _builtin("skills_improvement.draft", "draft_skill")
# Store the draft in the project's database, withheld from the agent until a person releases it.
save_proposal = _builtin("skills_improvement.on_proposal", "save_proposal", one_of_many=True)
# Store the draft and give it to the agent from the next turn, without waiting for a person.
release_skill = _builtin("skills_improvement.on_proposal", "release_skill", one_of_many=True)


def _register_small_model(model: Model) -> None:
    """Connect the model that finds what to remember, and writes summaries and skill drafts."""
    _register_role("small", model)


def _register_decision_model(model: Model) -> None:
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


def _register_memory(
    *,
    capture: Mapping[str, str] | None = None,
    idle_minutes: float | None = None,
    max_bytes: int | None = None,
    when: Step | None = None,
    extract: Step | None = None,
    save: Step | None = None,
    load: Step | None = None,
) -> None:
    """Connect the project's own memory. Harnest stores nothing, and either hook may be left out.

    capture names each kind of detail and describes it for the small model, which looks for nothing
    else. It is required with save, unless extract is your own function.

    extract finds the details to save. Await extract_memory inside your own function to judge or change
    what the small model found before save receives it.

    save is the output hook: it receives what was found. A retry sends the same snapshot again, so
    write by its id. Without save, conversations are never read for memory.

    load is the input hook: return what the agent should know about the user, as text or any JSON
    value. It runs before each answer, and before extract so that known details are not found again.
    """
    _register_feature(
        "memory",
        {"capture": capture or None, "idleMinutes": idle_minutes, "maxBytes": max_bytes},
        {"when": when or every_turns(10), "extract": extract or extract_memory, "save": save, "load": load},
    )


def _register_compaction(
    *, keep_messages: int | None = None, when: Step | None = None, summarize: Step | None = None
) -> None:
    """Shorten long conversations with a saved summary. The full conversation stays stored."""
    _register_feature(
        "compaction",
        {"keepMessages": keep_messages},
        {"when": when or near_context_limit(0.8), "summarize": summarize or summarize_history},
    )


def _register_evals_improvement(
    *,
    checks: Mapping[str, str] | None = None,
    pass_score: float | None = None,
    daily_limit: int | None = None,
    version: str | None = None,
    select: Step | None = None,
    judge: Step | None = None,
    on_result: Step | None = None,
) -> None:
    """Score finished runs in the background. checks names each yes/no question about a run.

    judge is the project's evaluator. It also scores every case of `harnest test --evals`, where a
    score below pass_score (0.5 by default) fails the case.

    daily_limit is the most evaluator calls for live runs in one day (UTC). Runs beyond it are stored
    without scores, with the reason. version is stored with every score: raise it when your own
    evaluator changes. Without it, the version follows the question, the model and Harnest's instructions.
    """
    _register_feature(
        "evals_improvement",
        {"checks": checks, "passScore": pass_score, "dailyLimit": daily_limit, "version": version},
        {"select": select or sample_runs(0.1), "judge": judge or judge_run, "on_result": on_result or record_scores},
    )


def _register_skills_improvement(
    *,
    capture: Step | None = None,
    decide: Step | None = None,
    draft: Step | None = None,
    on_proposal: Step | None = None,
    scope: str = "agent",
) -> None:
    """Turn workflows that the agent repeats into skill drafts.

    capture picks which runs count. It may add "facts" to the workflow, up to 2000 bytes of JSON, which are
    stored with the run. decide gets them for this run and for the latest 20 runs of every group, so it can
    create a skill for any reason of your own.

    on_proposal decides what happens to a finished draft. save_proposal, the default, withholds it until
    a person releases it. release_skill gives it to the agent at once. Await either one inside your own
    function to release only what your rule allows.

    scope is "agent" to share skills with everyone, or "user" to keep those of each signed-in user separate.
    """
    _register_feature(
        "skills_improvement",
        # The default stays implicit so every SDK compiles the same project to the same document.
        {"scope": scope if scope != "agent" else None},
        {
            "capture": capture or capture_workflow,
            "decide": decide or decide_skill(),
            "draft": draft or draft_skill,
            "on_proposal": on_proposal or save_proposal,
        },
    )


def _register_feature(name: str, settings: Mapping[str, Any], steps: Mapping[str, Step | None]) -> None:
    """Describe a feature for the compiler and register a unit for every replaced step."""
    registry = get_app_registry()
    # Two files that both turn on a feature would silently replace each other.
    if name in registry.features:
        raise ValueError(f"{name} is registered more than once")
    # Harnest has no version of a step that is None, so it stays off until the project connects a function.
    connected = {step: fn for step, fn in steps.items() if fn is not None}
    spec: dict[str, Any] = {"steps": {step: _describe_step(name, step, fn) for step, fn in connected.items()}}
    chosen = {key: dict(value) if isinstance(value, Mapping) else value for key, value in settings.items() if value is not None}
    if chosen:
        spec["settings"] = chosen
    registry.features[name] = spec


def _describe_step(feature: str, step: str, fn: Step) -> dict[str, Any]:
    """Return the builtin behind fn, or register fn as the unit that runs the step."""
    # A name points at a hook in another file, which may use another language.
    if isinstance(fn, str):
        return {"unit": fn.strip()}
    if isinstance(fn, UnitDefinition):
        return {"unit": fn.name}
    if not callable(fn):
        raise TypeError(f"{feature}.{step} must be a function or the name of a hook")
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

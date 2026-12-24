"""Skills improvement and background models: replaceable steps that compile to the same IR from every language."""

from __future__ import annotations

from collections.abc import Callable
from typing import Any

from . import UnitContext, UnitDefinition, hook
from .app import Model, get_app_registry

_FEATURE = "skills_improvement"


class BuiltinStep:
    """Harnest's version of a step. Pass it to a register function, or await it inside your own step."""

    def __init__(self, step: str, builtin: str, options: dict[str, Any] | None = None) -> None:
        self.step = step
        self.builtin = builtin
        self.options = options

    async def __call__(self, ctx: UnitContext, value: Any) -> Any:
        """Run the built-in on value and return its plain result."""
        return await ctx.run_step(f"{_FEATURE}.{self.step}", value, builtin=self.builtin, options=self.options)

    def to_ir(self) -> dict[str, Any]:
        """Serialize this choice for the feature's steps."""
        return {"builtin": self.builtin, **({"with": self.options} if self.options else {})}


capture_workflow = BuiltinStep("capture", "capture_workflow")
"""Keep completed runs that used at least two tools, all of which worked."""

draft_skill = BuiltinStep("draft", "draft_skill")
"""Ask the small model to write the skill, without details of individual users."""

save_proposal = BuiltinStep("on_proposal", "save_proposal")
"""Store the draft for `harnest skills learning approve`."""


def decide_skill(runs: int = 5) -> BuiltinStep:
    """Ask the decision model which runs are alike and whether they are worth a skill after this many of them."""
    return BuiltinStep("decide", "decide_skill", {"runs": runs})


def same_tool_sequence(runs: int = 5) -> BuiltinStep:
    """Group runs that used the same tools in the same order. This needs no decision model."""
    return BuiltinStep("decide", "same_tool_sequence", {"runs": runs})


def register_small_model(model: Model) -> None:
    """Set the connection used to write text in the background, such as skill drafts."""
    _register_role("small", model)


def register_decision_model(model: Model) -> None:
    """Set the connection used to judge and choose in the background."""
    _register_role("decision", model)


def _register_role(role: str, model: Model) -> None:
    """Link a role to a model that has its own name, so it never replaces the agent's model."""
    if model.name == "default":
        raise ValueError(f"give the {role} model its own name, such as Model({role!r}, ...)")
    get_app_registry().model_roles[role] = model.name


def register_skills_improvement(
    *,
    capture: Any = capture_workflow,
    decide: Any = None,
    draft: Any = draft_skill,
    on_proposal: Any = save_proposal,
    approval: str = "person",
) -> None:
    """Turn repeated workflows into skill proposals.

    Each step is a Harnest built-in, your own function taking (ctx, value), or the name of a hook in another
    lifecycle file. approval is "person", "evaluated" or "automatic".
    """
    registry = get_app_registry()
    # Two owners for one step would make the result depend on file order.
    if _FEATURE in registry.features:
        raise ValueError(f"{_FEATURE} is registered more than once in lifecycle/; keep one file")
    steps = {"capture": capture, "decide": decide or decide_skill(), "draft": draft, "on_proposal": on_proposal}
    spec: dict[str, Any] = {"steps": {name: _step_to_ir(name, choice) for name, choice in steps.items()}}
    # The default stays implicit so every SDK compiles the same project to the same document.
    if approval != "person":
        spec["settings"] = {"approval": approval}
    registry.features[_FEATURE] = spec


def _step_to_ir(step: str, choice: BuiltinStep | UnitDefinition | Callable[..., Any] | str) -> dict[str, Any]:
    """Resolve one step, registering a function under the step's own name."""
    if isinstance(choice, BuiltinStep):
        # A built-in in the wrong slot would fail much later, with a less helpful message.
        if choice.step != step:
            raise ValueError(f"{choice.builtin} does the {choice.step} step, not {step}")
        return choice.to_ir()
    if isinstance(choice, str):
        return {"unit": choice.strip()}
    from .loader import _unwrap_unit_handlers

    name = f"{_FEATURE}_{step}"
    if isinstance(choice, UnitDefinition):
        return {"unit": choice.name}
    if not callable(choice):
        raise TypeError(f"{step} must be a built-in, a function, or a hook name, got {type(choice).__name__}")
    get_app_registry().units[name] = _unwrap_unit_handlers(
        hook(choice, name=name, description=f"Does the {name.replace('_', ' ')} step.")
    )
    return {"unit": name}

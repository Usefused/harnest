"""Tests what the background registrations write into the app description."""

import asyncio
import unittest

from unit import (
    Agent,
    Model,
    build_app_description,
    capture_workflow,
    decide_skill,
    register_skills_improvement,
    register_small_model,
    reset_app_registry,
    same_tool_sequence,
)
from unit.app import get_app_registry


class ImprovementTest(unittest.TestCase):
    """Cover each kind of step and the mistakes that must fail early."""

    def setUp(self) -> None:
        reset_app_registry()

    def test_steps_and_models(self) -> None:
        """A function, a hook name and the defaults compile to the shared shape."""

        def save(ctx, proposal):
            return None

        register_small_model(Model("small", model_env="SMALL_MODEL"))
        register_skills_improvement(capture="capture_refunds", decide=same_tool_sequence(3), on_proposal=save)
        doc = build_app_description()
        self.assertEqual(
            doc["runtime"]["features"]["skills_improvement"],
            {
                "steps": {
                    "capture": {"unit": "capture_refunds"},
                    "decide": {"builtin": "same_tool_sequence", "with": {"runs": 3}},
                    "draft": {"builtin": "draft_skill"},
                    "on_proposal": {"unit": "skills_improvement_on_proposal"},
                }
            },
        )
        self.assertEqual(doc["runtime"]["modelRoles"], {"small": "small"})
        self.assertEqual(doc["models"]["small"]["model"], "$SMALL_MODEL")
        self.assertIn("skills_improvement_on_proposal", get_app_registry().units)

    def test_agent_model_keeps_its_name(self) -> None:
        """A model the agent uses still needs a name to fall back to."""
        shared = Model("shared", model_env="SHARED_MODEL")
        register_small_model(shared)
        doc = build_app_description(Agent("a", model=shared))
        self.assertEqual(doc["models"]["shared"]["model"], "gpt-4o")

    def test_mistakes_fail_early(self) -> None:
        """Duplicates, a step in the wrong place, and a nameless model are reported at once."""
        register_skills_improvement()
        with self.assertRaisesRegex(ValueError, "more than once"):
            register_skills_improvement()
        reset_app_registry()
        with self.assertRaisesRegex(ValueError, "does the decide step"):
            register_skills_improvement(capture=decide_skill(2))
        with self.assertRaisesRegex(ValueError, "own name"):
            register_small_model(Model())

    def test_builtin_calls_the_host(self) -> None:
        """Awaiting a built-in runs it in the runtime, with its options."""
        sent = []

        class Context:
            async def run_step(self, step, value, *, builtin="", options=None):
                sent.append((step, value, builtin, options))

        asyncio.run(capture_workflow(Context(), {"run_id": "r"}))
        asyncio.run(decide_skill(4)(Context(), {}))
        self.assertEqual(sent[0], ("skills_improvement.capture", {"run_id": "r"}, "capture_workflow", None))
        self.assertEqual(sent[1], ("skills_improvement.decide", {}, "decide_skill", {"runs": 4}))


if __name__ == "__main__":
    unittest.main()

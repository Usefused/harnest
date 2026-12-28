"""Tests for the lifecycle features that Python projects can register."""

from __future__ import annotations

import asyncio
import unittest

from harnest.sdk import (
    Agent,
    Model,
    build_app_description,
    every_turns,
    extract_memory,
    register_compaction,
    register_decision_model,
    register_evals_improvement,
    register_memory,
    register_skills_improvement,
    register_small_model,
    reset_app_registry,
    same_tool_sequence,
    sample_runs,
    record_scores,
)
from harnest.sdk import UnitContext
from harnest.sdk.app import get_app_registry


class FeatureRegistrationTests(unittest.TestCase):
    """Check what lifecycle files compile to."""

    def setUp(self) -> None:
        """Start without declarations."""
        reset_app_registry()

    def tearDown(self) -> None:
        """Leave no declarations behind."""
        reset_app_registry()

    def features(self) -> dict:
        """Return the compiled features."""
        return build_app_description()["runtime"]["features"]

    def test_named_and_omitted_builtins_are_the_same(self) -> None:
        """Naming Harnest's step must not create a unit."""
        register_memory(when=every_turns(10), extract=extract_memory)
        want = {
            "when": {"builtin": "every_turns", "with": {"turns": 10}},
            "extract": {"builtin": "extract_memory"},
        }
        # Harnest stores no memory, so the project's own save and load are missing here.
        self.assertEqual(self.features(), {"memory": {"steps": want}})
        self.assertEqual(get_app_registry().units, {})

    def test_replaced_steps_become_units_named_after_the_step(self) -> None:
        """Two files may both call their function save."""

        async def save(ctx, snapshot):
            """Store a snapshot."""

        def on_result(result):
            """Report scores."""

        register_memory(capture={"decisions": "Choices"}, idle_minutes=5, save=save)
        register_evals_improvement(checks={"polite": "Was it polite?"}, select=sample_runs(1), on_result=on_result)
        register_compaction(keep_messages=6)
        register_skills_improvement(decide=same_tool_sequence(3), capture="capture_refunds")
        features = self.features()
        self.assertEqual(features["memory"]["steps"]["save"], {"unit": "memory_save"})
        self.assertEqual(features["memory"]["settings"], {"capture": {"decisions": "Choices"}, "idleMinutes": 5})
        self.assertEqual(features["evals_improvement"]["steps"]["on_result"], {"unit": "evals_improvement_on_result"})
        self.assertEqual(features["compaction"]["settings"], {"keepMessages": 6})
        self.assertNotIn("settings", features["skills_improvement"])
        steps = features["skills_improvement"]["steps"]
        self.assertEqual(steps["decide"], {"builtin": "same_tool_sequence", "with": {"runs": 3}})
        # The hook lives in another file and may use another language.
        self.assertEqual(steps["capture"], {"unit": "capture_refunds"})
        units = get_app_registry().units
        self.assertEqual(sorted(units), ["evals_improvement_on_result", "memory_save"])
        self.assertEqual(units["memory_save"].kind, "hook")

    def test_an_empty_capture_is_left_out(self) -> None:
        """The generated file lists nothing until the project says what a memory is."""
        register_memory(capture={}, load="crm_notes")
        memory = self.features()["memory"]
        self.assertNotIn("settings", memory)
        self.assertEqual(memory["steps"]["load"], {"unit": "crm_notes"})
        self.assertNotIn("save", memory["steps"])

    def test_only_a_scope_that_differs_is_written(self) -> None:
        """The default must compile to the same document as leaving it out."""
        for scope, settings in (("agent", None), ("user", {"scope": "user"})):
            reset_app_registry()
            register_skills_improvement(scope=scope)
            self.assertEqual(self.features()["skills_improvement"].get("settings"), settings)

    def test_a_feature_cannot_be_registered_twice(self) -> None:
        """The second file would silently win."""
        register_memory()
        with self.assertRaisesRegex(ValueError, "more than once"):
            register_memory()

    def test_a_wrapped_step_asks_the_host(self) -> None:
        """Harnest's version runs in the runtime with the data that the wrapper passes."""
        calls = []

        class Host:
            """Records host calls."""

            async def invoke_host(self, request_id, op, args):
                """Answer like the runtime."""
                calls.append((op, args))
                return True

        async def run() -> None:
            """Call one step without and one with options."""
            ctx = UnitContext(unit="evals_improvement_on_result", request_id="1", host=Host())
            await record_scores(ctx, {"run_id": "a"})
            self.assertTrue(await every_turns(3)(ctx, {"turns": 1}))

        asyncio.run(run())
        self.assertEqual(calls, [
            ("step.run", {"step": "evals_improvement.on_result", "input": {"run_id": "a"}}),
            ("step.run", {"step": "memory.when", "input": {"turns": 1}, "with": {"turns": 3}}),
        ])


class ModelConnectionTests(unittest.TestCase):
    """Check model connections, above all that background models never use the agent's key."""

    def setUp(self) -> None:
        """Start without declarations."""
        reset_app_registry()

    def tearDown(self) -> None:
        """Leave no declarations behind."""
        reset_app_registry()

    def test_background_models_get_no_agent_defaults(self) -> None:
        """A forgotten key must stay missing instead of becoming OPENAI_API_KEY."""
        register_small_model(Model("small", model_env="SMALL_MODEL", base_url_env="SMALL_MODEL_BASE_URL"))
        register_decision_model(Model("decision", model="d-1", api_style="jev", api_key_env="DECISION_MODEL_API_KEY"))
        desc = build_app_description()
        self.assertEqual(desc["runtime"]["modelRoles"], {"small": "small", "decision": "decision"})
        self.assertEqual(desc["models"]["small"], {
            "provider": "openai_compatible", "apiStyle": "chat_completions", "model": "",
            "modelEnv": "SMALL_MODEL", "baseUrlEnv": "SMALL_MODEL_BASE_URL",
        })
        self.assertNotIn("modelEnv", desc["models"]["decision"])

    def test_background_model_needs_a_name(self) -> None:
        """Without a name there is nothing to connect, and the agent's model is not a fallback."""
        with self.assertRaisesRegex(ValueError, "model or model_env"):
            register_small_model(Model("small"))

    def test_connection_settings_use_ir_names(self) -> None:
        """Headers, certificates and sampling settings must reach the runtime."""
        model = Model(
            "main", temperature=0.2, max_output_tokens=50, headers_env={"X-Team": "TEAM"},
            ca_file="ca.pem", cert_file="client.pem", key_file="client.key",
        ).to_ir()
        self.assertEqual(model["generation"], {"temperature": 0.2, "maxOutputTokens": 50})
        self.assertEqual(model["headersEnv"], {"X-Team": "TEAM"})
        self.assertEqual(model["tls"], {"caFile": "ca.pem", "certFile": "client.pem", "keyFile": "client.key"})
        self.assertEqual((model["model"], model["apiKeyEnv"]), ("gpt-4o", "OPENAI_API_KEY"))

    def test_agent_mcp_servers_use_the_ir_name(self) -> None:
        """The compiler rejects fields it does not know, so the name must match the IR."""
        desc = build_app_description(Agent("root", mcp_servers=["docs"]))
        self.assertEqual(desc["agents"]["root"]["mcp"], ["docs"])
        self.assertNotIn("mcpServers", desc["agents"]["root"])


if __name__ == "__main__":
    unittest.main()

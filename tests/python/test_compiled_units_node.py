"""JavaScript and TypeScript tools, tasks, and cron jobs work like Python ones."""

from __future__ import annotations

import asyncio
import inspect
import json
import os
import shutil
import tempfile
import tomllib
import unittest
from pathlib import Path
from typing import Any
from unittest.mock import patch

from harnest.agent.approval import (
    ApprovalExecution,
    InMemoryApprovalStore,
    approval_execution,
    approval_policy,
)
from harnest.bundle import BundleConventionError, compile_application, compile_artifact
from harnest.compiled_units import CompiledUnits, load_compiled_units
from harnest.compiled_units_build import sdk_digest
from harnest.compiled_units_node import sdk_files
from harnest.compiled_units_process import CompiledUnitError


ROOT = Path(__file__).resolve().parents[2]
EXAMPLE = ROOT / "examples" / "js-units"
ENVIRONMENT = {
    "OPENAI_MODEL": "test-model",
    "OPENAI_BASE_URL": "https://models.example.invalid/v1",
    "OPENAI_API_KEY": "test-key",
}
TOOL = """import { tool } from "@harnest/unit";

export default tool({
  description: "Say hello.",
  input: { type: "object", properties: { name: { type: "string" } }, required: ["name"] },
  run: (_ctx, input) => ({ greeting: `hello ${input.name}` }),
});
"""


def copy_example(destination: Path) -> Path:
    """Copy the example without dependencies or build output."""

    target = destination / "js-units"
    shutil.copytree(EXAMPLE, target, ignore=shutil.ignore_patterns("harnest.lock", ".harnest", "node_modules", "__pycache__"))
    return target


def write_agent(root: Path, files: dict[str, str]) -> Path:
    """Write a minimal agent from the example's config with the given units."""

    shutil.copytree(EXAMPLE, root, ignore=shutil.ignore_patterns(
        "harnest.lock", ".harnest", "node_modules", "__pycache__", "tools", "tasks", "cron", "lib",
    ))
    for relative, contents in files.items():
        path = root / relative
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(contents, encoding="utf-8")
    return root


def compile_agent(root: Path) -> Any:
    return compile_application(
        root / "agent.py", entrypoint="agent:root_agent", framework="adk", mode="managed"
    )


class _NodeTestCase(unittest.TestCase):
    """Skip without Node or esbuild; give each test a model environment."""

    def setUp(self) -> None:
        if shutil.which("node") is None or shutil.which("esbuild") is None:
            self.skipTest("Node.js and esbuild on PATH are required to bundle JS units")
        environment = patch.dict(os.environ, ENVIRONMENT)
        environment.start()
        self.addCleanup(environment.stop)
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.temporary = Path(directory.name)

    def load(self, root: Path) -> CompiledUnits:
        compile_agent(root)
        units = load_compiled_units(root)
        assert units is not None
        self.addCleanup(units.close)
        return units


class NodeUnitCompilerTests(_NodeTestCase):
    """TypeScript units register in the same folders and records as Python."""

    def test_single_tool_uses_bundled_sdk_without_npm_manifest(self) -> None:
        """A global esbuild is enough for an agent with no third-party packages."""
        root = write_agent(self.temporary / "standalone", {"tools/hello.ts": TOOL})
        (root / "package.json").unlink()
        units = self.load(root)
        invoker = units.invoker_for("hello")
        self.assertEqual((invoker.runner.mode, invoker.default_timeout), ("serve", 60))
        self.assertFalse((root / "package.json").exists())

    def test_a_denied_approval_can_end_the_run(self) -> None:
        source = TOOL.replace("description:", 'approval: "Continue?",\n  onDeny: "end_run",\n  description:', 1)
        application = compile_agent(write_agent(self.temporary / "ending", {"tools/hello.ts": source}))
        policy = approval_policy(application.managed_definition.tools[0])
        assert policy is not None
        self.assertEqual((policy.message, policy.on_deny), ("Continue?", "end_run"))

    def test_typescript_units_register_beside_python_ones(self) -> None:
        application = compile_agent(copy_example(self.temporary))
        tools = {tool.__name__: tool for tool in application.managed_definition.tools}
        self.assertEqual(set(tools), {"lookup_ticket", "issue_credit", "close_ticket", "resolve_ticket"})
        self.assertEqual(list(inspect.signature(tools["issue_credit"]).parameters), ["ticket_id", "amount_pence"])
        note = inspect.signature(tools["close_ticket"]).parameters["note"]
        self.assertIsNone(note.default, "s.string().optional() should become an optional argument")
        policy = approval_policy(tools["close_ticket"])
        assert policy is not None
        self.assertEqual((policy.message, policy.on_deny), ("Close ticket {ticket_id}?", "tell_model"))
        self.assertEqual(
            sorted((task.source, task.queue, task.max_retries) for task in application.tasks),
            [
                ("cron/daily_digest.ts", "default", 2),
                ("tasks/log_contact.py", "default", 3),
                ("tasks/notify_customer.ts", "notifications", 5),
            ],
        )
        [cron] = application.crons
        self.assertEqual((cron.source, cron.schedule), ("cron/daily_digest.ts", "0 8 * * 1-5"))

    def test_generated_models_shape_input_and_are_validated(self) -> None:
        units = self.load(copy_example(self.temporary))
        resolve = next(item for item in units.descriptors if item.name == "resolve_ticket")
        resolution = resolve.input_schema["properties"]["resolution"]
        self.assertEqual(resolution["required"], ["summary"])
        with self.assertRaisesRegex(CompiledUnitError, "resolution.summary is required"):
            asyncio.run(units.invoker_for("resolve_ticket").invoke(
                resolve, {"ticket_id": "T-1", "resolution": {"refund_pence": 5}}, approvals=True
            ))

    def test_units_can_call_every_root_tool(self) -> None:
        root = copy_example(self.temporary)
        compile_agent(root)
        units = load_compiled_units(root)
        assert units is not None
        bound = set(units.host._tools)  # noqa: SLF001 - checks the compile-time binding
        self.assertTrue({"lookup_ticket", "close_ticket", "issue_credit", "resolve_ticket"} <= bound)

    def test_artifacts_carry_the_bundle_but_not_node_modules(self) -> None:
        root = copy_example(self.temporary)
        old = root / ".harnest/units/go"
        old.mkdir(parents=True)
        (old / "units").write_text("stale executable")
        (old / "build.json").write_text("{}")
        (root / "tools/old_test.go").write_text("package tools")
        (root / "node_modules" / "left-pad").mkdir(parents=True)
        (root / "node_modules" / "left-pad" / "index.js").write_text("module.exports = 1;\n")
        manifest = compile_artifact(root, root / ".harnest" / "build", framework="adk")
        paths = {record["path"] for record in manifest["files"]}
        self.assertEqual(
            {path for path in paths if path.startswith("source/.harnest/")},
            {"source/.harnest/units/node/build.json", "source/.harnest/units/node/units.mjs"},
        )
        index = self.temporary / "sdk.json"
        index.write_text(json.dumps({"node": sdk_digest("node", sdk_files)}))
        with (
            patch("harnest.compiled_units_build._SDK_INDEX", index),
            patch("harnest.compiled_units_node._esbuild", side_effect=AssertionError("unexpected rebuild")),
        ):
            units = self.load(root / ".harnest/build/source")
            self.assertEqual(units.invoker_for("issue_credit").runner.mode, "serve")
        self.assertIn("source/tools/issue_credit.ts", paths)
        self.assertIn("source/lib/tickets.ts", paths)
        self.assertFalse(any("node_modules" in path for path in paths))


class NodeLibraryPackagingTests(unittest.TestCase):
    """Every file the library publishes reaches agents and release wheels."""

    def test_package_files_are_in_the_wheel(self) -> None:
        manifest = json.loads((ROOT / "sdk" / "node" / "package.json").read_text())
        project = tomllib.loads((ROOT / "pyproject.toml").read_text())
        included = project["tool"]["hatch"]["build"]["targets"]["wheel"]["force-include"]
        for name in ["package.json", *manifest["files"]]:
            self.assertEqual(included.get(f"sdk/node/{name}"), f"harnest/_unit_sdk/node/{name}", name)


class NodeUnitConventionTests(_NodeTestCase):
    """Authoring mistakes in JS units fail the compile with a fix."""

    def assert_compile_error(self, root: Path, pattern: str) -> None:
        with self.assertRaisesRegex(BundleConventionError, pattern):
            compile_agent(root)

    def test_files_must_default_export_one_unit(self) -> None:
        root = write_agent(self.temporary / "a", {"tools/greet.ts": TOOL.replace("export default ", "const unit = ")})
        self.assert_compile_error(root, r"must `export default tool")

    def test_names_are_unique_across_languages(self) -> None:
        root = write_agent(self.temporary / "a", {
            "tools/greet.ts": TOOL,
            "tools/greet.py": "from harnest.agent import tool\n\n@tool\ndef greet() -> str:\n    \"\"\"G.\"\"\"\n    return 'g'\n",
        })
        self.assert_compile_error(root, r"tools/greet.py and tools/greet.ts both declare 'greet'")

    def test_declarations_are_checked_by_the_library(self) -> None:
        root = write_agent(self.temporary / "a", {"tools/greet.ts": TOOL.replace('description: "Say hello.",', "")})
        self.assert_compile_error(root, "greet: tool\\(\\) needs a description")
        wrong_kind = write_agent(self.temporary / "b", {
            "tools/greet.ts": TOOL.replace("{ tool }", "{ task }").replace("tool({", "task({"),
        })
        self.assert_compile_error(wrong_kind, "declares a task but files in tools/ must declare a tool")


class NodeUnitRuntimeTests(_NodeTestCase):
    """Calls reach Node with config secrets, effects, approvals, and input checks."""

    def test_credit_applies_effects_and_sees_config_secrets(self) -> None:
        with patch.dict(os.environ, {"HELPDESK_API_TOKEN": "secret"}):
            units = self.load(copy_example(self.temporary))
        deferred: list[tuple[str, dict[str, Any], str]] = []

        class Recorder:
            async def defer(self, idempotency_key: str, **arguments: Any) -> None:
                deferred.append(("notify_customer", arguments, idempotency_key))

        units.bind_tasks({"notify_customer": Recorder()})
        credit = next(item for item in units.descriptors if item.name == "issue_credit")
        self.assertTrue(credit.options["durable"])
        self.assertEqual(units.invoker_for("issue_credit").runner.mode, "serve")
        result = asyncio.run(units.invoker_for("issue_credit").invoke(
            credit, {"ticket_id": "T-100", "amount_pence": 2500}, approvals=True
        ))
        self.assertEqual((result["status"], result["amount"], result["authorised"]), ("credited", "£25.00", True))
        [(_, arguments, key)] = deferred
        self.assertEqual(arguments["ticket_id"], "T-100")
        self.assertRegex(key, r"^[0-9a-f]{32}:0$")

    def test_large_credits_wait_for_a_human(self) -> None:
        units = self.load(copy_example(self.temporary))
        units.bind_tasks({"notify_customer": _Ignore()})
        credit = next(item for item in units.descriptors if item.name == "issue_credit")
        invoker = units.invoker_for("issue_credit")

        async def decide(decision: str) -> tuple[Any, str]:
            store = InMemoryApprovalStore()
            run = store.create_run(user_id="u", session_id="s", call_id="c")
            with approval_execution(ApprovalExecution("u", "s", "c", store=store, run=run)):
                call = asyncio.create_task(invoker.invoke(
                    credit, {"ticket_id": "T-200", "amount_pence": 8000}, approvals=True
                ))
            _kind, pending = await run.notifications.get()
            store.decide(pending.id, user_id="u", decision=decision)
            return await call, pending.message

        approved, message = asyncio.run(decide("approve"))
        self.assertEqual(message, "Credit £80.00 on ticket T-200?")
        self.assertEqual(approved["status"], "credited")
        declined, _ = asyncio.run(decide("deny"))
        self.assertEqual(declined, {"status": "declined"})

    def test_wrongly_typed_input_is_rejected_before_the_handler(self) -> None:
        units = self.load(copy_example(self.temporary))
        credit = next(item for item in units.descriptors if item.name == "issue_credit")
        with self.assertRaisesRegex(CompiledUnitError, "invalid input"):
            asyncio.run(units.invoker_for("issue_credit").invoke(
                credit, {"ticket_id": "T-100", "amount_pence": "lots"}, approvals=True
            ))


class _Ignore:
    """A task stand-in that discards deferrals."""

    async def defer(self, **_: Any) -> None:
        return None


if __name__ == "__main__":
    unittest.main()

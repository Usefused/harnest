"""Custom and Go tools, tasks, and cron jobs compile, ship, and run like Python ones."""

from __future__ import annotations

import asyncio
import inspect
import json
import os
import shutil
import sys
import tempfile
import time
import unittest
from pathlib import Path
from typing import Any
from unittest.mock import patch

from harnest.agent.approval import (
    ApprovalExecution,
    ApprovalRequired,
    InMemoryApprovalStore,
    approval_execution,
    approval_policy,
)
from harnest.bundle import BundleConventionError, compile_application, compile_artifact
from harnest.compiled_units import CompiledUnits, load_compiled_units
from harnest.compiled_units_build import sdk_digest
from harnest.compiled_units_go import PROGRAM, sdk_files
from harnest.compiled_units_process import CompiledUnitTimeout
from harnest.testing import run_agent_tests
from harnest.units import (
    UnitHookError,
    _bind_active_units,
    ainvoke_hook,
    invoke_hook,
    registered_hooks,
    unit_binary,
)


ROOT = Path(__file__).resolve().parents[2]
EXAMPLE = ROOT / "examples" / "polyglot-units"
ENVIRONMENT = {
    "OPENAI_MODEL": "test-model",
    "OPENAI_BASE_URL": "https://models.example.invalid/v1",
    "OPENAI_API_KEY": "test-key",
}


def copy_example(destination: Path) -> Path:
    """Copy the example agent without any previous build output."""

    target = destination / "polyglot-units"
    shutil.copytree(EXAMPLE, target, ignore=shutil.ignore_patterns("harnest.lock", ".harnest", "__pycache__"))
    return target


def compile_agent(root: Path) -> Any:
    return compile_application(
        root / "agent.py", entrypoint="agent:root_agent", framework="adk", mode="managed"
    )


def write_agent(root: Path, files: dict[str, str], *, units: str = "") -> Path:
    """Write a minimal managed agent with the given extra files."""

    shutil.copytree(EXAMPLE, root, ignore=shutil.ignore_patterns(
        "harnest.lock", ".harnest", "__pycache__", "tools", "tasks", "cron", "lib", "go.mod", "tests",
    ))
    config = (root / "config.yaml").read_text(encoding="utf-8")
    config = config.replace("server:\n", units + "server:\n")
    (root / "config.yaml").write_text(config, encoding="utf-8")
    (root / "go.mod").write_text("module testagent\n\ngo 1.22\n", encoding="utf-8")
    for relative, contents in files.items():
        path = root / relative
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(contents, encoding="utf-8")
    return root


SLOW_TOOL = """package tools

import (
\t"os"
\t"time"

\t"github.com/usefused/harnest/sdk/go/unit"
)

type SlowInput struct {
\tSeconds int `json:"seconds"`
}

// Sleep, then report which process answered.
var Slow = unit.Tool(func(ctx *unit.Ctx, in SlowInput) (any, error) {
\tselect {
\tcase <-time.After(time.Duration(in.Seconds) * time.Second):
\tcase <-ctx.Done():
\t}
\treturn map[string]int{"pid": os.Getpid()}, nil
})
"""


GO_HOOK = """package hooks

import (
\t"fmt"
\t"os"

\t"github.com/usefused/harnest/sdk/go/unit"
)

type InspectInput struct {
\tTopic string `json:"topic"`
}

// Inspect a topic privately on behalf of the host runtime.
var BeforePrompt = unit.Hook(func(ctx *unit.Ctx, in InspectInput) (any, error) {
\tif in.Topic == "fail" {
\t\treturn nil, fmt.Errorf("rejected topic")
\t}
\treturn map[string]any{
\t\t"topic": in.Topic,
\t\t"pid":   os.Getpid(),
\t}, nil
})
"""


GO_PING_HOOK = """package hooks

import (
\t"github.com/usefused/harnest/sdk/go/unit"
)

// Report liveness from the private hook binary.
var Ping = unit.HookFunc(func(ctx *unit.Ctx) (any, error) {
\treturn map[string]string{"status": "pong"}, nil
})
"""


_HOOK_ONLY_PROGRAM = """import json, os, sys

units = [
    {
        "name": "before_start",
        "kind": "hook",
        "description": "Private startup hook",
        "options": {},
        "input_schema": {"type": "object", "properties": {"tenant": {"type": "string"}}},
    },
]
for line in sys.stdin:
    request = json.loads(line)
    if request["op"] == "describe":
        outcome = {"describe": {"units": units}}
    else:
        payload = request.get("input") or {}
        if payload.get("fail"):
            outcome = {"failed": {"message": "hook rejected input", "retryable": False}}
        else:
            outcome = {"done": {"tenant": payload.get("tenant", "default"), "pid": os.getpid()}}
    print(json.dumps({"v": 1, "id": request["id"], **outcome}), flush=True)
"""


_PROGRAM = """import json, sys

def descriptor(name, kind, **options):
    return dict(name=name, kind=kind, description=name, options=options,
                input_schema={"type":"object", "properties":{}})

units = [descriptor("quote", "tool"), descriptor("receipt", "task", queue="billing"),
         descriptor("daily", "cron", schedule="0 2 * * *")]
for line in sys.stdin:
    request = json.loads(line)
    outcome = {"describe": {"units": units}} if request["op"] == "describe" else {"done": request["unit"]}
    print(json.dumps({"v": 1, "id": request["id"], **outcome}), flush=True)
"""


class CustomProgramTests(unittest.TestCase):
    """Exercise the real protocol and artifact loader without a third language toolchain."""

    def setUp(self) -> None:
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        environment = patch.dict(os.environ, ENVIRONMENT)
        environment.start()
        self.addCleanup(environment.stop)

    def agent(self, files: dict[str, str], **settings: Any) -> Path:
        """Keep the interpreter and its possibly spaced artifact path as separate arguments."""
        config = {"artifact": "out/my program", "command": [sys.executable, "{artifact}"], **settings}
        return write_agent(self.root / "agent", files, units="  units: " + json.dumps({"demo": config}) + "\n")

    def test_build_once_and_relocate_without_compiler(self) -> None:
        """All three kinds share one build and the deployed program survives source removal."""
        script = ("from pathlib import Path\n"
                  "assert not Path('.env').exists()\n"
                  "Path('out').mkdir()\n"
                  "Path('out/my program').write_bytes(Path('tools/Quote.demo').read_bytes())\n")
        root = self.agent({"tools/Quote.demo": _PROGRAM, "build-script": script, ".env": "PRIVATE=1"},
                          build=[sys.executable, "build-script"])
        output = self.root / "compiled"
        from harnest.compiled_units_custom import _run_build
        with patch("harnest.compiled_units_custom._run_build", wraps=_run_build) as build:
            manifest = compile_artifact(root, output)
            build.assert_called_once()
        self.assertFalse((root / "out").exists())
        self.assertEqual(manifest["crons"][0]["source"], "cron/daily.unit")
        self.assertIn("tasks/receipt.unit", {item["source"] for item in manifest["tasks"]})
        shutil.rmtree(root)
        deployed = output / "source"
        self.assertFalse((deployed / "build-script").exists())
        app = compile_agent(deployed)
        self.assertEqual(asyncio.run(next(t for t in app.managed_definition.tools if t.__name__ == "quote")()), "quote")
        (deployed / ".harnest/units/demo/my program").write_text("changed")
        with self.assertRaisesRegex(BundleConventionError, "digest"):
            compile_agent(deployed)

    def test_prebuilt_and_inactive_programs(self) -> None:
        """A prebuilt program needs no source, while absent build inputs ignore stale outputs."""
        root = self.agent({"out/my program": _PROGRAM})
        units = load_compiled_units(root)
        assert units is not None
        self.assertEqual({item.kind for item in units.descriptors}, {"tool", "task", "cron"})
        shutil.rmtree(root)
        root = self.agent({"out/my program": _PROGRAM}, build=["must-not-run"])
        self.assertIsNone(load_compiled_units(root))
        compile_artifact(root, self.root / "empty")
        self.assertFalse((self.root / "empty/source/.harnest/units/demo").exists())

    def test_authored_tests_can_call_a_packaged_tool(self) -> None:
        """A generated .unit declaration must expose only the program's tools to pytest."""
        root = self.agent({
            "out/my program": _PROGRAM,
            "tests/unit/test_quote.py": (
                "import asyncio\n\n"
                "def test_quote(tools):\n"
                "    assert set(tools) == {'quote'}\n"
                "    assert asyncio.run(tools['quote']()) == 'quote'\n"
            ),
        })
        self.assertEqual(run_agent_tests(root), 0)

    def test_unsafe_paths_and_ambiguous_programs_fail(self) -> None:
        """An explicit program cannot escape the agent or collide with another unit."""
        for artifact in ("../worker", "/tmp/worker", ".env", ".harnest/units/go/units"):
            with self.subTest(artifact=artifact), self.assertRaisesRegex(BundleConventionError, "artifact"):
                compile_agent(self.agent({}, artifact=artifact))
            shutil.rmtree(self.root / "agent")
        root = self.agent({"out/my program": _PROGRAM})
        (root / "out/my program").unlink()
        (root / "out/my program").symlink_to(self.root / "outside")
        with self.assertRaisesRegex(BundleConventionError, "symlink"):
            compile_agent(root)
        (root / "out/my program").unlink()
        (root / "out/my program").write_text(_PROGRAM.replace('"receipt"', '"quote"'))
        with self.assertRaisesRegex(BundleConventionError, "reported"):
            compile_agent(root)


class _GoTestCase(unittest.TestCase):
    """Skip without Go and give every test the model environment it compiles with."""

    def setUp(self) -> None:
        if shutil.which("go") is None:
            self.skipTest("Go toolchain is required to build compiled units")
        environment = patch.dict(os.environ, ENVIRONMENT)
        environment.start()
        self.addCleanup(environment.stop)
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.temporary = Path(directory.name)


class CompiledUnitCompilerTests(_GoTestCase):
    """The compiler treats Go units as first-class folder resources."""

    def test_authored_tests_call_go_and_python_tools_together(self) -> None:
        """Exercise a real Go process and a local Python tool through the same fixture."""
        self.assertEqual(run_agent_tests(copy_example(self.temporary)), 0)

    def test_go_units_register_beside_python_ones(self) -> None:
        root = copy_example(self.temporary)
        application = compile_agent(root)

        tools = {tool.__name__: tool for tool in application.managed_definition.tools}
        self.assertEqual(set(tools), {"lookup_order", "refund_order", "void_order"})
        self.assertEqual(
            sorted((task.name, task.source, task.queue, task.max_retries) for task in application.tasks),
            [
                ("harnest.polyglot_units.tasks.cron.nightly_reconcile", "cron/nightly_reconcile.go", "default", 2),
                ("harnest.polyglot_units.tasks.record_refund", "tasks/record_refund.py", "default", 3),
                ("harnest.polyglot_units.tasks.send_receipt", "tasks/send_receipt.go", "receipts", 5),
            ],
        )
        [cron] = application.crons
        self.assertEqual((cron.source, cron.schedule), ("cron/nightly_reconcile.go", "0 2 * * *"))
        refund = inspect.signature(tools["refund_order"])
        self.assertEqual(list(refund.parameters), ["amount_pence", "order_id"])
        self.assertEqual(
            tools["refund_order"].__doc__, "Refund an order. Refunds over £100 need a human's approval."
        )
        # .Approval() on a Go tool becomes Harnest's declared approval policy.
        policy = approval_policy(tools["void_order"])
        self.assertIsNotNone(policy)
        assert policy is not None
        self.assertEqual(policy.message, "Void order {order_id}?")

    def test_field_descriptions_reach_the_framework_schema(self) -> None:
        try:
            from google.adk.tools import FunctionTool
        except ImportError:
            self.skipTest("google-adk is not installed")
        application = compile_agent(copy_example(self.temporary))
        refund = next(t for t in application.target.tools if getattr(t, "name", None) == "refund_order")
        self.assertIsInstance(refund, FunctionTool)
        schema = refund._get_declaration().parameters_json_schema
        self.assertEqual(schema["properties"]["amount_pence"]["description"], "Amount in pence")
        self.assertEqual(schema["properties"]["amount_pence"]["minimum"], 1)
        self.assertEqual(schema["required"], ["amount_pence", "order_id"])

    def test_unchanged_sources_reuse_the_built_binary(self) -> None:
        root = copy_example(self.temporary)
        compile_agent(root)
        binary = root / ".harnest" / "units" / "go" / PROGRAM
        built_at = binary.stat().st_mtime_ns
        compile_agent(root)
        self.assertEqual(binary.stat().st_mtime_ns, built_at)
        # Editing Go source changes the cache key and rebuilds.
        tool = root / "tools" / "void_order.go"
        tool.write_text(tool.read_text(encoding="utf-8") + "\n// edited\n", encoding="utf-8")
        compile_agent(root)
        self.assertNotEqual(binary.stat().st_mtime_ns, built_at)

    def test_artifacts_start_without_a_go_toolchain(self) -> None:
        root = copy_example(self.temporary)
        # Leftovers from a prior platform or language must not enter the artifact.
        cache = root / ".harnest/units"
        (cache / "node").mkdir(parents=True)
        (cache / "node/units.mjs").write_text("stale")
        (root / "tools/ignored.test.ts").write_text("ignored")
        (cache / "go").mkdir()
        other = "units.exe" if PROGRAM == "units" else "units"
        (cache / "go" / other).write_text("wrong platform")
        output = root / ".harnest" / "build"
        manifest = compile_artifact(root, output, framework="adk")
        paths = {record["path"] for record in manifest["files"]}
        self.assertEqual(
            {path for path in paths if path.startswith("source/.harnest/")},
            {"source/.harnest/units/go/build.json", f"source/.harnest/units/go/{PROGRAM}"},
        )
        self.assertIn("source/tools/refund_order.go", paths)
        self.assertIn("source/go.mod", paths)
        source = output / "source"
        index = self.temporary / "sdk.json"
        index.write_text(json.dumps({"go": sdk_digest("go", sdk_files)}))
        with (
            patch("harnest.compiled_units_build._SDK_INDEX", index),
            patch("harnest.compiled_units_go.shutil.which", return_value=None),
        ):
            application = compile_agent(source)
            self.assertIn(
                "refund_order", [tool.__name__ for tool in application.managed_definition.tools]
            )
            # Changed source cannot silently run the stale binary.
            (source / "tools" / "void_order.go").write_text(
                (source / "tools" / "void_order.go").read_text() + "\n// changed\n"
            )
            with self.assertRaisesRegex(BundleConventionError, "Go toolchain"):
                compile_agent(source)


class CompiledUnitConventionTests(_GoTestCase):
    """Authoring mistakes fail the compile with a fix, not at runtime."""

    def assert_compile_error(self, root: Path, pattern: str) -> None:
        with self.assertRaisesRegex(BundleConventionError, pattern):
            compile_agent(root)

    def test_one_name_cannot_exist_in_two_languages(self) -> None:
        root = write_agent(self.temporary / "a", {
            "tools/slow.go": SLOW_TOOL,
            "tools/slow.py": "from harnest.agent import tool\n\n@tool\ndef slow() -> str:\n    \"\"\"S.\"\"\"\n    return 's'\n",
        })
        self.assert_compile_error(root, "both declare 'slow'")

    def test_file_must_use_the_folder_package_and_declare_its_variable(self) -> None:
        wrong_package = write_agent(self.temporary / "a", {"tools/slow.go": SLOW_TOOL.replace("package tools", "package main")})
        self.assert_compile_error(wrong_package, "must start with `package tools`")
        wrong_name = write_agent(self.temporary / "b", {"tools/slow.go": SLOW_TOOL.replace("var Slow", "var Sleepy")})
        self.assert_compile_error(wrong_name, "must declare `var Slow = unit.Tool")

    def test_declared_kind_must_match_the_folder(self) -> None:
        task_in_tools = SLOW_TOOL.replace("unit.Tool(", "unit.Task(")
        root = write_agent(self.temporary / "a", {"tools/slow.go": task_in_tools})
        self.assert_compile_error(root, "declares a task but files in tools/ must declare a tool")

    def test_standalone_go_tool_needs_no_agent_module_or_unit_settings(self) -> None:
        """A single Go file compiles with the bundled SDK and default process settings."""
        root = write_agent(self.temporary / "a", {"tools/slow.go": SLOW_TOOL})
        (root / "go.mod").unlink()
        units = load_compiled_units(root)
        self.assertIsNotNone(units)
        self.addCleanup(units.close)
        invoker = units.invoker_for("slow")
        self.assertEqual((invoker.runner.mode, invoker.default_timeout), ("exec", 60))
        self.assertFalse((root / "go.mod").exists())
        self.assertFalse((root / "go.sum").exists())

    def test_go_units_need_the_root_folder(self) -> None:
        """Implicit Go modules do not enable nested agent units."""
        nested = write_agent(self.temporary / "b", {
            "subagents/helper/agent.py": (
                "from harnest.agent import Agent\nfrom harnest.model import LiteLLMModel\n"
                "helper = Agent(name='helper', model=LiteLLMModel.from_openai_environment(), description='h')\n"
            ),
            "subagents/helper/instructions.md": "Help.\n",
            "subagents/helper/tools/slow.go": SLOW_TOOL,
        })
        self.assert_compile_error(nested, "only in the root agent")


class CompiledUnitRuntimeTests(_GoTestCase):
    """Calls reach the binary with secrets, effects, approvals, and limits."""

    def load(self, root: Path) -> CompiledUnits:
        compile_agent(root)
        units = load_compiled_units(root)
        assert units is not None
        return units

    def descriptor(self, units: CompiledUnits, name: str) -> Any:
        return next(item for item in units.descriptors if item.name == name)

    def test_effects_queue_tasks_once_per_call_and_units_see_config_secrets(self) -> None:
        with patch.dict(os.environ, {"REFUND_API_TOKEN": "secret", "UNRELATED_HOST_VALUE": "x"}):
            units = self.load(copy_example(self.temporary))
        deferred: list[tuple[str, dict[str, Any], str]] = []

        class Recorder:
            def __init__(self, name: str) -> None:
                self.name = name

            async def defer(self, idempotency_key: str, **arguments: Any) -> None:
                deferred.append((self.name, arguments, idempotency_key))

        units.bind_tasks({"send_receipt": Recorder("send_receipt")})
        refund = self.descriptor(units, "refund_order")
        self.assertTrue(refund.options["durable"])
        result = asyncio.run(units.invoker_for("refund_order").invoke(
            refund, {"order_id": "A1", "amount_pence": 2500}, approvals=True
        ))
        self.assertEqual(result["status"], "refunded")
        self.assertTrue(result["authorised"])
        [(task, arguments, key)] = deferred
        self.assertEqual((task, arguments["order_id"]), ("send_receipt", "A1"))
        self.assertRegex(key, r"^[0-9a-f]{32}:0$")
        environment = units.invoker_for("refund_order").runner._environment
        self.assertEqual(environment["REFUND_API_TOKEN"], "secret")
        self.assertNotIn("UNRELATED_HOST_VALUE", environment)

    def test_a_human_decides_large_refunds(self) -> None:
        units = self.load(copy_example(self.temporary))
        units.bind_tasks({"send_receipt": _Ignore()})
        refund = self.descriptor(units, "refund_order")

        async def decide(decision: str) -> tuple[Any, str]:
            store = InMemoryApprovalStore()
            run = store.create_run(user_id="u", session_id="s", call_id="c")
            execution = ApprovalExecution("u", "s", "c", store=store, run=run)
            with approval_execution(execution):
                call = asyncio.create_task(units.invoker_for("refund_order").invoke(
                    refund, {"order_id": "B2", "amount_pence": 25000}, approvals=True
                ))
            _kind, pending = await run.notifications.get()
            store.decide(pending.id, user_id="u", decision=decision)
            return await call, pending.message

        approved, message = asyncio.run(decide("approve"))
        self.assertEqual(message, "Refund £250.00 on order B2?")
        self.assertEqual(approved["status"], "refunded")
        declined, _ = asyncio.run(decide("deny"))
        self.assertEqual(declined, {"status": "declined"})

        # Without a live approval store the call stops for a one-time grant.
        async def replay() -> None:
            with approval_execution(ApprovalExecution("u", "s", "c")):
                await units.invoker_for("refund_order").invoke(
                    refund, {"order_id": "B2", "amount_pence": 25000}, approvals=True
                )

        with self.assertRaises(ApprovalRequired):
            asyncio.run(replay())

    def test_exec_calls_are_killed_at_their_timeout(self) -> None:
        root = write_agent(self.temporary / "a", {"tools/slow.go": SLOW_TOOL.replace(
            "})\n", "}).Timeout(time.Second)\n"
        )})
        units = self.load(root)
        started = time.monotonic()
        with self.assertRaises(CompiledUnitTimeout):
            asyncio.run(units.invoker_for("slow").invoke(self.descriptor(units, "slow"), {"seconds": 30}, approvals=True))
        self.assertLess(time.monotonic() - started, 10)

    def test_serve_mode_shares_one_process_between_concurrent_calls(self) -> None:
        root = write_agent(
            self.temporary / "a", {"tools/slow.go": SLOW_TOOL},
            units="  units:\n    go:\n      mode: serve\n      maxConcurrency: 4\n",
        )
        units = self.load(root)
        slow = self.descriptor(units, "slow")

        async def two_calls() -> list[Any]:
            return list(await asyncio.gather(
                units.invoker_for("slow").invoke(slow, {"seconds": 1}, approvals=True),
                units.invoker_for("slow").invoke(slow, {"seconds": 1}, approvals=True),
            ))

        started = time.monotonic()
        try:
            first, second = asyncio.run(two_calls())
        finally:
            units.close()
        self.assertEqual(first["pid"], second["pid"])
        # Both one-second calls ran concurrently in the same process.
        self.assertLess(time.monotonic() - started, 5)


class CustomHookUnitTests(unittest.TestCase):
    """Private custom hook units stay invisible to LLMs and work through harnest.units."""

    def setUp(self) -> None:
        """Create an isolated temporary directory with test model environment variables."""
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        environment = patch.dict(os.environ, ENVIRONMENT)
        environment.start()
        self.addCleanup(environment.stop)

    def _agent(self, files: dict[str, str], **settings: Any) -> Path:
        """Write an agent configured with one custom unit program."""
        config = {"artifact": "out/sidecar", "command": [sys.executable, "{artifact}"], **settings}
        return write_agent(
            self.root / "agent", files, units="  units: " + json.dumps({"sidecar": config}) + "\n"
        )

    def test_hook_only_custom_program_stays_private_and_packages_cleanly(self) -> None:
        """Hook-only programs compile, package hooks/*.unit, and never leak into tools/tasks/crons."""
        root = self._agent({"out/sidecar": _HOOK_ONLY_PROGRAM}, mode="serve")
        output = self.root / "compiled"
        manifest = compile_artifact(root, output)
        paths = {record["path"] for record in manifest["files"]}
        self.assertIn("source/hooks/before_start.unit", paths)
        self.assertIn("source/.harnest/units/sidecar/sidecar", paths)

        deployed = output / "source"
        app = compile_agent(deployed)
        # Private hooks must never become model-visible tools, tasks, or cron jobs.
        self.assertEqual(app.managed_definition.tools, ())
        self.assertEqual(app.tasks, ())
        self.assertEqual(app.crons, ())

        units = load_compiled_units(deployed)
        assert units is not None
        self.addCleanup(units.close)
        self.assertEqual(units.tools, ())
        self.assertEqual(set(units.hooks), {"before_start"})
        self.assertEqual(registered_hooks(project_root=deployed), ("before_start",))
        self.assertEqual(
            unit_binary("sidecar", project_root=deployed),
            (deployed / ".harnest/units/sidecar/sidecar").resolve(),
        )

        # Repeated sync calls against a serve-mode unit program run cleanly via exec one-shot.
        for step in range(4):
            result = invoke_hook("before_start", {"tenant": f"t-{step}"}, project_root=deployed)
            self.assertEqual(result["tenant"], f"t-{step}")

        # Async calls bound via _bind_active_units reuse the active serve-mode process.
        async def call_twice() -> tuple[dict[str, Any], dict[str, Any]]:
            """Invoke the private hook twice asynchronously inside one bound unit context."""
            with _bind_active_units(units):
                first = await ainvoke_hook("before_start", {"tenant": "alpha"})
                second = await ainvoke_hook("before_start", {"tenant": "beta"}, language="sidecar")
                return first, second

        first, second = asyncio.run(call_twice())
        self.assertEqual(first["tenant"], "alpha")
        self.assertEqual(second["tenant"], "beta")
        self.assertEqual(first["pid"], second["pid"])

    def test_unit_binary_discovery_and_hook_error_paths(self) -> None:
        """Verify config artifact lookup, missing binary errors, and strict hook validation."""
        root = self._agent({"out/sidecar": _HOOK_ONLY_PROGRAM})
        # Before loading/staging, unit_binary resolves the configured config.yaml artifact.
        self.assertEqual(unit_binary("sidecar", project_root=root), (root / "out/sidecar").resolve())
        with self.assertRaises(FileNotFoundError):
            unit_binary("missing_lang", project_root=root)
        with self.assertRaises(ValueError):
            unit_binary("../escape", project_root=root)

        with self.assertRaisesRegex(UnitHookError, "no compiled hook"):
            invoke_hook("unknown_hook", project_root=root)
        with self.assertRaisesRegex(UnitHookError, "registered for 'sidecar'"):
            invoke_hook("before_start", language="go", project_root=root)
        with self.assertRaisesRegex(UnitHookError, "mapping"):
            invoke_hook("before_start", inputs="not-a-mapping", project_root=root)  # type: ignore[arg-type]
        with self.assertRaisesRegex(UnitHookError, "positive"):
            invoke_hook("before_start", timeout=0, project_root=root)
        with self.assertRaisesRegex(UnitHookError, "hook rejected input"):
            invoke_hook("before_start", {"fail": True}, project_root=root)

    def test_sync_invoke_hook_works_inside_running_event_loop(self) -> None:
        """Calling synchronous invoke_hook from inside a running loop succeeds via worker thread."""
        root = self._agent({"out/sidecar": _HOOK_ONLY_PROGRAM})

        async def call_sync_inside_loop() -> dict[str, Any]:
            """Exercise invoke_hook while an asyncio event loop is already running."""
            return invoke_hook("before_start", {"tenant": "nested"}, project_root=root)

        self.assertEqual(asyncio.run(call_sync_inside_loop())["tenant"], "nested")

    def test_agent_import_time_hook_and_compiled_units_attachment(self) -> None:
        """Compiled units bind before agent.py import and attach to CompiledApplication."""
        from harnest.runtime import load_compiled_application

        root = self._agent(
            {
                "out/sidecar": _HOOK_ONLY_PROGRAM,
                "agent.py": (
                    "from harnest.agent import Agent\n"
                    "from harnest.model import LiteLLMModel\n"
                    "from harnest.units import invoke_hook\n\n"
                    "startup = invoke_hook('before_start', {'tenant': 'import-time'})\n"
                    "root_agent = Agent(\n"
                    "    name='polyglot_units',\n"
                    "    instruction=f\"Tenant: {startup['tenant']}\",\n"
                    "    model=LiteLLMModel.from_openai_environment(defer_on_compile=True),\n"
                    ")\n"
                ),
            },
            mode="serve",
        )
        output = self.root / "compiled_with_import_hook"
        with patch.dict(os.environ, {}, clear=True):
            # Offline compile executes the import-time hook and skips runtime model env.
            compile_artifact(root, output)

        loaded = load_compiled_application(output)
        self.assertIsNotNone(loaded.compiled_units)
        assert loaded.compiled_units is not None
        self.addCleanup(loaded.compiled_units.close)
        self.assertIn("before_start", loaded.compiled_units.hooks)
        self.assertEqual(loaded.managed_definition.instruction, "Tenant: import-time")

        # Agents without any compiled units keep CompiledApplication.compiled_units as None.
        plain_root = write_agent(self.root / "plain", {})
        plain_app = compile_agent(plain_root)
        self.assertIsNone(plain_app.compiled_units)


class GoHookUnitTests(_GoTestCase):
    """Go hooks compile standalone or alongside tools and stay hidden from the LLM."""

    def test_go_hook_only_agent_builds_packages_and_invokes_without_exposing_tools(self) -> None:
        """A Go agent declaring only hooks/ builds, packages, and runs via harnest.units."""
        root = write_agent(
            self.temporary / "hook_agent",
            {"hooks/before_prompt.go": GO_HOOK, "hooks/ping.go": GO_PING_HOOK},
            units="  units:\n    go:\n      mode: serve\n",
        )
        output = self.temporary / "compiled"
        manifest = compile_artifact(root, output, framework="adk")
        paths = {record["path"] for record in manifest["files"]}
        self.assertIn("source/hooks/before_prompt.go", paths)
        self.assertIn(f"source/.harnest/units/go/{PROGRAM}", paths)

        source = output / "source"
        app = compile_agent(source)
        self.assertEqual(app.managed_definition.tools, ())
        self.assertEqual(app.tasks, ())
        self.assertEqual(app.crons, ())

        units = load_compiled_units(source)
        assert units is not None
        self.addCleanup(units.close)
        self.assertEqual(registered_hooks(project_root=source), ("before_prompt", "ping"))
        self.assertEqual(
            unit_binary("go", project_root=source),
            (source / ".harnest/units/go" / PROGRAM).resolve(),
        )
        self.assertEqual(invoke_hook("ping", project_root=source), {"status": "pong"})
        sync_reply = invoke_hook("before_prompt", {"topic": "billing"}, project_root=source)
        self.assertEqual(sync_reply["topic"], "billing")
        with self.assertRaisesRegex(UnitHookError, "rejected topic"):
            invoke_hook("before_prompt", {"topic": "fail"}, project_root=source)

        async def async_roundtrip() -> tuple[dict[str, Any], dict[str, Any]]:
            """Invoke Go hooks twice asynchronously against the active serve runner."""
            with _bind_active_units(units):
                first = await ainvoke_hook("before_prompt", {"topic": "a"})
                second = await ainvoke_hook("before_prompt", {"topic": "b"})
                return first, second

        first, second = asyncio.run(async_roundtrip())
        self.assertEqual(first["pid"], second["pid"])

    def test_tools_cannot_be_invoked_through_hook_api(self) -> None:
        """Private hook invocation must reject model-callable tools declared in tools/."""
        root = write_agent(
            self.temporary / "mixed",
            {"tools/slow.go": SLOW_TOOL, "hooks/ping.go": GO_PING_HOOK},
        )
        units = load_compiled_units(root)
        assert units is not None
        self.addCleanup(units.close)
        self.assertEqual([tool.__name__ for tool in units.tools], ["slow"])
        self.assertEqual(registered_hooks(project_root=root), ("ping",))
        with self.assertRaisesRegex(UnitHookError, "no compiled hook"):
            invoke_hook("slow", project_root=root)


class _Ignore:
    """A task stand-in that accepts and discards deferrals."""

    async def defer(self, **_: Any) -> None:
        return None


if __name__ == "__main__":
    unittest.main()

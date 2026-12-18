"""Verify repository upgrade planning, rewrites and ownership checks."""

import asyncio
import os
import runpy
import tempfile
import tomllib
import unittest
from contextlib import redirect_stdout
from io import StringIO
from pathlib import Path
from unittest.mock import patch

from harnest.bundle import compile_application
from harnest.cli import main as cli_main
from harnest.upgrade import UpgradeError, apply_upgrade, plan_upgrade


class RepositoryUpgradeTests(unittest.TestCase):
    def test_offline_evals_move_with_backups_and_scoped_settings(self):
        """Preserve suite contents in every agent scope and leave sibling tests intact."""
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            self.write(root / "tests/unit/test_agent.py", "# keep\n")
            self.write(root / "subagents/helper/agent.py", "# helper\n")
            suites = {
                "evals/quality.evalset.json": '{"eval_set_id":"quality","eval_cases":[]}',
                "evals/test_config.json": "{}",
                "evals/quality.test_config.json": '{"criteria":{}}',
                "subagents/helper/evals/_README.md": "Guide",
            }
            for path, contents in suites.items():
                self.write(root / path, contents)
            plan = plan_upgrade(root)
            self.assertFalse((root / "tests/evals").exists())
            self.assertIn(("evals", "tests/evals"), [(a.path, a.destination) for a in plan.actions])
            backup = apply_upgrade(plan)
            for path, contents in suites.items():
                self.assertEqual((backup / path).read_text(), contents)
                self.assertEqual((root / path.replace("evals/", "tests/evals/")).read_text(), contents)
                self.assertFalse((root / path).exists())
            self.assertEqual((root / "tests/unit/test_agent.py").read_text(), "# keep\n")
            self.assertFalse(plan_upgrade(root).actions)

    def test_offline_eval_upgrade_blocks_unsafe_moves(self):
        """An existing destination, linked parent or changed suite blocks the whole plan."""
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            source = root / "evals/test_config.json"
            self.write(source, "{}")
            plan = plan_upgrade(root)
            self.write(source, "{}\n")
            with self.assertRaisesRegex(UpgradeError, "changed after planning"):
                apply_upgrade(plan)
            (root / "tests").symlink_to(root / "lib", target_is_directory=True)
            self.assertTrue(plan_upgrade(root).blockers)
            (root / "tests").unlink()
            self.write(root / "tests/evals/test_config.json", "preserve")
            blocked = plan_upgrade(root)
            self.assertIn("destination", " ".join(blocked.blockers))
            with self.assertRaises(UpgradeError):
                apply_upgrade(blocked)
            self.assertEqual(source.read_text(), "{}\n")
            self.assertEqual((root / "tests/evals/test_config.json").read_text(), "preserve")

    def test_evaluation_domains_upgrade_without_rebinding_authored_names(self):
        """Retain aliases, locals, comments and literals while composing API migrations."""
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            path = root / "lib" / "metrics.py"
            source = (
                "from harnest import Agent, eval_online, eval_capture as capture\n"
                "from harnest.evaluation import (\n    metric as score,  # custom metric\n)\n"
                "import harnest.eval_capture as records\n"
                "import harnest.eval_online\n"
                "import harnest as h\n"
                "from importlib import import_module as load\n"
                "loaded = load('harnest.eval_online')\n"
                "decision = harnest.eval_online.EvaluationDecision\n"
                "custom = h.evaluation.metric\n"
                "def unrelated(h): return h.evaluation\n"
                "raise RuntimeError('harnest.evaluation is plain text')\n"
            )
            self.write(path, source)
            plan = plan_upgrade(root)
            self.assertEqual(plan.blockers, ())
            self.assertEqual(path.read_text(), source)
            self.assertEqual(sum(item.path == "lib/metrics.py" for item in plan.actions), 1)
            backup = apply_upgrade(plan)
            self.assertEqual((backup / "lib" / "metrics.py").read_text(), source)
            migrated = path.read_text()
            self.assertIn("from harnest import evals as eval_online, evals as capture", migrated)
            self.assertIn("from harnest.evals import (\n    metric as score,  # custom metric", migrated)
            self.assertIn("import harnest.evals as records", migrated)
            self.assertIn("decision = harnest.evals.EvaluationDecision", migrated)
            self.assertIn("custom = h.evals.metric", migrated)
            self.assertIn('loaded = load("harnest.evals")', migrated)
            self.assertIn("def unrelated(h): return h.evaluation", migrated)
            self.assertIn("'harnest.evaluation is plain text'", migrated)
            self.assertEqual(plan_upgrade(root).actions, ())

    def test_evaluation_hooks_become_independent_in_place_functions(self):
        """Load upgraded hooks on each adapter and preserve rule-first fallback sampling."""
        from harnest.evals import EvaluationEvent
        from harnest.extension_loader import discover_extensions

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            apply_upgrade(plan_upgrade(root))
            folder = root / "lifecycle" / "quality"
            path = folder / "billing.py"
            source = (
                "from harnest import lifecycle as hooks\n"
                "from harnest.eval_online import EvaluationDecision as Decision, SQLiteEvalStore\n"
                "from harnest.eval_capture import LocalCaptureStore\n"
                "@hooks.storage.custom('archive')\n"
                "def archive(): return LocalCaptureStore('captures')\n"
                "@hooks.storage.custom('live')\n"
                "def live(): return SQLiteEvalStore('scores.db', namespace='agent')\n"
                "@hooks.evals.online(\n    store='live', revision='support-1', # keep this\n"
                "    metadata_keys=('tier',), queue_size=12,\n)\n"
                "async def choose(event):\n"
                "    return Decision.defer(metrics={'helpful': '3'})\n"
                "@hooks.evals.capture(sample_rate=1.0, store='archive')\n"
                "def retain(event): return event.failed\n"
            )
            self.write(path, source)
            plan = plan_upgrade(root)
            self.assertEqual(plan.blockers, ())
            apply_upgrade(plan)
            migrated = path.read_text()
            self.assertEqual(migrated.count("@evals.online("), 2)
            self.assertIn('name="migrated-online"', migrated)
            self.assertIn(")\nasync def choose(event):", migrated)
            self.assertIn('name="migrated-capture"', migrated)
            self.assertIn("elif event.capture_sample(1.0):", migrated)
            self.assertNotIn("class ", migrated)
            self.assertNotIn("hooks.evals", migrated)
            self.assertIn("revision='support-1', # keep this", migrated)
            self.assertIn("queue_size=12", migrated)
            self.assertEqual(plan_upgrade(root).actions, ())
            # Isolate these portable policies from the legacy agent's backend-specific plugins.
            self.write(folder / "storage.py",
                       "from harnest import lifecycle\nfrom harnest.store import MemoryStore\n"
                       "@lifecycle.storage.sessions\n@lifecycle.storage.durability\n"
                       "def state(): return MemoryStore()\n")
            for framework in ("adk", "langgraph"):
                discovered = discover_extensions(folder, framework=framework)
                policies = {item.registration_name: item.callback for item in discovered.listeners
                            if item.phase == "eval_online"}
                self.assertEqual(set(policies), {"live", "archive"})
                event = EvaluationEvent(agent_name="a", invocation_id="i", status="completed")
                failed = EvaluationEvent(agent_name="a", invocation_id="j", status="failed")
                cancelled = EvaluationEvent(agent_name="a", invocation_id="k", status="cancelled")
                capture = policies["archive"]
                with patch.dict(os.environ, HARNEST_EVAL_CAPTURE="true"):
                    self.assertEqual((capture(event).reason, capture(failed).reason), ("sample", "rule"))
                    self.assertIsNone(capture(cancelled))
                with patch.dict(os.environ, HARNEST_EVAL_CAPTURE="off"):
                    self.assertIsNone(capture(failed))
                self.assertEqual(policies["live"].__name__, "choose")
                self.assertEqual(asyncio.run(policies["live"](event)).versions, ("3",))

    def test_async_capture_upgrade_uses_environment_fallback_and_structural_projection(self):
        """Keep aliased imports and callback names independent of generated locals."""
        from harnest.evals import EvaluationEvent, ToolActivity

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            apply_upgrade(plan_upgrade(root))
            path = root / "lifecycle" / "custom.py"
            self.write(path, (
                "from harnest.lifecycle import evals as reason\n"
                "@reason.capture(store='archive')\n"
                "async def event(turn): return turn.failed\n"
            ))
            apply_upgrade(plan_upgrade(root))
            migrated = path.read_text()
            self.assertIn("from harnest import evals as reason", migrated)
            self.assertIn("@reason.online(", migrated)
            self.assertEqual(plan_upgrade(root).actions, ())
            capture = runpy.run_path(str(path))["capture_event"]
            event = EvaluationEvent(agent_name="a", invocation_id="i", status="completed",
                                    conversation_id="conversation", tool_calls=(ToolActivity("lookup"),))
            with patch.dict(os.environ, HARNEST_EVAL_CAPTURE="true", HARNEST_EVAL_CAPTURE_SAMPLE_RATE="0"):
                self.assertIsNone(asyncio.run(capture(event)))
            with patch.dict(os.environ, HARNEST_EVAL_CAPTURE="true", HARNEST_EVAL_CAPTURE_SAMPLE_RATE="1"):
                decision = asyncio.run(capture(event))
            self.assertEqual((decision.mode, decision.reason), ("capture", "sample"))
            self.assertEqual(decision.capture, {"tool_calls": event.tool_calls, "conversation_id": "conversation"})

    def test_unsafe_evaluation_hooks_block_application(self):
        """Never infer authorization for retained content or convert dynamic hook references."""
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            path = root / "lifecycle" / "evals_improvement.py"
            for declaration in (
                "@rules.capture(store='archive')\ndef save(e): return bool(e.input_text)",
                "@rules.redact\ndef retain(record): return record",
                "@rules.online(**options)\ndef choose(e): return check(e)",
                "@rules.online(store='live')\ndef choose(e): yield check(e)",
                "@rules.online(store='live')\ndef choose(e): return check(e)\nchoose = another",
                "from harnest import evals\n"
                "@evals.on_tool_call(name='migrated-online', store='live')\n"
                "def test(event): return None\n"
                "@rules.online(store='live')\ndef choose(e): return check(e)",
                "decorator = rules.online",
            ):
                with self.subTest(declaration=declaration):
                    source = "from harnest.lifecycle import evals as rules\n" + declaration + "\n"
                    self.write(path, source)
                    plan = plan_upgrade(root)
                    self.assertTrue(any("evals_improvement.py:" in error and "@harnest.evals.online" in error
                                        for error in plan.blockers), plan.blockers)
                    with self.assertRaises(UpgradeError):
                        apply_upgrade(plan)
                    self.assertEqual(path.read_text(), source)

    def test_task_storage_imports_upgrade_to_public_task_domain(self):
        """Move retired provider imports while preserving aliases and source text."""

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            apply_upgrade(plan_upgrade(root))
            path = root / "lib" / "provider.py"
            self.write(path,
                "from harnest.task_storage import TaskRecord as Job, TaskStoreConflictError\n"
                "import harnest.task_storage\n"
                "import harnest.task_storage as records\n"
                "from harnest import task_storage as storage\n"
                "# harnest.task_storage remains literal in this comment\n"
                "record_type = harnest.task_storage.TaskRecord\n"
                "aliased_type = records.TaskRecord\n"
                "root_type = storage.TaskRecord\n",
            )
            plan = plan_upgrade(root)
            self.assertFalse(plan.blockers)
            apply_upgrade(plan)
            migrated = path.read_text(encoding="utf-8")
            self.assertIn("from harnest.task import TaskRecord as Job, TaskStoreConflictError", migrated)
            self.assertIn("import harnest.task\n", migrated)
            self.assertIn("import harnest.task as records", migrated)
            self.assertIn("import harnest.task as storage", migrated)
            self.assertIn("record_type = harnest.task.TaskRecord", migrated)
            self.assertIn("# harnest.task_storage remains literal", migrated)
            self.assertEqual(plan_upgrade(root).actions, ())

    def test_task_storage_private_helpers_require_manual_upgrade(self):
        """Do not map an internal helper to a nonexistent public task export."""

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            apply_upgrade(plan_upgrade(root))
            self.write(root / "lib" / "provider.py",
                       "from harnest.task_storage import task_fingerprint\n")
            plan = plan_upgrade(root)
            self.assertTrue(any("review harnest.task_storage import task_fingerprint manually"
                                in blocker for blocker in plan.blockers))
            self.write(root / "lib" / "provider.py",
                       "import harnest.task_storage as storage\n"
                       "fingerprint = storage.task_fingerprint\n")
            plan = plan_upgrade(root)
            self.assertTrue(any("review harnest.task_storage attribute task_fingerprint manually"
                                in blocker for blocker in plan.blockers))

    def test_cron_migration_advice_preserves_supported_declarations(self):
        """Alias-aware guidance stays read-only, non-blocking, and free of arguments."""

        imports = (
            ("from harnest.cron import Cron", "Cron"),
            ("from harnest.cron import Cron as Schedule", "Schedule"),
            ("from harnest import cron", "cron.Cron"),
            ("from harnest import cron as schedules", "schedules.Cron"),
            ("import harnest.cron", "harnest.cron.Cron"),
            ("import harnest.cron as schedules", "schedules.Cron"),
            ("import harnest as h", "h.cron.Cron"),
        )
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            apply_upgrade(plan_upgrade(root))
            for statement, constructor in imports:
                with self.subTest(statement=statement):
                    source = (statement + "\nraise RuntimeError('must not import')\n"
                              + f"daily = {constructor}('0 9 * * *', task=deliver, arguments={{'secret': 'private-payload'}})\n")
                    self.write(root / "cron" / "daily.py", source)
                    plan = plan_upgrade(root)
                    self.assertEqual((plan.actions, plan.blockers), ((), ()))
                    self.assertEqual(len(plan.notes), 1)
                    self.assertIn("cron/daily.py:3:", plan.notes[0])
                    self.assertIn("Cron(...) remains supported", plan.notes[0])
                    self.assertIn("Conversion changes the task identity", plan.notes[0])
                    self.assertNotIn("private-payload", plan.notes[0])
                    self.assertEqual(plan.public()["notes"], list(plan.notes))
                    self.assertIsNone(apply_upgrade(plan))
                    self.assertEqual((root / "cron" / "daily.py").read_text(), source)

    def test_cron_advice_composes_with_required_import_migration(self):
        """Legacy imports migrate once while supported constructors remain unchanged."""

        import json

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            source = "from harnest import Agent, Cron as Schedule\ndaily = Schedule('0 9 * * *', task=deliver)\n"
            self.write(root / "cron" / "daily.py", source)
            plan = plan_upgrade(root)
            self.assertEqual(plan.blockers, ())
            self.assertEqual(len(plan.notes), 1)
            self.assertIn("cron/daily.py:2:", plan.notes[0])
            backup = apply_upgrade(plan)
            self.assertEqual((backup / "cron" / "daily.py").read_text(), source)
            self.assertEqual(json.loads((backup / "plan.json").read_text())["notes"], list(plan.notes))
            migrated = (root / "cron" / "daily.py").read_text()
            self.assertIn("from harnest.cron import Cron as Schedule", migrated)
            self.assertIn("daily = Schedule('0 9 * * *', task=deliver)", migrated)
            self.assertEqual(plan_upgrade(root).actions, ())
            for arguments in ([], ["--apply"]):
                stdout = StringIO()
                with redirect_stdout(stdout):
                    result = cli_main(["upgrade", str(root), *arguments])
                self.assertEqual(result, 0)
                self.assertIn("Optional migrations:", stdout.getvalue())
                self.assertIn("@cron(", stdout.getvalue())
                self.assertEqual((root / "cron" / "daily.py").read_text(), migrated)

    def test_cron_advice_ignores_new_decorators_and_unrelated_types(self):
        """Only recognized Harnest constructor calls warrant migration guidance."""

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            apply_upgrade(plan_upgrade(root))
            self.write(root / "cron" / "daily.py",
                       "from harnest.cron import cron\n"
                       "@cron('0 9 * * *')\ndef daily():\n    '''Scheduled work.'''\n")
            self.write(root / "lib" / "other.py",
                       "from unrelated import Cron\nvalue = Cron()\n")
            self.write(root / ".venv" / "old.py",
                       "from harnest.cron import Cron\nvalue = Cron()\n")
            self.assertEqual(plan_upgrade(root).notes, ())

    def test_python_minimum_common_requirement_shapes(self):
        """Preserve broad policy and move only supported minor-specific constraints."""
        from harnest.upgrade_python import _project_source

        cases = {
            "": ">=3.11",
            ">=3.10": ">=3.11",
            ">=3.10,<3.11": "<3.12,>=3.11",
            "==3.10.*": "==3.11.*,>=3.11",
            "~=3.10.0": ">=3.11,~=3.11.0",
            ">=3.10,!=3.13.*,<4": "!=3.13.*,<4,>=3.11",
        }
        for value, expected in cases.items():
            with self.subTest(value=value):
                field = f"requires-python = '{value}' # preserve\n" if value else ""
                result = _project_source('[project]\n' + field + 'name = "legacy"\n')
                self.assertEqual(tomllib.loads(result)["project"]["requires-python"], expected)
                if value:
                    self.assertIn('# preserve', result)
        with self.assertRaisesRegex(UpgradeError, "excludes Python 3.11"):
            _project_source('[project]\nrequires-python = "==3.10.9"\n')

    def test_python_minimum_migration_composes_with_legacy_dependencies(self):
        """One backed-up migration updates old runtime and generated dependency metadata."""
        import yaml

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            config = root / "config.yaml"
            original = config.read_text().replace('version: "3.12"', 'version: "3.10" # selected runtime')
            config.write_text(original)
            plan = plan_upgrade(root)
            self.assertEqual(plan.blockers, ())
            self.assertEqual(config.read_text(), original)
            self.assertEqual(len([a for a in plan.actions if a.path == "config.yaml"]), 1)
            backup = apply_upgrade(plan)
            self.assertEqual((backup / "config.yaml").read_text(), original)
            self.assertEqual(yaml.safe_load(config.read_text())["spec"]["runtime"]["version"], "3.11")
            self.assertIn('# selected runtime', config.read_text())
            project = tomllib.loads((root / "pyproject.toml").read_text())["project"]
            self.assertEqual(project["requires-python"], "<3.12,>=3.11")
            self.assertIn("httpx>=0.28,<1", project["dependencies"])
            self.assertEqual(plan_upgrade(root).actions, ())

    def test_python_minimum_preserves_existing_project_and_checks_stale_plans(self):
        """Current projects retain custom bounds, comments, dependencies, and source checks."""
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            apply_upgrade(plan_upgrade(root))
            config = root / "config.yaml"
            config.write_text(config.read_text().replace('version: "3.12"', 'version: "3.10"'))
            project = root / "pyproject.toml"
            original = '[project]\nname = "legacy"\nrequires-python = ">=3.10,<4,!=3.13.*" # policy\ndependencies = ["httpx>=0.28,<1"]\n\n[tool.example]\nrequires-python = "unchanged"\n'
            project.write_text(original)
            plan = plan_upgrade(root)
            self.assertEqual(plan.blockers, ())
            project.write_text(original + '# concurrent edit\n')
            with self.assertRaisesRegex(UpgradeError, "changed after planning"):
                apply_upgrade(plan)
            self.assertIn('version: "3.10"', config.read_text())
            project.write_text(original)
            backup = apply_upgrade(plan_upgrade(root))
            result = tomllib.loads(project.read_text())
            self.assertEqual(result["project"]["requires-python"], "!=3.13.*,<4,>=3.11")
            self.assertEqual(result["project"]["dependencies"], ["httpx>=0.28,<1"])
            self.assertEqual(result["tool"]["example"]["requires-python"], "unchanged")
            self.assertIn('# policy', project.read_text())
            self.assertEqual((backup / "pyproject.toml").read_text(), original)
            self.assertEqual(plan_upgrade(root).actions, ())

    def test_python_minimum_custom_exclusion_blocks_all_writes(self):
        """Never override an explicit exclusion of the replacement interpreter."""
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            apply_upgrade(plan_upgrade(root))
            config = root / "config.yaml"
            original = config.read_text().replace('version: "3.12"', 'version: "3.10"')
            config.write_text(original)
            project = root / "pyproject.toml"
            project.write_text('[project]\nrequires-python = ">=3.10,!=3.11.*"\n')
            plan = plan_upgrade(root)
            self.assertTrue(any("excludes Python 3.11" in b for b in plan.blockers))
            with self.assertRaisesRegex(UpgradeError, "manual blockers"):
                apply_upgrade(plan)
            self.assertEqual(config.read_text(), original)

    def test_retired_model_requires_explicit_transport_migration(self):
        """Do not silently reroute a legacy agent or rewrite its credential mapping."""
        sources = (
            "from harnest.model import OllamaModel as Model\nmodel = Model.from_environment()\n",
            "from harnest import OllamaModel\n",
            "import harnest.model as models\nmodel = models.OllamaModel()\n",
        )
        for source in sources:
            with self.subTest(source=source), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                self.legacy_agent(root)
                self.write(root / "agent.py", source)
                plan = plan_upgrade(root)
                self.assertTrue(any("OllamaModel was removed" in blocker for blocker in plan.blockers))
                with self.assertRaisesRegex(UpgradeError, "manual blockers"):
                    apply_upgrade(plan)
                self.assertEqual((root / "agent.py").read_text(), source)

    def test_studio_receipts_merge_into_the_single_pack_lock(self):
        """Version 1 locks become version 2 and studio-packs.lock is folded in, then removed."""

        import json

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            apply_upgrade(plan_upgrade(root))
            receipt = {"version": "1.0.0", "digest": "d", "files": {"tools/x.py": "e"}}
            self.write(root / "harnest-packs.lock", json.dumps({"version": 1, "packs": {"acme": 2}, "claims": []}))
            self.write(root / "studio-packs.lock", json.dumps({"version": 1, "resources": {"support/x": receipt}}))
            plan = plan_upgrade(root)
            self.assertFalse(plan.blockers)
            self.assertTrue(any("Breaking change" in warning and "acme" in warning for warning in plan.warnings))
            self.assertEqual({(a.kind, a.path) for a in plan.actions if "packs.lock" in a.path},
                             {("rewrite", "harnest-packs.lock"), ("delete", "studio-packs.lock")})
            apply_upgrade(plan)
            lock = json.loads((root / "harnest-packs.lock").read_text())
            self.assertEqual(lock, {"version": 2, "packs": {"acme": 2}, "claims": [], "resources": {"support/x": receipt}})
            self.assertFalse((root / "studio-packs.lock").exists())
            current = plan_upgrade(root)
            self.assertFalse([a for a in current.actions if "packs.lock" in a.path])
            # Nothing is left to migrate, so the warning must not come back.
            self.assertFalse([warning for warning in current.warnings if "Breaking change" in warning])

            # A Studio-only agent gets a new lock that holds just the receipts.
            (root / "harnest-packs.lock").unlink()
            self.write(root / "studio-packs.lock", json.dumps({"version": 1, "resources": {"support/x": receipt}}))
            apply_upgrade(plan_upgrade(root))
            self.assertEqual(json.loads((root / "harnest-packs.lock").read_text())["resources"], {"support/x": receipt})

            self.write(root / "studio-packs.lock", "not json")
            self.assertTrue(any("studio-packs.lock" in item for item in plan_upgrade(root).blockers))

    def write(self, path: Path, value: str) -> None:
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(value, encoding="utf-8")

    def legacy_agent(self, root: Path, *, framework: str = "adk") -> None:
        self.write(
            root / "config.yaml",
            "apiVersion: harnest.dev/v1alpha1\n"
            "kind: Agent\n"
            "metadata:\n  name: legacy\n"
            "spec:\n"
            "  entrypoint: agent:root_agent\n"
            f"  framework:\n    name: {framework}\n    mode: managed\n"
            "  runtime:\n    version: \"3.12\"\n"
            "    requirementsFile: requirements.txt\n"
            "  resources:\n    cpu: \"1\"\n    memory: 1Gi\n",
        )
        self.write(
            root / "agent.py",
            "from harnest.agent import Agent\n"
            "root_agent = Agent(name='legacy', model='test/model')\n",
        )
        self.write(root / "instructions.md", "Legacy instructions.\n")
        self.write(
            root / "requirements.txt",
            "google-adk[eval,mcp]>=2.8,<3\nhttpx>=0.28,<1\n",
        )
        self.write(
            root / "agent-card.yaml",
            "name: Legacy\ndescription: Legacy agent.\n",
        )
        self.write(
            root / "mcp_servers" / "catalog.py",
            "from harnest.mcp import MCPClient\n\n"
            "catalog = MCPClient.streamable_http('http://catalog.test/mcp')\n",
        )
        self.write(
            root / "extensions" / "audit" / "lifecycle.py",
            "from harnest.extension import DROP_EVENT, Extension\n\n"
            "def before(context, request):\n"
            "    return request\n\n"
            "def event(context, value):\n"
            "    return DROP_EVENT if value.get('private') else value\n\n"
            "extension = Extension(\n"
            "    name='audit', before_invoke=before, on_event=event\n"
            ")\n",
        )
        self.write(
            root / "extensions" / "audit" / "adk.py",
            "from google.adk.plugins.base_plugin import BasePlugin\n"
            "extension = BasePlugin(name='audit')\n",
        )
        self.write(
            root / "extensions" / "audit" / "langgraph.py",
            "extension = object()\n",
        )

    def test_plan_is_read_only_and_lists_destructive_contract_changes(self):
        """Plan required migrations without adding optional server defaults."""
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            before = {
                path.relative_to(root).as_posix(): path.read_bytes()
                for path in root.rglob("*")
                if path.is_file()
            }

            plan = plan_upgrade(root)

            after = {
                path.relative_to(root).as_posix(): path.read_bytes()
                for path in root.rglob("*")
                if path.is_file()
            }
        self.assertEqual(before, after)
        self.assertEqual(plan.blockers, ())
        operations = {(item.kind, item.path, item.destination) for item in plan.actions}
        self.assertIn(("move", "mcp_servers", "mcp"), operations)
        self.assertNotIn(("create", "server.yaml", None), operations)
        self.assertIn(("create", "harnest.lock", None), operations)
        self.assertIn(("create", "lib/storage.py", None), operations)
        self.assertIn(("create", "extensions/storage.py", None), operations)
        self.assertIn(
            ("move", "extensions/audit/langgraph.py", "extensions/audit/_langgraph.py"),
            operations,
        )

    def test_apply_backs_up_and_migrates_mcp_and_lifecycle_source(self):
        """Keep backups and finish migrations without creating redundant server YAML."""
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            plan = plan_upgrade(root)

            backup = apply_upgrade(plan)

            self.assertIsNotNone(backup)
            self.assertTrue((backup / "plan.json").is_file())
            self.assertTrue((backup / "mcp_servers" / "catalog.py").is_file())
            self.assertFalse((root / "mcp_servers").exists())
            mcp = (root / "mcp" / "catalog.py").read_text(encoding="utf-8")
            self.assertIn("def client():", mcp)
            lifecycle = (root / "lifecycle" / "audit" / "lifecycle.py").read_text(
                encoding="utf-8"
            )
            self.assertIn("from harnest import lifecycle", lifecycle)
            self.assertIn("from harnest.lifecycle import DROP_EVENT", lifecycle)
            self.assertIn("@lifecycle.agent.before", lifecycle)
            self.assertIn("@lifecycle.agent.on_event", lifecycle)
            self.assertNotIn("Extension(", lifecycle)
            native = (root / "lifecycle" / "audit" / "adk.py").read_text(
                encoding="utf-8"
            )
            self.assertIn("@_harnest_lifecycle.framework_extension", native)
            self.assertTrue((root / "lifecycle" / "audit" / "_langgraph.py").is_file())
            self.assertFalse((root / "server.yaml").exists())
            self.assertTrue((root / "harnest.lock").is_file())
            self.assertFalse((root / "requirements.txt").exists())
            pyproject = (root / "pyproject.toml").read_text(encoding="utf-8")
            self.assertIn('"httpx>=0.28,<1"', pyproject)
            self.assertNotIn("google-adk", pyproject)
            self.assertIn("dependencyFile: pyproject.toml", (root / "config.yaml").read_text(encoding="utf-8"))
            self.assertEqual(plan_upgrade(root).actions, ())
            with patch.dict(os.environ, {}, clear=False):
                application = compile_application(
                    root,
                    entrypoint="agent:root_agent",
                    framework="adk",
                    mode="managed",
                )
            self.assertEqual(
                [listener.phase for listener in application.lifecycle_extensions],
                ["before_invoke", "on_event"],
            )
            self.assertIsNotNone(application.session_store)
            self.assertIsNone(application.checkpointer)
            self.assertIsNone(application.durability_store)

    def test_manual_blocker_prevents_every_write(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            self.write(root / "mcp" / "existing.py", "def client(): return None\n")
            plan = plan_upgrade(root)

            with self.assertRaisesRegex(UpgradeError, "manual blockers"):
                apply_upgrade(plan)

            self.assertFalse((root / "server.yaml").exists())
            self.assertTrue((root / "mcp_servers").is_dir())

    def test_session_only_storage_needs_no_durability(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            self.write(
                root / "extensions" / "storage.py",
                "from harnest.lifecycle import lifecycle\n"
                "@lifecycle.session_store\n"
                "def session_store(): return object()\n",
            )

            plan = plan_upgrade(root)

        self.assertFalse(plan.blockers)

    def test_upgrade_merges_separate_factories_for_one_shared_binding(self):
        """Several thin wrappers around one provider are unambiguous."""

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            roles = ("sessions", "checkpoints", "tasks", "cron")
            self.write(root / "extensions" / "storage.py",
                       "from harnest import lifecycle\nfrom harnest.store import MemoryStore\n"
                       "shared = MemoryStore()\n" + "".join(
                           f"@lifecycle.storage.{role}\ndef {role}(): return shared\n" for role in roles))
            apply_upgrade(plan_upgrade(root))
            text = (root / "lifecycle" / "storage.py").read_text()
            self.assertEqual(text.count("@lifecycle.storage.durability"), 1)
            self.assertEqual(text.count("@lifecycle.storage."), 2)
            self.assertEqual(plan_upgrade(root).actions, ())

    def test_upgrade_requires_migration_of_durability_yaml(self):
        """An old memory checkpoint decorator must not override configured SQLite."""

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            config = root / "config.yaml"
            config.write_text(config.read_text() + "  durability: {store: sqlite}\n")
            self.write(root / "extensions" / "storage.py",
                       "from harnest import lifecycle\nfrom harnest.store import MemoryStore\n"
                       "@lifecycle.storage.sessions\n@lifecycle.storage.checkpoints\n"
                       "def state(): return MemoryStore()\n")
            plan = plan_upgrade(root)
            self.assertIn("@lifecycle.storage.durability", " ".join(plan.blockers))
            self.assertIn("store: sqlite", config.read_text())

    def test_upgrade_preserves_explicit_order_below_legacy_role(self) -> None:
        """Collapsing decorators must preserve registration order."""
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            policy = '@lifecycle.storage.durability(order=45)'
            self.write(
                root / "extensions" / "storage.py",
                "from harnest import lifecycle\nfrom harnest.store import MemoryStore\n"
                "@lifecycle.storage.sessions\n@lifecycle.storage.checkpoints\n"
                f"{policy}\ndef state(): return MemoryStore()\n",
            )
            apply_upgrade(plan_upgrade(root))
            text = (root / "lifecycle" / "storage.py").read_text()
            self.assertIn(policy, text)
            self.assertNotIn("@lifecycle.storage.checkpoints", text)
            self.assertEqual(text.count("@lifecycle.storage.durability"), 1)

    def test_durability_upgrade_collapses_worker_roles_and_warns_before_cutover(self):
        """Migrate the generated session and queue factories without importing them."""

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            self.write(root / "extensions" / "storage.py",
                       "from harnest import lifecycle as hooks\n"
                       "from harnest.store import MemoryStore\n"
                       "from harnest.task import PostgresTaskStore\n"
                       "@hooks.storage.sessions\n@hooks.storage.checkpoints\n"
                       "def state(): return MemoryStore()\n"
                       "@hooks.storage.tasks\n@hooks.storage.cron\n"
                       "def work(): return PostgresTaskStore('unused')\n")
            plan = plan_upgrade(root)
            self.assertFalse(plan.blockers)
            self.assertIn("in-flight runs", " ".join(plan.warnings))
            apply_upgrade(plan)
            text = (root / "lifecycle" / "storage.py").read_text()
            self.assertEqual(text.count("@hooks.storage.durability"), 1)
            self.assertNotIn("@hooks.storage.checkpoints", text)
            self.assertIn("from harnest.store import PostgresStore as PostgresTaskStore", text)
            self.assertEqual(plan_upgrade(root).actions, ())

    def test_new_storage_path_after_planning_invalidates_apply(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            plan = plan_upgrade(root)
            self.write(root / "lib" / "storage.py", "authored = True\n")

            with self.assertRaisesRegex(UpgradeError, "changed after planning"):
                apply_upgrade(plan)

            self.assertEqual(
                (root / "lib" / "storage.py").read_text(encoding="utf-8"),
                "authored = True\n",
            )
            self.assertFalse((root / ".harnest").exists())

    def test_unmappable_legacy_extensions_are_manual_blockers(self):
        cases = (
            (
                "extension = Extension(name='first')\n"
                "extension = Extension(name='second')\n",
                "exactly one legacy Extension",
            ),
            (
                "def before(context, request): return request\n"
                "extension = Extension('audit', before_invoke=before)\n",
                "positional Extension arguments",
            ),
        )
        for declaration, message in cases:
            with (
                self.subTest(message=message),
                tempfile.TemporaryDirectory() as directory,
            ):
                root = Path(directory)
                self.legacy_agent(root)
                path = root / "extensions" / "audit" / "lifecycle.py"
                self.write(
                    path,
                    "from harnest.extension import Extension\n" + declaration,
                )

                plan = plan_upgrade(root)

            self.assertTrue(any(message in value for value in plan.blockers))

    def test_nested_legacy_requirements_are_a_manual_blocker(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            self.write(root / "requirements.txt", "-r private-requirements.txt\n")

            plan = plan_upgrade(root)

        self.assertTrue(
            any("dependency option requires manual migration" in value for value in plan.blockers)
        )

    def test_stale_plan_fails_before_creating_backup_or_rewriting_source(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            plan = plan_upgrade(root)
            mcp_path = root / "mcp_servers" / "catalog.py"
            mcp_before = mcp_path.read_text(encoding="utf-8")
            self.write(root / "mcp_servers" / "_late-note.md", "changed\n")

            with self.assertRaisesRegex(UpgradeError, "changed after planning"):
                apply_upgrade(plan)

            self.assertEqual(mcp_path.read_text(encoding="utf-8"), mcp_before)
            self.assertFalse((root / ".harnest").exists())

    def test_older_project_lock_is_rewritten_and_backed_up(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            self.write(
                root / "harnest.lock",
                "apiVersion: harnest.dev/v1alpha1\n"
                "kind: ProjectLock\n"
                "projectSchema: 0\n",
            )

            plan = plan_upgrade(root)
            lock_action = next(
                item for item in plan.actions if item.path == "harnest.lock"
            )
            backup = apply_upgrade(plan)

            self.assertEqual(lock_action.kind, "rewrite")
            self.assertIn(
                "projectSchema: 0",
                (backup / "harnest.lock").read_text(encoding="utf-8"),
            )
            self.assertIn(
                "projectSchema: 8",
                (root / "harnest.lock").read_text(encoding="utf-8"),
            )

    def test_plugins_directory_is_renamed_to_agent_plugins_with_backup(self):
        """Rename plugins/ to agent-plugins/, preserve backups, and remain idempotent."""

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            manifest = (
                '{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json",'
                '"name":"warehouse"}\n'
            )
            self.write(root / "plugins" / "warehouse" / "plugin.json", manifest)
            self.write(root / "plugins" / "_README.md", "# Agent Plugins\n")

            plan = plan_upgrade(root)
            self.assertFalse(plan.blockers)
            self.assertIn(
                ("relocate_agent_plugins", "plugins", "agent-plugins"),
                {(item.kind, item.path, item.destination) for item in plan.actions},
            )
            backup = apply_upgrade(plan)

            self.assertFalse((root / "plugins").exists())
            self.assertEqual(
                (root / "agent-plugins" / "warehouse" / "plugin.json").read_text(encoding="utf-8"),
                manifest,
            )
            self.assertEqual(
                (root / "agent-plugins" / "_README.md").read_text(encoding="utf-8"),
                "# Agent Plugins\n",
            )
            self.assertEqual(
                (backup / "plugins" / "warehouse" / "plugin.json").read_text(encoding="utf-8"),
                manifest,
            )
            self.assertFalse(plan_upgrade(root).actions)

    def test_plugins_rename_blocks_when_agent_plugins_already_exists(self):
        """Refuse to overwrite or silently merge when both plugins/ and agent-plugins/ exist."""

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            manifest = (
                '{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json",'
                '"name":"warehouse"}\n'
            )
            self.write(root / "plugins" / "warehouse" / "plugin.json", manifest)
            self.write(root / "agent-plugins" / "other" / "plugin.json", manifest)

            plan = plan_upgrade(root)
            self.assertTrue(
                any("both plugins/ and agent-plugins/ exist" in item for item in plan.blockers),
                plan.blockers,
            )
            with self.assertRaisesRegex(UpgradeError, "blockers"):
                apply_upgrade(plan)
            self.assertTrue((root / "plugins" / "warehouse" / "plugin.json").is_file())
            self.assertFalse((root / ".harnest").exists())

    def test_plugins_rename_refuses_destination_created_after_plan(self):
        """Fail without mutating if agent-plugins/ appears after read-only planning."""

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            self.write(
                root / "plugins" / "warehouse" / "plugin.json",
                '{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json","name":"warehouse"}\n',
            )

            plan = plan_upgrade(root)
            self.assertFalse(plan.blockers)
            (root / "agent-plugins").mkdir()
            with self.assertRaisesRegex(UpgradeError, "destination changed"):
                apply_upgrade(plan)
            self.assertTrue((root / "plugins" / "warehouse" / "plugin.json").is_file())
            self.assertFalse((root / ".harnest").exists())

    def test_plugins_rename_blocks_nested_symlink(self):
        """Reject symlinks inside plugins/ rather than copying or moving linked trees."""

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            self.write(
                root / "plugins" / "warehouse" / "plugin.json",
                '{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json","name":"warehouse"}\n',
            )
            outside = root.parent / "outside.txt"
            outside.write_text("secret\n", encoding="utf-8")
            (root / "plugins" / "warehouse" / "link.txt").symlink_to(outside)

            plan = plan_upgrade(root)
            self.assertTrue(
                any("symlink" in item for item in plan.blockers),
                plan.blockers,
            )

    def test_output_policy_source_is_migrated_to_the_strict_contract(self):
        """Carry released strings, positional calls, and the removed type alias."""

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            path = root / "extensions" / "output.py"
            self.write(
                path,
                "from harnest.lifecycle import lifecycle\n"
                "from harnest.output import OutputPolicy, SubagentMessageMode\n\n"
                "def typed(value: SubagentMessageMode) -> SubagentMessageMode:\n"
                "    return value\n\n"
                "fallback = OutputPolicy(\n"
                "    subagent_messages='suppress',\n"
                "    thinking='include',\n"
                "    agent_metadata='normalized',\n"
                ")\n\n"
                "@lifecycle.output\n"
                "def output():\n"
                "    return OutputPolicy(\n"
                "        'include', 'suppress', 'raw', True, 'suppress'\n"
                "    )\n",
            )

            plan = plan_upgrade(root)
            action = next(item for item in plan.actions if item.path == "extensions/output.py")
            apply_upgrade(plan)
            migrated = (root / "lifecycle" / "output.py").read_text(encoding="utf-8")

            self.assertIn("migrate OutputPolicy", action.detail)
            self.assertIn(
                "from harnest.output import OutputPolicy, AgentMetadataMode",
                migrated,
            )
            self.assertIn("def typed(value: bool) -> bool:", migrated)
            self.assertIn("subagent_messages=True", migrated)
            self.assertIn("thinking=False", migrated)
            self.assertIn("agent_metadata=AgentMetadataMode.RAW", migrated)
            self.assertIn("persist_raw_agent_metadata=True", migrated)
            self.assertIn("tool_activity=False", migrated)
            self.assertIn("subagent_messages=False", migrated)
            self.assertIn("thinking=True", migrated)
            self.assertIn("agent_metadata=AgentMetadataMode.NORMALIZED", migrated)
            self.assertNotIn("SubagentMessageMode", migrated)
            self.assertEqual(plan_upgrade(root).actions, ())

    def test_authoring_namespaces_are_migrated_across_the_project(self):
        """Move compatibility into upgrade instead of retaining runtime aliases."""

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            self.write(
                root / "tools" / "memory.py",
                "from harnest import Agent, MCPClient as Client, context, tool\n"
                "from harnest.context import ContextResourceError, context\n\n"
                "@context('memory')\n"
                "def memory(): return object()\n",
            )
            self.write(
                root / "extensions" / "storage.py",
                "from harnest.lifecycle import lifecycle\n\n"
                "@lifecycle.session_store\n"
                "@lifecycle.checkpointer\n"
                "def storage(): return object()\n\n"
                "@lifecycle.asset_store\n"
                "def assets(): return object()\n\n"
                "@lifecycle.asset_store()\n"
                "def default_assets(): return object()\n\n"
                "@lifecycle.asset_store(order=3)\n"
                "def ordered_assets(): return object()\n",
            )
            self.write(
                root / "models" / "hooks.py",
                "import harnest\n\n"
                "@harnest.lifecycle.before_model\n"
                "def before_model(context, request): return request\n\n"
                "@harnest.context('cache')\n"
                "def cache(): return object()\n",
            )
            self.write(
                root / "tests" / "unit" / "test_tool_imports.py",
                "from harnest.tool import ClientToolError, client_tool, tool\n"
                "import harnest.tool\n"
                "import harnest.tool as agent_tools\n\n"
                "decorator = harnest.tool.tool\n"
                "aliased_decorator = agent_tools.tool\n",
            )
            self.write(
                root / "tests" / "unit" / "test_approval_imports.py",
                "from harnest.approval import ApprovalPolicy\n"
                "from harnest import approval, request_human_approval\n"
                "import harnest.approval\n"
                "import harnest.approval as approvals\n\n"
                "policy = harnest.approval.ApprovalPolicy\n"
                "aliased_policy = approvals.ApprovalPolicy\n",
            )

            apply_upgrade(plan_upgrade(root))

            tool = (root / "tools" / "memory.py").read_text(encoding="utf-8")
            storage = (root / "lifecycle" / "storage.py").read_text(encoding="utf-8")
            hooks = (root / "models" / "hooks.py").read_text(encoding="utf-8")
            tool_imports = (
                root / "tests" / "unit" / "test_tool_imports.py"
            ).read_text(encoding="utf-8")
            approval_imports = (
                root / "tests" / "unit" / "test_approval_imports.py"
            ).read_text(encoding="utf-8")
            self.assertIn("from harnest import context", tool)
            self.assertIn("from harnest.agent import Agent, tool", tool)
            self.assertIn("from harnest.mcp import MCPClient as Client", tool)
            self.assertIn("from harnest.context import ContextResourceError", tool)
            self.assertIn("@context.provider('memory')", tool)
            self.assertIn("from harnest import lifecycle", storage)
            self.assertIn("@lifecycle.storage.sessions", storage)
            self.assertIn("@lifecycle.storage.durability", storage)
            self.assertEqual(
                storage.count('@lifecycle.storage.assets("default")'), 2
            )
            self.assertIn(
                '@lifecycle.storage.assets("default", order=3)', storage
            )
            self.assertIn("@harnest.lifecycle.model.before", hooks)
            self.assertIn("@harnest.context.provider('cache')", hooks)
            self.assertIn(
                "from harnest.agent import ClientToolError, client_tool, tool",
                tool_imports,
            )
            self.assertIn("import harnest.agent", tool_imports)
            self.assertIn("import harnest.agent as agent_tools", tool_imports)
            self.assertIn("decorator = harnest.agent.tool", tool_imports)
            self.assertIn("aliased_decorator = agent_tools.tool", tool_imports)
            self.assertIn(
                "from harnest.agent.approval import ApprovalPolicy",
                approval_imports,
            )
            self.assertIn("from harnest.agent import approval", approval_imports)
            self.assertIn(
                "from harnest.agent.approval import request_human_approval",
                approval_imports,
            )
            self.assertIn("import harnest.agent.approval\n", approval_imports)
            self.assertIn(
                "import harnest.agent.approval as approvals", approval_imports
            )
            self.assertIn(
                "policy = harnest.agent.approval.ApprovalPolicy",
                approval_imports,
            )
            self.assertIn("aliased_policy = approvals.ApprovalPolicy", approval_imports)

    def test_runtime_plugin_imports_are_rewritten_as_extensions(self):
        """Move every retired executable-plugin import without changing local names."""

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            path = root / "tests" / "unit" / "test_extension_imports.py"
            self.write(
                path,
                "from harnest.plugins import Plugin, PluginContext\n"
                "from harnest.plugins.clock import plugin\n"
                "from harnest.context import plugins\n"
                "from harnest import context\n"
                "from harnest import plugins as root_plugins\n"
                "import harnest.plugins\n"
                "import harnest.plugins.clock as clock_plugin\n\n"
                "extension_type = harnest.plugins.Plugin\n"
                "view = context.plugins('clock')\n",
            )

            apply_upgrade(plan_upgrade(root))

            migrated = path.read_text(encoding="utf-8")
            self.assertIn(
                "from harnest.extensions import Extension as Plugin, "
                "ExtensionContext as PluginContext",
                migrated,
            )
            self.assertIn(
                "from harnest.extensions.clock import extension as plugin", migrated
            )
            self.assertIn(
                "from harnest.context import extensions as plugins", migrated
            )
            self.assertIn(
                "from harnest import extensions as root_plugins", migrated
            )
            self.assertIn("import harnest.extensions\n", migrated)
            self.assertIn("import harnest.extensions.clock as clock_plugin", migrated)
            self.assertIn("extension_type = harnest.extensions.Extension", migrated)
            self.assertIn("view = context.extensions('clock')", migrated)
            self.assertEqual(plan_upgrade(root).actions, ())

    def test_flat_root_star_import_is_a_manual_blocker(self):
        """Refuse to guess which public domains an authored star import needs."""

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            self.write(root / "agent.py", "from harnest import *\n")

            plan = plan_upgrade(root)

        self.assertTrue(
            any("explicit domain imports" in value for value in plan.blockers)
        )

    def test_ambiguous_output_policy_expansion_is_a_manual_blocker(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            self.write(
                root / "extensions" / "output.py",
                "from harnest.output import OutputPolicy\n"
                "policy = OutputPolicy(**{'thinking': 'include'})\n",
            )

            plan = plan_upgrade(root)

        self.assertTrue(
            any("OutputPolicy **kwargs require manual migration" in value for value in plan.blockers)
        )

    def test_current_repository_is_idempotent(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root, framework="langgraph")
            (root / "extensions" / "audit" / "adk.py").unlink()
            apply_upgrade(plan_upgrade(root))

            second = plan_upgrade(root)

        self.assertEqual(second.actions, ())
        self.assertEqual(second.blockers, ())

    def test_cli_prints_effective_plan_before_reporting_destructive_apply(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.legacy_agent(root)
            stdout = StringIO()

            with redirect_stdout(stdout):
                result = cli_main(["upgrade", str(root), "--apply"])

        output = stdout.getvalue()
        self.assertEqual(result, 0)
        self.assertLess(output.index("plan (applying)"), output.index("Upgrade applied"))


if __name__ == "__main__":
    unittest.main()

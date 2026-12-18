"""Exercise shared component validation, pack planning and one judge across evaluation paths."""

import argparse
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch

from fastapi.testclient import TestClient

from harnest._eval_components import command_selection, evaluation_scope, selected_exporters
from harnest._eval_runner_config import EvaluationSpec
from harnest.authoring import ProjectPlanner, apply_project_plan, load_pack
from harnest.authoring.filesystem import snapshot
from harnest.bundle import compile_artifact
from harnest.frameworks.registry import framework_names
from harnest.judges import Judge
from harnest.runtime import create_fastapi_app
from test_eval_custom_service import _write_agent

ROOT = Path(__file__).resolve().parents[2]
CASES = json.loads((ROOT / "tests/fixtures/evaluation-config.json").read_text())
PACK = ROOT / "examples/packs/quality-kit"


class SelectionTests(unittest.TestCase):
    def setUp(self):
        """Combine the valid declarations from the Go validation cases."""
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.project = self.root / "project"
        self.project.mkdir()
        self.config = {**CASES[0]["evaluation"], **CASES[2]["evaluation"]}
        self.config["exporters"] = [*CASES[1]["evaluation"]["exporters"], *self.config["exporters"]]
        (self.project / "config.yaml").write_text(json.dumps({"spec": {"evaluation": self.config}}))

    def test_shared_validation(self):
        """Keep the same accepted documents and runner order as the Go loader."""
        for case in CASES:
            with self.subTest(case=case["name"]):
                if case["valid"]:
                    spec = EvaluationSpec.model_validate(case["evaluation"])
                    self.assertEqual([item.name for item in spec.runners], case["runners"])
                else:
                    with self.assertRaises(ValueError):
                        EvaluationSpec.model_validate(case["evaluation"])

    def test_reject_invalid_selections_before_import(self):
        """Refuse invalid or conflicting restrictions before running any package."""
        cases = (
            {"eval_runner": ["unknown"]}, {"eval_runner": ["regression", "regression"]},
            {"eval_judge": ["missing=rules"]}, {"eval_judge": ["invoice_steps=missing"]},
            {"eval_judge": ["invoice_steps=rules"] * 2}, {"eval_judge": ["invoice_steps=mod:factory"]},
            {"eval_exporter": ["archive"], "no_eval_export": True},
            {"eval_exporter": ["archive"], "evals": False},
        )
        for flags in cases:
            with self.subTest(flags=flags), self.assertRaises(ValueError):
                with command_selection(argparse.Namespace(**flags)), evaluation_scope(self.project, "offline"):
                    self.fail("invalid selection")
        for flags in ({"eval_exporter": ["archive"]}, {"eval_runner": ["regression"]}):
            with self.assertRaises(ValueError), command_selection(argparse.Namespace(**flags)):
                with evaluation_scope(self.project, "online"):
                    self.fail("offline-only selection")

    def test_restrict_in_declaration_order_and_cache_by_scope(self):
        """Load the selected factory only once and restore the previous application."""
        flags = argparse.Namespace(eval_runner=["regression"], eval_judge=["invoice_steps=service"],
                                   eval_exporter=["archive", "quality"])
        module = Mock()
        module.build.return_value = Judge.function("invoice_steps", lambda state: True)
        with patch("harnest._eval_components.import_module", return_value=module) as load:
            with command_selection(flags), evaluation_scope(self.project, "offline") as components:
                self.assertEqual([r.name for r in components.runners], ["regression"])
                self.assertEqual([e.name for e in selected_exporters("offline")], ["quality", "archive"])
                load.assert_not_called()
                check = Judge.configured("invoice_steps")
                with command_selection(argparse.Namespace(no_eval_export=True)), evaluation_scope(self.root):
                    with self.assertRaises(ValueError):
                        Judge.configured("invoice_steps")
                self.assertIs(check, Judge.configured("invoice_steps"))
                module.build.assert_called_once_with({"policy": "v1"})
                load.assert_called_once_with("checks.hosted")
        with self.assertRaises(ValueError):
            Judge.configured("invoice_steps")

    def test_factory_errors_are_private_and_names_are_checked(self):
        """A broken package cannot expose its settings or impersonate another judge."""
        module = Mock()
        module.build.side_effect = [RuntimeError("private"), Judge.function("wrong", lambda state: True)]
        with patch("harnest._eval_components.import_module", return_value=module), evaluation_scope(self.project):
            for _ in range(2):
                with self.assertRaisesRegex(ValueError, "invoice_steps") as error:
                    Judge.configured("invoice_steps")
                self.assertNotIn("private", str(error.exception))


_GRAPH = '''from harnest.graph import START, Edge, Event, Graph
from harnest.lib.judges import steps

async def check(value):
    """The strict policy requests a revision of the draft."""
    draft = "Open Billing and select Invoices."
    result = await steps.evaluate({"answer": draft})
    return Event(output=draft, route="send" if result.score else "revise")

def send(draft):
    return Event(message=draft)

def revise(draft):
    return Event(message=draft + " Download PDF.")

root_agent = Graph(name="root", nodes={"check": check, "send": send, "revise": revise},
    edges=(Edge(START, "check"), Edge("check", "send", route="send"), Edge("check", "revise", route="revise")))
'''

_ONLINE = '''from harnest import evals, lifecycle
from harnest.evals import Metric, SQLiteEvalStore
from harnest.lib.judges import steps

@lifecycle.storage.custom("quality")
def database():
    return SQLiteEvalStore(DB, namespace="tests")

@evals.online(name="steps", store="quality", revision="v1", metrics=(Metric.from_judge(steps),),
    project=lambda text: text if text.input_text == "invoice" else None)
def score_steps(event):
    return evals.evaluate(metrics=[steps.name])
'''


class PackTests(unittest.TestCase):
    def setUp(self):
        """Use an actual portable graph scaffold without downloading a template."""
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.project = self.root / "agent"
        scaffold = self.root / "template"
        _write_agent(scaffold)
        self.enterContext(patch("harnest.authoring.planner._run_core_init", return_value=snapshot(scaffold)))
        self.planner = ProjectPlanner([load_pack(PACK).project])
        self.log = self.root / "events.jsonl"
        self.enterContext(patch.dict(os.environ, QUALITY_LOG=str(self.log)))

    def _init(self, **options):
        """Verify that preview is inert and then apply exactly that plan."""
        plan = self.planner.plan_init(self.project, options={"quality-kit": options})
        self.assertFalse(plan.blockers)
        self.assertFalse(self.project.exists())
        apply_project_plan(plan)

    def _wire(self):
        """Use a single named declaration for routing, online and offline evaluation."""
        self._init(judge="rules", exporters=["quality"])
        (self.project / "agent.py").write_text(_GRAPH)
        (self.project / "lib/judges.py").write_text(
            'from harnest.judges import Judge\nsteps = Judge.configured("invoice_steps")\n'
        )
        (self.project / "lib/metrics.py").write_text(
            "from harnest.evals import metric\nfrom harnest.lib.judges import steps\ninvoice = metric(steps)\n"
        )
        (self.project / "lifecycle/evals_improvement.py").write_text(
            f"DB = {str(self.root / 'scores.db')!r}\n" + _ONLINE
        )
        (self.project / "tests/evals/test_config.json").write_text(json.dumps({
            "criteria": {"invoice_steps": 1.0},
            "customMetrics": {"invoice_steps": {"codeConfig": {"name": "harnest.lib.metrics.invoice"}}},
        }))

    def _cli(self, *args):
        """Exercise the Python command boundary with invocation-only flags."""
        saved = (self.project / "config.yaml").read_bytes()
        result = subprocess.run(
            [sys.executable, "-m", "harnest.cli", "test", str(self.project), "--evals", *args],
            capture_output=True, text=True, timeout=90,
        )
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual((self.project / "config.yaml").read_bytes(), saved)

    def test_runner_and_exporter_without_judges(self):
        """Delivery remains optional when running a pack's standalone suite."""
        self._init(runners=["regression"], exporters=["quality"])
        self.assertFalse((self.project / "lib/invoice_checks.py").exists())
        self._cli("--eval-runner", "regression", "--no-eval-export")
        self.assertFalse(self.log.exists())
        self._cli("--eval-exporter", "quality")
        self.assertEqual([json.loads(line)["kind"] for line in self.log.read_text().splitlines()],
                         ["metric", "summary"])

    def test_native_suite_exports_the_selected_version(self):
        """Track scoring changes without adding fields to the native report."""
        self._wire()
        self._cli("--eval-judge", "invoice_steps=strict", "--eval-exporter", "quality")
        events = [json.loads(line) for line in self.log.read_text().splitlines()]
        self.assertEqual([event["kind"] for event in events].count("summary"), 1)
        steps = [event for event in events if event.get("metric") == "invoice_steps"]
        self.assertEqual([(item["turn"], item["version"], item["score"]) for item in steps],
                         [(1, "2", 1), (2, "2", 1)])

    def test_routing_and_scoring_through_cli_and_playground(self):
        """Exercise both adapters and verify only live final replies leave the server."""
        self._wire()
        for framework in framework_names():
            with self.subTest(framework=framework):
                self._cli("--framework", framework, "--eval-judge", "invoice_steps=strict", "--no-eval-export")
                artifact = self.root / framework
                with patch.dict(os.environ, HARNEST_EVAL_SELECTION='{"judges":{"invoice_steps":"strict"}}'):
                    compile_artifact(self.project, artifact, framework=framework)
                    app = create_fastapi_app(
                        artifact, bind_host="testserver", playground_enabled=True
                    )
                with TestClient(app) as client:
                    response = client.post("/responses", json={"input": "invoice"})
                    self.assertEqual(response.json()["outputText"], "Open Billing and select Invoices. Download PDF.")
                    run = client.post("/_harnest/evals/run", json={"suiteId": "service", "trajectory": "business"})
                    self.assertEqual(run.json()["status"], "passed", run.text)
                event, = map(json.loads, self.log.read_text().splitlines())
                self.assertEqual((event["source"], event["score"], event["version"]), ("online", 1, "2"))
                self.log.unlink()

"""Exercise installed Python runner packages through the Harnest test entrypoint."""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

from jsonschema import Draft202012Validator
import yaml

from test_eval_custom_service import ROOT, _write_agent


class EvaluationRunnerTests(unittest.TestCase):
    def test_installed_judge_without_custom_runner_or_exporter(self):
        """Use only the wheel's named check and keep the native report."""
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            self._install_package(work)
            agent = work / "agent"
            _write_agent(agent)
            (agent / "lib/metrics.py").write_text(
                "from harnest.evals import metric\nfrom harnest.judges import Judge\n"
                'check = metric(Judge.configured("required_term"))\n'
            )
            (agent / "tests/evals/test_config.json").write_text(json.dumps({
                "criteria": {"required_term": 1},
                "customMetrics": {"required_term": {"codeConfig": {"name": "harnest.lib.metrics.check"}}},
            }))
            judge = {"default": "rules", "implementations": {
                "rules": {"entrypoint": "company_evals.checks:build", "options": {"required": "answer"}},
                "unused": {"entrypoint": "unavailable:build"},
            }}
            code, report = self._invoke(work, agent, {"judges": {"required_term": judge}})
            self.assertEqual((code, report["kind"], report["status"]), (0, "EvalRunResult", "passed"))
            self.assertFalse((work / "events.jsonl").exists())

    def test_external_wheel_alone_and_alongside_adk(self):
        """Compare provider-owned data, ADK's native report, verdicts, and error isolation."""
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            self._install_package(work)
            agent = work / "agent"
            _write_agent(agent)
            # Company-only runs must work without an ADK dataset or ADK metric configuration.
            (agent / "tests/evals").rename(agent / "saved-adk-suite")
            (agent / "company-case.json").write_text('{"question":"hello"}')
            company = {"name": "company", "entrypoint": "company_evals:run", "options": {"expected": "answer"}}
            code, report = self._run(work, agent, [company])
            self.assertEqual((code, report["status"]), (0, "passed"))
            (summary,) = self._events(work)
            self.assertEqual((summary["runner"], summary["kind"], summary["status"]), ("company", "summary", "passed"))
            native = work / report["runners"][0]["artifacts"][0]
            self.assertEqual(native.read_text(), "answer")

            (agent / "saved-adk-suite").rename(agent / "tests/evals")
            (agent / "tests/evals/test_config.json").write_text('{"criteria":{"response_match_score":0.5}}')
            company["options"].update(expected="different answer", outcomes=True)
            code, report = self._run(work, agent, [company, {"name": "adk"}])
            self.assertEqual((code, report["status"]), (1, "failed"))
            self.assertEqual([r["status"] for r in report["runners"]], ["failed", "passed"])
            adk_report = json.loads((work / report["runners"][1]["artifacts"][0]).read_text())
            self.assertEqual(adk_report["kind"], "EvalRunResult")
            self._check_mixed_exports(work, summary, adk_report)

            missing = {"name": "unavailable", "entrypoint": "package_does_not_exist:run"}
            code, report = self._run(work, agent, [missing, company])
            self.assertEqual((code, report["status"]), (2, "error"))
            self.assertEqual([r["status"] for r in report["runners"]], ["error", "failed"])
            self.assertEqual(self._events(work)[0]["status"], "error")
            self.assertEqual(native.read_text(), "answer", "later runs must retain earlier artifacts")

    def _events(self, work):
        """Output is available after CLI shutdown and contains no evidence fields."""
        raw = (work / "events.jsonl").read_text()
        self.assertNotIn("answer", raw)
        self.assertNotIn("hello", raw)
        self.assertNotIn("verdict.txt", raw)
        return [json.loads(line) for line in raw.splitlines()]

    def _check_mixed_exports(self, work, prior, report):
        """Publish explicit custom outcomes and turn metrics exactly once per run."""
        events = self._events(work)
        self.assertEqual(len({item["run_id"] for item in events}), 1)
        self.assertNotEqual(events[0]["run_id"], prior["run_id"])
        self.assertEqual([item["runner"] for item in events if item["kind"] == "summary"], ["company", "adk"])
        native = report["evalSetResults"][0]["evalCaseResults"][0]["evalMetricResultPerInvocation"]
        expected = [(index, row["metricName"], row.get("score")) for index, turn in enumerate(native, 1)
                    for row in turn["evalMetricResults"]]
        actual = [(item.get("turn"), item["metric"], item.get("score"))
                  for item in events if item["kind"] == "metric"]
        self.assertEqual(actual, [(None, "exact", 0.0), *expected])

    def _install_package(self, work):
        """Install the fixture as a wheel into an isolated import target without network I/O."""
        subprocess.run([sys.executable, "-m", "build", "--no-isolation", "--wheel",
                        "--outdir", str(work), str(ROOT / "tests/fixtures/eval-runner")], check=True, capture_output=True)
        subprocess.run([sys.executable, "-m", "pip", "install", "--no-index", "--no-deps",
                        "--target", str(work / "installed"), str(next(work.glob("*.whl")))], check=True, capture_output=True)

    def _run(self, work, agent, runners):
        """Validate the mixed runner contract alongside explicit result delivery."""
        destination = work / "events.jsonl"
        destination.unlink(missing_ok=True)
        evaluation = {"runners": runners, "exporters": [
            {"name": "archive", "entrypoint": "company_evals.delivery:Recorder",
             "sources": ["offline"], "options": {"file": str(destination)}},
        ]}
        code, report = self._invoke(work, agent, evaluation)
        schema = json.loads((ROOT / "schemas/eval-runner-summary.schema.json").read_text())
        Draft202012Validator(schema).validate(report)
        return code, report

    def _invoke(self, work, agent, evaluation):
        """Exercise compilation and invocation in a fresh consumer interpreter."""
        (agent / "config.yaml").write_text(yaml.safe_dump({"spec": {"evaluation": evaluation}}))
        output = work / "summary.json"
        output.unlink(missing_ok=True)
        env = dict(os.environ, PYTHONPATH=os.pathsep.join(map(str, (ROOT / "src", work / "installed"))))
        result = subprocess.run([sys.executable, "-m", "harnest.cli", "test", str(agent),
                                 "--framework", "langgraph", "--evals", "--eval-output", str(output)],
                                env=env, capture_output=True, text=True, timeout=90)
        self.assertTrue(output.exists(), result.stderr)
        return result.returncode, json.loads(output.read_text())

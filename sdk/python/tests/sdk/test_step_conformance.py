"""Runs the shared lifecycle step cases against the Python library."""

from __future__ import annotations

import asyncio
import json
from pathlib import Path
import unittest

from harnest.sdk import (
    HostError,
    Model,
    build_app_description,
    capture_workflow,
    choice,
    decide,
    predicate,
    register_compaction,
    register_decision_model,
    register_evals_improvement,
    register_memory,
    register_skills_improvement,
    register_small_model,
    reset_app_registry,
    same_tool_sequence,
    sample_runs,
    save_proposal,
    score,
)
from harnest.sdk.app import get_app_registry
from harnest.sdk.protocol import Dispatcher

FIXTURE = json.loads(
    (Path(__file__).resolve().parents[3] / "protocol" / "conformance" / "step_cases.json").read_text("utf-8")
)


def matches(got, want) -> bool:
    """Apply the matching rules of sdk/protocol/conformance/README.md."""
    if isinstance(want, dict):
        if "$contains" in want:
            return isinstance(got, str) and want["$contains"] in got
        return isinstance(got, dict) and all(key in got and matches(got[key], value) for key, value in want.items())
    if isinstance(want, list):
        return isinstance(got, list) and len(got) == len(want) and all(map(matches, got, want))
    return got == want


def register_fixture() -> None:
    """Register the project that the shared cases describe."""

    async def extract(ctx, data):
        """Keep a detail when the decision model says so."""
        answers = await decide(
            ctx,
            {"detail": "refund A1"},
            predicate("keep", "Keep it?"),
            choice("type", "What is it?", "lasting", "quoted"),
            score("weight", "How much does it matter?", 0, 10),
        )
        if not answers["keep"]["predicate"]:
            return {"fields": {}}
        details = ["refund A1", answers["type"]["choice"], answers["weight"]["score"]]
        return {"fields": {"decisions": details}, "summary": f"{len(data['messages'])} messages"}

    async def save(ctx, snapshot):
        """Refuse a snapshot that belongs to nobody."""
        if not snapshot["user_id"]:
            raise ValueError("a snapshot needs its user")

    async def select(ctx, run):
        """Wrap Harnest's sampling."""
        return await sample_runs(0.5)(ctx, run)

    async def capture(ctx, run):
        """Learn only from runs that a tool marked as successful."""
        return await capture_workflow(ctx, run) if run.get("outcome") == "succeeded" else None

    async def group(ctx, data):
        """Wrap one of the two builtins."""
        return await same_tool_sequence(3)(ctx, data)

    def judge(run):
        """Explain the score of a test case."""
        same = run["source"] == "test" and run["answer"] == run["expected"]
        reasons = {"resolved": "matches the expected answer"} if same else {}
        return {"scores": {"resolved": len(run["checks"])}, "reasons": reasons}

    async def on_proposal(ctx, proposal):
        """Wrap Harnest's store."""
        await save_proposal(ctx, proposal)

    register_small_model(Model("small", model_env="SMALL_MODEL"))
    register_decision_model(Model("decision", model_env="DECISION_MODEL"))
    register_memory(
        capture={"decisions": "Choices"},
        idle_minutes=5,
        when=lambda progress: progress["turns"] >= 2 and not progress["idle"],
        extract=extract,
        save=save,
        load=lambda query: {"user": query["user_id"]},
    )
    register_compaction(summarize=lambda ctx, history: {"summary": f"{history['previous_summary']} 2 more."})
    register_evals_improvement(
        checks={"resolved": "Solved?"}, pass_score=0.7, daily_limit=100, version="3", select=select, judge=judge
    )
    register_skills_improvement(
        capture=capture,
        decide=group,
        draft=lambda skill: {
            "name": f"{skill['group']['steps'][1][0]}-order",
            "description": "Refund an order.",
            "instructions": "1. Use find.\n2. Use refund.",
        },
        on_proposal=on_proposal,
    )


class ScriptedHost:
    """Answers host calls from a case."""

    def __init__(self, steps) -> None:
        self.steps = list(steps)

    async def invoke_host(self, _request_id, op, args):
        """Check one call and return the scripted reply."""
        step = self.steps.pop(0)
        if not matches({"op": op, "args": args}, step["call"]):
            raise AssertionError(f"unexpected host call {op} {args}")
        if "error" in step["reply"]:
            raise HostError(step["reply"]["error"]["message"], kind=step["reply"]["error"]["kind"], op=op)
        return step["reply"]["ok"]


class StepConformanceTests(unittest.TestCase):
    """Check that Python projects compile and run like Go and TypeScript ones."""

    def setUp(self) -> None:
        """Register the shared project."""
        reset_app_registry()
        register_fixture()

    def tearDown(self) -> None:
        """Leave no declarations behind."""
        reset_app_registry()

    def test_compiled_features(self) -> None:
        """The IR must not depend on the language."""
        runtime = build_app_description()["runtime"]
        self.assertEqual(runtime["features"], FIXTURE["features"])
        self.assertEqual(runtime["modelRoles"], FIXTURE["modelRoles"])

    def test_cases(self) -> None:
        """Run every shared case."""
        dispatcher = Dispatcher(get_app_registry().units)
        for case in FIXTURE["cases"]:
            with self.subTest(case["name"]):
                host = ScriptedHost(case.get("host", ()))
                response = asyncio.run(dispatcher.handle_line(json.dumps(case["request"]), host))
                self.assertTrue(matches(response, case["expect"]), response)
                self.assertEqual(host.steps, [])


if __name__ == "__main__":
    unittest.main()

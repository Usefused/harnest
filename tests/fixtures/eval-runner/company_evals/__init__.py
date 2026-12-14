"""An evaluation package that owns a dataset, its scoring rules, and its report."""
import json

from harnest.evaluation import EvalMetricOutcome, EvalRunnerContext, EvalRunnerResult


async def run(context: EvalRunnerContext) -> EvalRunnerResult:
    """Call the actual agent and keep provider-specific evidence in a native report."""
    case = json.loads((context.project_dir / "company-case.json").read_text())
    response = context.client.post("/responses", json={"input": case["question"]})
    response.raise_for_status()
    actual = response.json()["outputText"]
    (context.report_dir / "verdict.txt").write_text(actual)
    matched = actual == context.options["expected"]
    if context.options.get("outcomes"):
        return EvalRunnerResult(
            "passed" if matched else "failed", artifacts=("verdict.txt",),
            outcomes=(EvalMetricOutcome(metric="exact", status="scored", score=100.0 if matched else 0.0),),
        )
    return EvalRunnerResult(
        "passed" if matched else "failed",
        artifacts=("verdict.txt",),
    )

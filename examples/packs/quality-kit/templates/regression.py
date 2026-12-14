"""Verify the agent endpoint without calling a model or importing any judges."""

from harnest.evaluation import EvalMetricOutcome, EvalRunnerContext, EvalRunnerResult


def run(context: EvalRunnerContext) -> EvalRunnerResult:
    """Report availability as a verdict and a portable numeric outcome."""
    ready = context.client.get("/agent").is_success
    status = "passed" if ready else "failed"
    outcome = EvalMetricOutcome(metric="availability", status=status, score=float(ready))
    return EvalRunnerResult(status, outcomes=(outcome,))

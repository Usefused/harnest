"""Invalid consumer calls that must fail static checking instead of becoming Any."""

from harnest import context, evals, judges
from harnest.testing import assert_framework_adapter


class CompanyService:
    """A company resource with no dynamically resolved members."""


async def invalid_tool() -> None:
    """Deliberately misuse each public chain to exercise the checker diagnostics."""
    await context.agent.create_session(state=123)
    await context.session.misspelled_method()
    context.resource("company", CompanyService).misspelled_method()


def invalid_components() -> None:
    """Reject incorrectly typed component names and metric handles."""
    judges.Judge.configured(42)
    evals.Metric.from_judge("misspelled")
    evals.online(store="quality")(CompanyService)


def invalid_adapter_check() -> None:
    """Reject an adapter reference that is neither a class nor a path."""
    assert_framework_adapter(42)

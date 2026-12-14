"""Provide a standalone company check without runner or exporter dependencies."""

from harnest.judges import Judge


def build(options):
    """Translate company settings into one reusable local rule."""
    expected = options["required"]

    @Judge.function("required_term", version="3", metered=False)
    def required_term(state):
        """Check the delivered answer independently of the golden response."""
        return expected in state["answer"]

    return required_term

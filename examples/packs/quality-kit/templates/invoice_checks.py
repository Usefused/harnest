"""Check a reply for the steps needed to download an invoice."""

from harnest.judges import Judge


def build(options):
    """Keep behavior and version together when the selected policy changes."""
    strict = options.get("strict", False)
    terms = ("billing", "invoices", "download pdf") if strict else ("billing", "invoices")

    @Judge.function("invoice_steps", version="2" if strict else "1", metered=False)
    def check(state):
        """Only inspect the supplied answer."""
        answer = state["answer"].casefold()
        return all(term in answer for term in terms)

    return check

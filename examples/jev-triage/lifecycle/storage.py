"""Bind the example's in-memory session storage to the managed runtime."""

from harnest import lifecycle
from harnest.lib.storage import store


@lifecycle.storage.sessions
def session_store():
    """Use process-local sessions for this development example."""
    return store

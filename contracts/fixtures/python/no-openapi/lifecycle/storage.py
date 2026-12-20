"""Provide in-memory session storage for the no-openapi Python fixture."""

from harnest import lifecycle
from harnest.store import MemoryStore


@lifecycle.storage.sessions
def state_store():
    """Keep conversation history in memory for the lifetime of the test server."""
    return MemoryStore()

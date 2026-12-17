"""Provide in-memory session storage for the managed agent."""

from harnest import lifecycle
from harnest.store import MemoryStore


@lifecycle.storage.sessions
def state_store():
    """Keep conversation history until the server stops."""
    return MemoryStore()

"""Development storage for the Chrome sandbox example."""

from harnest import lifecycle
from harnest.store import MemoryStore


@lifecycle.storage.sessions
def state_store() -> MemoryStore:
    """Keep process-local session storage for the sandbox example."""
    return MemoryStore()

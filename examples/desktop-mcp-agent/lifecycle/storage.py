"""Keep example conversations inside the agent process."""

from harnest import lifecycle
from harnest.store import MemoryStore


@lifecycle.storage.sessions
def state_store() -> MemoryStore:
    """Keep process-local session storage for the desktop MCP example."""
    return MemoryStore()

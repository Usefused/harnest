"""Share one in-process provider for the local example."""

from harnest import lifecycle
from harnest.store import MemoryStore


@lifecycle.storage.sessions
def state_store() -> MemoryStore:
    """Keep process-local session history for the polyglot example."""

    return MemoryStore()

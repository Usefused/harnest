from harnest import lifecycle
from harnest.store import MemoryStore


@lifecycle.storage.sessions
def state_store() -> MemoryStore:
    """Keep process-local session history for evaluation runs."""

    return MemoryStore()

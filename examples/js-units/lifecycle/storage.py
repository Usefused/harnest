"""Share one in-process provider for the local example."""

from harnest import lifecycle
from harnest.store import MemoryStore


@lifecycle.storage.sessions
@lifecycle.storage.durability
def state_store() -> MemoryStore:
    """Share one process-local store across sessions and checkpoints."""

    return MemoryStore()

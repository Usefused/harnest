"""Development storage for the refund example."""

from harnest import lifecycle
from harnest.store import MemoryStore


@lifecycle.storage.sessions
def state_store() -> MemoryStore:
    """Keep local refund sessions in process memory."""
    return MemoryStore()

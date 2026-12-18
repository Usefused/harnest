from harnest import lifecycle
from harnest.store import MemoryStore


@lifecycle.storage.sessions
def state_store():
    """Keep local development sessions in process memory."""
    return MemoryStore()

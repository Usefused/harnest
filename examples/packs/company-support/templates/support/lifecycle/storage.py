"""Keep local development sessions in process memory."""
from harnest import lifecycle
from harnest.store import MemoryStore


@lifecycle.storage.sessions
def session_store():
    """Keep sessions available between local preview turns."""
    return MemoryStore()

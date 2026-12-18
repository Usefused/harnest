"""Keep each isolated proposal session in process-local memory."""

from harnest import lifecycle
from harnest.store import MemoryStore


@lifecycle.storage.sessions
def state_store():
    """Keep transient sessions in memory so Studio can delete each completed proposal session."""
    return MemoryStore()

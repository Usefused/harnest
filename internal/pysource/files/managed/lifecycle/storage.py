from harnest import lifecycle
from harnest.store import MemoryStore


@lifecycle.storage.sessions
def state_store():
    """Store sessions locally. Configure durability separately in config.yaml."""
    return MemoryStore()

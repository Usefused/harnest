from harnest import lifecycle
from harnest.lib.storage import store


@lifecycle.storage.sessions
def state_store():
    """Keep session history separate from optional durable execution."""
    return store

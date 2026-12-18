from harnest.lib.storage import store
from harnest import lifecycle


@lifecycle.storage.sessions
def session_store():
    """Provide the helpdesk example's in-memory session store."""
    return store

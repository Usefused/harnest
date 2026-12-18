"""Bind in-memory session storage for the runtime metadata demo."""

from harnest.lib.storage import store
from harnest import lifecycle


@lifecycle.storage.sessions
def session_store():
    """Provide the demo's in-memory session store."""

    return store

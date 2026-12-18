"""Provide in-memory session storage for the CopilotKit demo."""
from harnest import lifecycle
from harnest.lib.storage import store


@lifecycle.storage.sessions
def storage():
    """Own and close the demo's in-memory session store."""
    return store

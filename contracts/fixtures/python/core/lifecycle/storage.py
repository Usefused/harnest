"""Configure in-memory session, durability, asset, and feedback stores for contract tests."""

from harnest import lifecycle
from harnest.assets import MemoryAssetStore
from harnest.feedback import Feedback
from harnest.store import MemoryStore


_shared_store = MemoryStore()


@lifecycle.storage.sessions
def state_store():
    """Keep conversation history in memory for the lifetime of the test server."""
    return _shared_store


@lifecycle.storage.durability
def durability_store():
    """Enable durable runs, event replay, and deferred tasks in memory."""
    return _shared_store


@lifecycle.storage.assets("default")
def asset_store():
    """Store uploaded session assets in memory for the lifetime of the test server."""
    return MemoryAssetStore()


@lifecycle.feedback.configure
def feedback_policy():
    """Enable response feedback with comments for wire contract verification."""
    return Feedback(allow_comments=True)

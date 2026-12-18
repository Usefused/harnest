"""What `harnest init` writes, plus the SQLite example from the storage page."""

import os

from harnest import lifecycle
from harnest.durability import SQLiteDurabilityStore
from harnest.store import MemoryStore


@lifecycle.storage.sessions
def state_store():
    return MemoryStore()


@lifecycle.storage.durability
def durability():
    return SQLiteDurabilityStore(os.environ["DATABASE_URL"])

"""One server: one file for conversations and unfinished work."""

import os

from harnest import lifecycle
from harnest.store import SQLiteStore


@lifecycle.storage.sessions
@lifecycle.storage.durability
def storage():
    return SQLiteStore(os.environ["DATABASE_URL"])

"""Several servers: one database for conversations and unfinished work."""

import os

from harnest import lifecycle
from harnest.store import PostgresStore


@lifecycle.storage.sessions
@lifecycle.storage.durability
def storage():
    return PostgresStore(os.environ["DATABASE_URL"])

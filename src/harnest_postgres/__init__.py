"""Bundled PostgreSQL storage for Harnest, sharing one managed connection pool."""

from harnest.task_store_postgres import PostgresTaskStore
from harnest.memory_postgres import PostgresMemoryStore


class PostgresStore(PostgresTaskStore):
    """Share one managed pool for sessions, durability and work."""


__all__ = ["PostgresStore", "PostgresTaskStore", "PostgresMemoryStore"]

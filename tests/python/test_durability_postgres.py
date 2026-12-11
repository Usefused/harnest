"""PostgreSQL durability store against a live database, one schema per test."""

from __future__ import annotations

import os
import unittest
import uuid
from typing import Any

from harnest.durability import PostgresDurabilityStore
from harnest.testing import DurabilityStoreConformanceMixin


_DSN = os.environ.get("HARNEST_TEST_POSTGRES_DSN")


@unittest.skipUnless(_DSN, "set HARNEST_TEST_POSTGRES_DSN for live PostgreSQL")
class PostgresDurabilityConformanceTests(DurabilityStoreConformanceMixin, unittest.IsolatedAsyncioTestCase):
    """Every shipped check passes in a fresh schema."""

    async def make_store(self) -> PostgresDurabilityStore:
        import asyncpg

        schema = "harnest_test_" + uuid.uuid4().hex
        connection = await asyncpg.connect(_DSN)
        await connection.execute(f'CREATE SCHEMA "{schema}"')
        await connection.close()

        async def drop() -> None:
            cleanup = await asyncpg.connect(_DSN)
            await cleanup.execute(f'DROP SCHEMA "{schema}" CASCADE')
            await cleanup.close()

        self.addAsyncCleanup(drop)
        return PostgresDurabilityStore(
            _DSN or "", pool_options={"server_settings": {"search_path": schema}, "min_size": 1, "max_size": 4}
        )


@unittest.skipUnless(_DSN, "set HARNEST_TEST_POSTGRES_DSN for live PostgreSQL")
class BuiltInPostgresStoreDurabilityConformanceTests(PostgresDurabilityConformanceTests):
    """PostgresStore serves durable records on its own pool."""

    async def make_store(self) -> Any:
        from harnest.store import PostgresStore

        inner = await super().make_store()
        return PostgresStore(_DSN or "", pool_options=inner._pool_options)


@unittest.skipUnless(_DSN, "set HARNEST_TEST_POSTGRES_DSN for live PostgreSQL")
class PostgresDurabilitySchemaTests(unittest.IsolatedAsyncioTestCase):
    """Restricted mode verifies instead of creating the table."""

    async def test_setup_schema_false_requires_existing_table(self) -> None:
        import asyncpg

        schema = "harnest_test_" + uuid.uuid4().hex
        connection = await asyncpg.connect(_DSN)
        await connection.execute(f'CREATE SCHEMA "{schema}"')
        self.addAsyncCleanup(connection.close)
        self.addAsyncCleanup(connection.execute, f'DROP SCHEMA "{schema}" CASCADE')
        store = PostgresDurabilityStore(
            _DSN or "", setup_schema=False,
            pool_options={"server_settings": {"search_path": schema}, "min_size": 1, "max_size": 1},
        )
        with self.assertRaises(Exception):
            await store.start()
        await store.close()


if __name__ == "__main__":
    unittest.main()

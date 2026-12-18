"""Exercise built-in session, lease and durable record contracts."""

from __future__ import annotations

import asyncio
from contextlib import AbstractAsyncContextManager
from dataclasses import replace
from datetime import datetime, timezone
import json
import unittest
from unittest.mock import patch

from harnest.checkpoint import (
    A2ATaskCursorError,
    A2ATaskPersistence,
    A2ATaskRecord,
    CheckpointConflictError,
    CheckpointRecord,
    CheckpointStore,
    MemoryStore,
    RunScope,
)
from harnest.continuation import (
    ContinuationFailure,
    ContinuationRecord,
    ContinuationStore,
    PrincipalGrantSnapshot,
)
from harnest.session import SessionStore
from harnest.store import PostgresStore, RedisStore
from fakeredis.aioredis import FakeRedis


class _Transaction(AbstractAsyncContextManager):
    async def __aenter__(self):
        return self

    async def __aexit__(self, *_args):
        return None


class _Acquire(AbstractAsyncContextManager):
    def __init__(self, connection):
        self.connection = connection

    async def __aenter__(self):
        return self.connection

    async def __aexit__(self, *_args):
        return None


class _Pool:
    def __init__(self, connection):
        self.connection = connection
        self.closed = False

    def acquire(self):
        return _Acquire(self.connection)

    async def close(self):
        self.closed = True


class _PostgresConnection:
    def __init__(self) -> None:
        """Initialize mock query recorders and default v7 schema version."""
        self.executed = []
        self.fetched = []
        self.rows = []
        self.schema_version = 7
        self.try_lock_result = True

    def transaction(self):
        return _Transaction()

    async def add_listener(self, channel, callback):
        """Track the notification binding until the lease releases its connection."""
        self.listener = (channel, callback)

    async def remove_listener(self, channel, callback):
        """Require the exact listener to be removed before pool reuse."""
        assert self.listener == (channel, callback)
        self.listener = None

    async def execute(self, query: str, *arguments: object) -> str:
        """Record SQL execution and simulate additive schema migration to version 7."""
        self.executed.append((query, arguments))
        # Simulate the migration upsert advancing schema_version to 7.
        if "VALUES ('store', 7)" in query:
            self.schema_version = 7
        return "INSERT 0 1"

    async def fetchval(self, query: str, *arguments: object) -> object:
        """Simulate count(*), pg_try_advisory_lock, and schema_version scalar queries."""
        self.fetched.append((query, arguments))
        # Return row count for A2A count queries.
        if "count(*)" in query:
            return len(self.rows)
        # Return configurable try-lock result for non-blocking reaper tests.
        if "pg_try_advisory_lock" in query:
            return self.try_lock_result
        return self.schema_version

    async def fetch(self, query, *arguments):
        self.fetched.append((query, arguments))
        return list(self.rows)

    async def fetchrow(self, query, *arguments):
        self.fetched.append((query, arguments))
        return self.rows.pop(0) if self.rows else None


class _OverlappingPostgresConnection(_PostgresConnection):
    """Hold the first lease write so a concurrent command would be observable."""

    def __init__(self):
        super().__init__()
        self.row = _session_row()
        self.first_write_started = asyncio.Event()
        self.release_first_write = asyncio.Event()
        self.second_write_started = asyncio.Event()
        self.active_writes = 0
        self.max_active_writes = 0
        self.write_count = 0

    async def fetchrow(self, query, *arguments):
        self.fetched.append((query, arguments))
        if "UPDATE harnest_sessions SET" not in query:
            return dict(self.row)
        self.write_count += 1
        current_write = self.write_count
        self.active_writes += 1
        self.max_active_writes = max(self.max_active_writes, self.active_writes)
        try:
            if current_write == 1:
                self.first_write_started.set()
                await self.release_first_write.wait()
            else:
                self.second_write_started.set()
            column = "application_data" if "application_data=" in query else "state"
            self.row[column] = arguments[2]
            return dict(self.row)
        finally:
            self.active_writes -= 1


class _RedisClient:
    def __init__(self):
        self.values = {}
        self.evals = []
        self.session_ids = []
        self.multi_values = []
        self.mget_calls = 0
        self.zrangebylex_calls = []
        self.zsets = {}

    async def set(self, key, value, **options):
        if options.get("nx") and key in self.values:
            return False
        self.values[key] = value
        return True

    async def get(self, key):
        return self.values.get(key)

    async def zrange(self, _key, _start, _end):
        return list(self.session_ids)

    async def zrangebylex(self, key, minimum, maximum, **options):
        self.zrangebylex_calls.append((key, minimum, maximum, options))
        values = list(self.session_ids)
        if minimum.startswith("("):
            boundary = minimum[1:].encode("utf-8")
            values = [item for item in values if item > boundary]
        limit = options.get("num")
        return values if limit is None else values[:limit]

    async def mget(self, keys):
        self.mget_calls += 1
        self.last_mget_keys = list(keys)
        if self.multi_values:
            return list(self.multi_values)
        return [self.values.get(key) for key in keys]

    async def zcount(self, key, minimum, maximum):
        del maximum
        floor = float("-inf") if minimum == "-inf" else float(minimum)
        return sum(score >= floor for score in self.zsets.get(key, {}).values())

    async def zrevrank(self, key, member):
        members = self._ordered_members(key)
        target = member.encode() if isinstance(members[0] if members else None, bytes) else member
        return members.index(target) if target in members else None

    async def zscore(self, key, member):
        values = self.zsets.get(key, {})
        return values.get(member, values.get(str(member)))

    async def zrevrangebyscore(
        self, key, maximum, minimum, *, start, num
    ):
        del maximum
        floor = float("-inf") if minimum == "-inf" else float(minimum)
        values = self.zsets.get(key, {})
        selected = [
            member
            for member in self._ordered_members(key)
            if values[member] >= floor
        ]
        return selected[start : start + num]

    def _ordered_members(self, key):
        return [
            member
            for member, _score in sorted(
                self.zsets.get(key, {}).items(),
                key=lambda item: (item[1], item[0]),
                reverse=True,
            )
        ]

    async def eval(self, script, key_count, *values):
        self.evals.append((script, key_count, values))
        keys, arguments = values[:key_count], values[key_count:]
        if "for index=3,8" in script:
            current = self.values.get(keys[0])
            expected = arguments[0] or None
            if current != expected:
                return b"conflict"
            self.values[keys[0]] = arguments[1]
            for key in keys[2:]:
                self.zsets.setdefault(key, {}).pop(arguments[2], None)
            for key in keys[1:5]:
                self.zsets.setdefault(key, {})[arguments[2]] = float(arguments[3])
            return b"ok"
        if "return 'deleted'" in script:
            if self.values.get(keys[0]) != arguments[0]:
                return b"conflict"
            self.values.pop(keys[0], None)
            for key in keys[1:]:
                self.zsets.setdefault(key, {}).pop(arguments[1], None)
            return b"deleted"
        if "current_revision" in script:
            raw = values[key_count + 1]
            return [b"ok", raw]
        return 1


def _session_row(session_id="s-1"):
    now = datetime.now(timezone.utc)
    return {
        "session_id": session_id,
        "delete_channel": "harnest_delete_test",
        "user_id": "u-1",
        "state": json.dumps({"count": 1}),
        "application_data": json.dumps({}),
        "created_at": now,
        "updated_at": now,
    }


def _checkpoint():
    return CheckpointRecord(
        run_id="run-1",
        checkpoint_id="cp-1",
        namespace="graph",
        framework="langgraph",
        type_name="json",
        payload=b"payload",
        metadata_type="json",
        metadata=b"metadata",
        versions_type="json",
        versions=b"versions",
    )


def _continuation(continuation_id="continuation-1"):
    return ContinuationRecord(
        continuation_id=continuation_id,
        application_id="support",
        user_id="u-1",
        session_id="s-1",
        run_id="run-1",
        provider="hatchet",
        capability="workflow.run",
        schema_id="result/v1",
        principal_grants=PrincipalGrantSnapshot(("reports.read",)),
    )


def _a2a_task(task_id="task-1", *, status=2, timestamp=None):
    return A2ATaskRecord(
        application_id="support",
        user_id="u-1",
        task_id=task_id,
        context_id="context-1",
        status=status,
        status_timestamp=timestamp,
        payload=f"protobuf:{task_id}".encode(),
    )


def _a2a_row(task_id="task-1", *, status=2, timestamp=None):
    now = datetime.now(timezone.utc)
    return {
        "application_id": "support",
        "user_id": "u-1",
        "task_id": task_id,
        "context_id": "context-1",
        "status": status,
        "status_timestamp": timestamp,
        "payload": f"protobuf:{task_id}".encode(),
        "created_at": now,
        "updated_at": now,
    }


def _scope():
    return RunScope("support", "u-1", "s-1", "run-1")


class BuiltInStoreContractTests(unittest.IsolatedAsyncioTestCase):
    async def test_delete_cancels_only_the_target_lease_and_removes_its_history(self):
        """Check private history and local cancellation with two owners sharing an ID."""
        from harnest._journal import prefix
        from harnest.runtime_run_ownership import run_key_for

        store = MemoryStore()
        await store.start()
        self.addAsyncCleanup(store.close)
        for user in ("u-1", "other"):
            await store.create(session_id="s-1", user_id=user, state={})
            await store.put_a2a_task(replace(_a2a_task(), user_id=user, context_id="s-1"))
            for run in ("past", "active"):
                scope = RunScope("support", user, "s-1", run)
                await store.begin_run(application_id="support", user_id=user, session_id="s-1",
                                      run_id=run, framework="adk")
                await store.transition(scope=scope, expected_status="running", status="completed")
                await store.put_record("tool", prefix("support", user, "s-1", run) + "0", {})
                await store.put_record("event", run_key_for("support", user, "s-1", run) + "/0", {})
        entered = asyncio.Event()

        async def parked():
            """Hold a session as an unanswered client call would."""
            async with store.acquire(user_id="u-1", session_id="s-1"):
                entered.set()
                await asyncio.Future()

        task = asyncio.create_task(parked())
        await entered.wait()
        try:
            self.assertTrue(await asyncio.wait_for(store.delete(user_id="u-1", session_id="s-1"), 1))
            self.assertTrue(task.cancelled())
        finally:
            task.cancel()
            await asyncio.gather(task, return_exceptions=True)
        for user in ("u-1", "other"):
            deleted = user == "u-1"
            self.assertEqual(await store.get(user_id=user, session_id="s-1") is None, deleted)
            task_row = await store.get_a2a_task(application_id=_a2a_task().application_id,
                                                user_id=user, task_id="task-1")
            self.assertEqual(task_row is None, deleted)
            for run in ("past", "active"):
                saved = await store.get_run(scope=RunScope("support", user, "s-1", run))
                self.assertEqual(saved is None, deleted)
                tool = await store.get_record("tool", prefix("support", user, "s-1", run) + "0")
                event = await store.get_record("event", run_key_for("support", user, "s-1", run) + "/0")
                self.assertEqual(tool is None, deleted)
                self.assertEqual(event is None, deleted)

    async def test_memory_store_implements_both_storage_contracts(self):
        store = MemoryStore()
        self.assertIsInstance(store, SessionStore)
        self.assertIsInstance(store, CheckpointStore)
        self.assertIsInstance(store, ContinuationStore)
        self.assertIsInstance(store, A2ATaskPersistence)
        await store.start()
        session = await store.create(session_id="s-1", user_id="u-1", state={})
        self.assertEqual(session.id, "s-1")
        await store.create(session_id="s-2", user_id="u-1", state={})
        await store.create(session_id="s-3", user_id="u-1", state={})
        page = await store.list(user_id="u-1", after="s-1", limit=1)
        self.assertEqual([item.id for item in page], ["s-2"])
        run = await store.begin_run(
            application_id="app",
            user_id="u-1",
            session_id="s-1",
            run_id="run-1",
            framework="langgraph",
        )
        self.assertEqual(run.status, "running")
        await store.close()

    async def test_memory_a2a_tasks_are_owner_scoped_and_stably_paginated(self):
        store = MemoryStore()
        newer = "2026-09-01T12:00:01+00:00"
        older = "2026-09-01T12:00:00+00:00"
        await store.put_a2a_task(_a2a_task("b", timestamp=older))
        await store.put_a2a_task(_a2a_task("a", timestamp=newer))
        await store.put_a2a_task(_a2a_task("c", timestamp=newer))
        await store.put_a2a_task(
            A2ATaskRecord(
                "support",
                "other-user",
                "foreign",
                "context-1",
                2,
                b"foreign",
                newer,
            )
        )

        first = await store.list_a2a_tasks(
            application_id="support", user_id="u-1", limit=2
        )
        second = await store.list_a2a_tasks(
            application_id="support",
            user_id="u-1",
            cursor_task_id="a",
            limit=2,
        )

        self.assertEqual([item.task_id for item in first.records], ["c", "a"])
        self.assertEqual([item.task_id for item in second.records], ["a", "b"])
        self.assertEqual(first.total_size, 3)
        self.assertIsNone(
            await store.get_a2a_task(
                application_id="support", user_id="u-1", task_id="foreign"
            )
        )
        with self.assertRaises(A2ATaskCursorError):
            await store.list_a2a_tasks(
                application_id="support",
                user_id="u-1",
                cursor_task_id="foreign",
            )

    async def test_memory_continuation_cancel_is_atomic_with_waiting_run(self):
        store = MemoryStore()
        await store.begin_run(
            application_id="support",
            user_id="u-1",
            session_id="s-1",
            run_id="run-1",
            framework="langgraph",
        )
        continuation = _continuation()
        await store.suspend_continuation(
            record=continuation, external_id="job-1"
        )

        provider = await store.get_provider_continuation(
            scope=_scope(), provider="hatchet", continuation_id="continuation-1"
        )
        with self.assertRaises(TypeError):
            await store.cancel_continuation(
                scope=_scope(),
                provider="hatchet",
                continuation_id="continuation-1",
                expected_revision=0,
                failure="task_cancelled",
            )
        cancelled = await store.cancel_continuation(
            scope=_scope(),
            provider="hatchet",
            continuation_id="continuation-1",
            expected_revision=0,
            failure=ContinuationFailure("task_cancelled"),
        )

        self.assertEqual(provider.external_id, "job-1")
        self.assertEqual(cancelled.status, "failed")
        self.assertEqual(cancelled.failure.code, "task_cancelled")
        self.assertEqual((await store.get_run(scope=_scope())).status, "cancelled")

    async def test_session_only_start_skips_durability_schema(self):
        """Combined providers must not require permission to set up unused records."""
        from harnest.runtime_session import StorageRuntimeDriver
        from harnest.storage_registry import StorageRegistry

        connection, client = _PostgresConnection(), _RedisClient()
        for store in (PostgresStore("postgres://example", _pool=_Pool(connection)),
                      RedisStore("redis://example", _client=client)):
            driver = StorageRuntimeDriver(object(), storage_registry=StorageRegistry(sessions=store))
            await driver.start_owned_resources()
            self.addAsyncCleanup(store.close)
        self.assertFalse(any("harnest_durable_records" in sql for sql, _ in connection.executed))
        self.assertEqual(len(client.values), 1)

    async def test_production_stores_implement_both_contracts(self):
        postgres = PostgresStore("postgres://example", _pool=_Pool(_PostgresConnection()))
        redis = RedisStore("redis://example", _client=_RedisClient())
        for store in (postgres, redis):
            self.assertIsInstance(store, SessionStore)
            self.assertIsInstance(store, CheckpointStore)
            self.assertIsInstance(store, ContinuationStore)
            self.assertIsInstance(store, A2ATaskPersistence)

    async def test_memory_store_ttl_sliding_refresh_active_lease_and_reap_history(
        self,
    ) -> None:
        """Verify idle TTL sliding refresh, active-lease protection, and linked history purge."""
        now = [1000.0]
        store = MemoryStore(clock=lambda: now[0])
        await store.start()
        self.addAsyncCleanup(store.close)

        with self.assertRaises(ValueError):
            await store.create(session_id="bad", user_id="u-1", state={}, ttl_seconds=0)
        with self.assertRaises(ValueError):
            await store.create(
                session_id="bad", user_id="u-1", state={}, ttl_seconds=float("inf")
            )

        created = await store.create(
            session_id="s-1", user_id="u-1", state={"step": 1}, ttl_seconds=10
        )
        self.assertIsNotNone(created.expires_at)
        await store.begin_run(
            application_id="support",
            user_id="u-1",
            session_id="s-1",
            run_id="run-1",
            framework="langgraph",
        )
        await store.put_a2a_task(replace(_a2a_task(), context_id="s-1"))

        # Reading at t=1008 refreshes sliding TTL to t=1018.
        now[0] = 1008.0
        refreshed = await store.get(session_id="s-1", user_id="u-1")
        self.assertIsNotNone(refreshed)
        self.assertGreater(refreshed.expires_at, created.expires_at)

        # Updating at t=1015 refreshes sliding TTL to t=1025.
        now[0] = 1015.0
        updated = await store.update(
            session_id="s-1", user_id="u-1", state_delta={"step": 2}
        )
        self.assertIsNotNone(updated)

        # Active lease protects the session even after t=1030 and refreshes TTL on release.
        async with store.acquire(session_id="s-1", user_id="u-1") as lease:
            now[0] = 1030.0
            self.assertEqual(await store.reap_expired(), 0)
            self.assertIsNotNone(await store.get(session_id="s-1", user_id="u-1"))
            await lease.patch_state({"step": 3})

        # After lease exit at t=1030, sliding TTL expires at t=1040.
        now[0] = 1035.0
        self.assertEqual(await store.reap_expired(), 0)
        now[0] = 1041.0
        self.assertEqual(await store.reap_expired(), 1)
        self.assertIsNone(await store.get(session_id="s-1", user_id="u-1"))
        self.assertIsNone(await store.get_run(scope=_scope()))
        self.assertIsNone(
            await store.get_a2a_task(
                application_id="support", user_id="u-1", task_id="task-1"
            )
        )

        # Expired sessions are reclaimed transparently on re-create and reject acquire().
        await store.create(session_id="s-2", user_id="u-1", state={}, ttl_seconds=5)
        now[0] = 1050.0
        with self.assertRaises(KeyError):
            async with store.acquire(session_id="s-2", user_id="u-1"):
                pass
        recreated = await store.create(
            session_id="s-2", user_id="u-1", state={"fresh": True}, ttl_seconds=5
        )
        self.assertEqual(recreated.state, {"fresh": True})

    async def test_memory_store_hidden_visibility_keyset_pagination_and_server_state(
        self,
    ) -> None:
        """Verify hidden exclusion with exact keyset pages, server_state, and protected keys."""
        store = MemoryStore(
            protected_state_keys=("role",),
            protected_state_prefixes=("_secret_",),
        )
        await store.start()
        self.addAsyncCleanup(store.close)

        await store.create(
            session_id="a",
            user_id="u-1",
            state={"ok": 1, "role": "admin", "_secret_key": "drop"},
            server_state={"client_type": "web"},
        )
        await store.create(
            session_id="b",
            user_id="u-1",
            state={"ok": 2},
            hidden=True,
            server_state={"client_type": "cli"},
        )
        await store.create(session_id="c", user_id="u-1", state={"ok": 3})
        await store.create(session_id="d", user_id="u-1", state={"ok": 4}, hidden=True)
        await store.create(session_id="e", user_id="u-1", state={"ok": 5})

        # Default list excludes hidden sessions before applying limit.
        first_visible = await store.list(user_id="u-1", limit=2)
        second_visible = await store.list(
            user_id="u-1", after=first_visible[-1].id, limit=2
        )
        self.assertEqual([item.id for item in first_visible], ["a", "c"])
        self.assertEqual([item.id for item in second_visible], ["e"])

        # include_hidden=True returns all sessions in exact lexicographical order.
        all_first = await store.list(user_id="u-1", limit=3, include_hidden=True)
        all_rest = await store.list(
            user_id="u-1", after=all_first[-1].id, limit=3, include_hidden=True
        )
        self.assertEqual([item.id for item in all_first], ["a", "b", "c"])
        self.assertEqual([item.id for item in all_rest], ["d", "e"])

        # Hidden sessions remain accessible by direct get/update/delete.
        hidden_record = await store.get(session_id="b", user_id="u-1")
        self.assertIsNotNone(hidden_record)
        self.assertTrue(hidden_record.hidden)
        self.assertEqual(dict(hidden_record.server_state), {"client_type": "cli"})
        self.assertEqual(dict(hidden_record.application_data), {})

        # Protected keys are stripped on create and update without affecting server_state.
        visible_a = await store.get(session_id="a", user_id="u-1")
        self.assertEqual(visible_a.state, {"ok": 1})
        updated_a = await store.update(
            session_id="a",
            user_id="u-1",
            state_delta={"ok": 10, "role": "root", "_secret_x": "nope"},
            server_state_delta={"plan": "pro"},
        )
        self.assertEqual(updated_a.state, {"ok": 10})
        self.assertEqual(
            dict(updated_a.server_state), {"client_type": "web", "plan": "pro"}
        )

        # Lease mutations keep server_state and application_data isolated from each other.
        async with store.acquire(session_id="a", user_id="u-1") as lease:
            await lease.replace_application_data({"draft": 1})
            await lease.patch_server_state({"verified": True})
            await lease.replace_state({"ok": 11})
            self.assertEqual(dict(lease.record.application_data), {"draft": 1})
            self.assertEqual(
                dict(lease.record.server_state),
                {"client_type": "web", "plan": "pro", "verified": True},
            )
            await lease.replace_server_state({"fresh": True})
            self.assertEqual(dict(lease.record.application_data), {"draft": 1})
            self.assertEqual(dict(lease.record.server_state), {"fresh": True})


class PostgresStoreTests(unittest.IsolatedAsyncioTestCase):
    async def test_default_start_reuses_one_pool_for_lease_connections(self):
        pool = _Pool(_PostgresConnection())
        store = PostgresStore("postgres://example", setup_schema=False)

        with patch(
            "harnest.store_postgres._create_pool", return_value=pool
        ) as create_pool:
            await store.start()
            self.assertIs(store._lease_pool, pool)
            await store.close()

        self.assertEqual(create_pool.await_count, 1)
        self.assertTrue(pool.closed)

    async def test_separate_lease_pool_uses_independent_connection_lane(self):
        operation_connection = _PostgresConnection()
        operation_connection.rows = [_session_row()]
        lease_connection = _PostgresConnection()
        lease_connection.rows = [_session_row(), _session_row()]
        store = PostgresStore(
            "postgres://example",
            _pool=_Pool(operation_connection),
            _lease_pool=_Pool(lease_connection),
            setup_schema=False,
        )

        await store.get(session_id="s-1", user_id="u-1")
        async with store.acquire(session_id="s-1", user_id="u-1") as lease:
            await lease.replace_state({"count": 2})

        self.assertFalse(
            any("pg_advisory_lock" in query for query, _ in operation_connection.executed)
        )
        self.assertTrue(
            any("pg_advisory_lock" in query for query, _ in lease_connection.executed)
        )
        self.assertTrue(
            any("UPDATE harnest_sessions" in query for query, _ in lease_connection.fetched)
        )

    async def test_lease_pool_options_create_and_close_an_isolated_pool(self):
        operation_pool = _Pool(_PostgresConnection())
        lease_pool = _Pool(_PostgresConnection())
        store = PostgresStore(
            "postgres://example",
            pool_options={"min_size": 2, "max_size": 8},
            lease_pool_options={"min_size": 1, "max_size": 4},
            setup_schema=False,
        )

        with patch(
            "harnest.store_postgres._create_pool",
            side_effect=(operation_pool, lease_pool),
        ) as create_pool:
            await store.start()
            await store.close()

        self.assertEqual(
            [item.args for item in create_pool.await_args_list],
            [
                (
                    "postgres://example",
                    {"min_size": 2, "max_size": 8},
                ),
                (
                    "postgres://example",
                    {"min_size": 1, "max_size": 4},
                ),
            ],
        )
        self.assertTrue(operation_pool.closed)
        self.assertTrue(lease_pool.closed)

    async def test_lease_serializes_concurrent_state_lane_writes(self):
        connection = _OverlappingPostgresConnection()
        store = PostgresStore(
            "postgres://example", _pool=_Pool(connection), setup_schema=False
        )

        async with store.acquire(session_id="s-1", user_id="u-1") as lease:
            state_write = asyncio.create_task(lease.replace_state({"count": 2}))
            await asyncio.wait_for(connection.first_write_started.wait(), timeout=1)
            application_write = asyncio.create_task(
                lease.replace_application_data({"wex": {"ready": True}})
            )
            try:
                await asyncio.sleep(0)
                self.assertFalse(connection.second_write_started.is_set())
            finally:
                connection.release_first_write.set()
                await asyncio.gather(state_write, application_write)

        self.assertTrue(connection.second_write_started.is_set())
        self.assertEqual(connection.max_active_writes, 1)
        self.assertEqual(lease.record.state, {"count": 2})
        self.assertEqual(lease.record.application_data, {"wex": {"ready": True}})

    async def test_start_bootstraps_schema_under_advisory_lock(self):
        connection = _PostgresConnection()
        store = PostgresStore("postgres://example", _pool=_Pool(connection))

        await store.start()

        statements = "\n".join(query for query, _ in connection.executed)
        self.assertIn("pg_advisory_xact_lock", statements)
        self.assertIn("harnest_schema_migrations", statements)
        self.assertNotIn("harnest_runs", statements)
        self.assertIn("application_data", statements)
        self.assertIn("harnest_a2a_tasks", statements)
        self.assertIn("harnest_a2a_tasks_by_context_status", statements)
        self.assertNotIn("harnest_continuations", statements)
        self.assertNotIn("harnest_checkpoints", statements)
        self.assertIn("harnest_durable_records", statements)

    async def test_start_migrates_additive_postgres_schema_version_two(self) -> None:
        """Verify additive migration upgrades legacy schema versions to version 7."""
        connection = _PostgresConnection()
        connection.schema_version = 2
        store = PostgresStore("postgres://example", _pool=_Pool(connection))

        await store.start()

        self.assertEqual(connection.schema_version, 7)
        statements = "\n".join(query for query, _ in connection.executed)
        self.assertIn("CREATE TABLE IF NOT EXISTS harnest_durable_records", statements)
        self.assertIn("ADD COLUMN IF NOT EXISTS expires_at timestamptz", statements)
        self.assertIn("ADD COLUMN IF NOT EXISTS ttl_seconds double precision", statements)
        self.assertIn("ADD COLUMN IF NOT EXISTS hidden boolean NOT NULL DEFAULT false", statements)
        self.assertIn("idx_harnest_sessions_expires_at", statements)

    async def test_start_migrates_postgres_schema_version_six_to_seven(self) -> None:
        """Verify v6->v7 migration adds TTL/visibility columns and partial expiry index."""
        connection = _PostgresConnection()
        connection.schema_version = 6
        store = PostgresStore("postgres://example", _pool=_Pool(connection))

        await store.start()

        self.assertEqual(connection.schema_version, 7)
        statements = "\n".join(query for query, _ in connection.executed)
        self.assertIn("ADD COLUMN IF NOT EXISTS expires_at timestamptz", statements)
        self.assertIn("idx_harnest_sessions_expires_at", statements)

    async def test_a2a_list_pushes_filters_order_cursor_and_limit_to_sql(self):
        connection = _PostgresConnection()
        connection.rows = [
            _a2a_row("task-2", timestamp=datetime.now(timezone.utc))
        ]
        store = PostgresStore(
            "postgres://example", _pool=_Pool(connection), setup_schema=False
        )

        page = await store.list_a2a_tasks(
            application_id="support",
            user_id="u-1",
            context_id="context-1",
            status=2,
            status_timestamp_after="2026-09-01T00:00:00+00:00",
            limit=6,
        )

        self.assertEqual(page.total_size, 1)
        self.assertEqual(page.records[0].task_id, "task-2")
        query, arguments = connection.fetched[-1]
        self.assertIn("context_id=$3", query)
        self.assertIn("status=$4", query)
        self.assertIn("status_timestamp >= $5", query)
        self.assertIn("ORDER BY status_timestamp DESC NULLS LAST", query)
        self.assertIn("LIMIT $8", query)
        self.assertEqual(arguments[-1], 6)

    async def test_session_list_filters_and_orders_in_postgres(self) -> None:
        """Push tenant, expiry, visibility, keyset, and limit predicates directly to SQL."""
        connection = _PostgresConnection()
        connection.rows = [_session_row("a"), _session_row("b")]
        store = PostgresStore(
            "postgres://example", _pool=_Pool(connection), setup_schema=False
        )

        sessions = await store.list(user_id="u-1")

        self.assertEqual([item.id for item in sessions], ["a", "b"])
        query, arguments = connection.fetched[-1]
        self.assertIn("WHERE user_id=$1", query)
        self.assertIn("(expires_at IS NULL OR expires_at > now())", query)
        self.assertIn("($4::boolean OR NOT hidden)", query)
        self.assertIn("session_id > $2", query)
        self.assertIn("ORDER BY session_id", query)
        self.assertIn("LIMIT $3", query)
        self.assertEqual(arguments, ("u-1", None, None, False))

        await store.list(user_id="u-1", after="a", limit=2, include_hidden=True)
        _, arguments = connection.fetched[-1]
        self.assertEqual(arguments, ("u-1", "a", 2, True))

    async def test_postgres_ttl_hidden_server_state_protected_keys_and_reaper(self) -> None:
        """Verify Postgres SQL bindings for TTL, hidden, server_state, protected keys, and reaping."""
        now = datetime(2026, 9, 1, 12, 0, 0, tzinfo=timezone.utc)
        future = datetime(2026, 9, 1, 12, 5, 0, tzinfo=timezone.utc)
        past = datetime(2026, 9, 1, 11, 55, 0, tzinfo=timezone.utc)
        connection = _PostgresConnection()
        created_row = {
            **_session_row("s-1"),
            "state": json.dumps({"ok": 1}),
            "application_data": json.dumps({"_harnest_server_state": {"tier": "cli"}}),
            "ttl_seconds": 300.0,
            "expires_at": future,
            "hidden": True,
        }
        connection.rows = [created_row]
        store = PostgresStore(
            "postgres://example",
            _pool=_Pool(connection),
            setup_schema=False,
            protected_state_keys=("role",),
            protected_state_prefixes=("secret_",),
            clock=lambda: now.timestamp(),
        )

        created = await store.create(
            session_id="s-1",
            user_id="u-1",
            state={"ok": 1, "role": "admin", "secret_x": "drop"},
            ttl_seconds=300,
            hidden=True,
            server_state={"tier": "cli"},
        )
        self.assertTrue(created.hidden)
        self.assertEqual(created.expires_at, future.isoformat())
        self.assertEqual(dict(created.server_state), {"tier": "cli"})
        self.assertEqual(dict(created.application_data), {})
        _, create_args = connection.fetched[-1]
        self.assertEqual(json.loads(create_args[2]), {"ok": 1})
        self.assertEqual(
            json.loads(create_args[3]), {"_harnest_server_state": {"tier": "cli"}}
        )
        self.assertEqual(create_args[4], 300.0)
        self.assertIs(create_args[5], True)

        # Sliding TTL refresh on get() issues an UPDATE when ttl_seconds is non-null.
        connection.rows = [
            {**created_row, "is_expired": False},
            {**created_row, "expires_at": future},
        ]
        fetched = await store.get(session_id="s-1", user_id="u-1")
        self.assertIsNotNone(fetched)
        self.assertIn("SET expires_at=now() + (ttl_seconds", connection.fetched[-1][0])

        # update() binds filtered client state, server_state_delta, ttl_seconds, and hidden.
        updated_row = {
            **created_row,
            "application_data": json.dumps(
                {"_harnest_server_state": {"tier": "cli", "mode": "fast"}}
            ),
            "hidden": False,
        }
        connection.rows = [updated_row]
        updated = await store.update(
            session_id="s-1",
            user_id="u-1",
            state_delta={"ok": 2, "role": "forged"},
            server_state_delta={"mode": "fast"},
            ttl_seconds=600,
            hidden=False,
        )
        self.assertIsNotNone(updated)
        self.assertFalse(updated.hidden)
        self.assertEqual(dict(updated.server_state), {"tier": "cli", "mode": "fast"})
        update_sql, update_args = connection.fetched[-1]
        self.assertIn("jsonb_set", update_sql)
        self.assertEqual(json.loads(update_args[2]), {"ok": 2})
        self.assertEqual(json.loads(update_args[3]), {"mode": "fast"})
        self.assertEqual(update_args[4], 600.0)
        self.assertIs(update_args[5], False)

        # reap_expired skips sessions whose advisory lock is busy on another replica.
        connection.try_lock_result = False
        connection.rows = [{"user_id": "u-1", "session_id": "expired-busy"}]
        self.assertEqual(await store.reap_expired(limit=10), 0)
        reap_select = next(
            sql for sql, _ in connection.fetched if "ORDER BY expires_at ASC" in sql
        )
        self.assertIn("WHERE expires_at IS NOT NULL AND expires_at <= now()", reap_select)

        # reap_expired reclaims unlocked expired rows using non-blocking pg_try_advisory_lock.
        connection.try_lock_result = True
        connection.rows = [
            {"user_id": "u-1", "session_id": "expired-idle"},
            {"expires_at": past, "is_expired": True},
            {"session_id": "expired-idle"},
        ]
        # Fetch returns the candidate list; subsequent fetchrow calls pop the next two items.
        orig_fetch = connection.fetch

        async def _reap_fetch(query: str, *arguments: object) -> list[dict[str, object]]:
            """Return only the first row for the candidate scan while keeping fetchrow queue intact."""
            connection.fetched.append((query, arguments))
            return [connection.rows.pop(0)]

        connection.fetch = _reap_fetch  # type: ignore[method-assign]
        try:
            self.assertEqual(await store.reap_expired(limit=10), 1)
        finally:
            connection.fetch = orig_fetch  # type: ignore[method-assign]

    async def test_postgres_lease_preserves_server_state_and_application_data(self) -> None:
        """Ensure Postgres lease server_state and application_data writes never clobber each other."""
        connection = _OverlappingPostgresConnection()
        # Allow the first lease write to proceed immediately without pausing on the overlap barrier.
        connection.release_first_write.set()
        connection.row["application_data"] = json.dumps(
            {"_harnest_server_state": {"origin": "cli"}}
        )
        store = PostgresStore(
            "postgres://example", _pool=_Pool(connection), setup_schema=False
        )

        async with store.acquire(session_id="s-1", user_id="u-1") as lease:
            self.assertEqual(dict(lease.record.server_state), {"origin": "cli"})
            self.assertEqual(dict(lease.record.application_data), {})
            await lease.replace_application_data({"note": "public"})
            self.assertEqual(dict(lease.record.application_data), {"note": "public"})
            self.assertEqual(dict(lease.record.server_state), {"origin": "cli"})
            await lease.patch_server_state({"step": 2})
            self.assertEqual(
                dict(lease.record.server_state), {"origin": "cli", "step": 2}
            )
            self.assertEqual(dict(lease.record.application_data), {"note": "public"})
            await lease.replace_server_state({"only": True})
            self.assertEqual(dict(lease.record.server_state), {"only": True})
            self.assertEqual(dict(lease.record.application_data), {"note": "public"})

    async def test_checkpoint_payloads_use_one_batched_lookup(self):
        """History and provider reconciliation must avoid per-item SQL reads."""

        connection = _PostgresConnection()
        store = PostgresStore("postgres://example", _pool=_Pool(connection))
        await store.start()
        connection.fetched.clear()
        await store._records_api.read_many("checkpoint", ["a", "b"])
        self.assertEqual(len(connection.fetched), 1)
        self.assertIn("key=ANY", connection.fetched[0][0])

    async def test_missing_asyncpg_has_actionable_error(self):
        store = PostgresStore("postgres://example")
        with patch(
            "harnest.store_postgres.importlib.import_module",
            side_effect=ModuleNotFoundError,
        ):
            with self.assertRaisesRegex(RuntimeError, r"harnest\[postgres\]"):
                await store.start()


class RedisStoreTests(unittest.IsolatedAsyncioTestCase):
    async def test_remote_delete_targets_only_the_current_tenant_and_lease(self) -> None:
        """A stale delete hint must not cancel another tenant or a replacement lease."""
        client = FakeRedis()
        self.addAsyncCleanup(client.aclose)
        first = RedisStore("redis://unused", _client=client)
        second = RedisStore("redis://unused", _client=client)
        for store in (first, second):
            await store.start()
            self.addAsyncCleanup(store.close)
        target = dict(user_id="first", session_id="shared")
        other = dict(user_id="second", session_id="shared")
        for scope in (target, other):
            await first.create(**scope, state={})
        entered = asyncio.Event()

        async def parked() -> None:
            """Leave the first tenant waiting under a live lease."""
            async with first.acquire(**target):
                entered.set()
                await asyncio.Future()

        key = first._lease_key(**other)
        async with first.acquire(**other):
            old_token = await client.get(key)
        async with first.acquire(**other) as replacement:
            # The same batch sees a stale request for one tenant and a live
            # request for the other. Only the latter should lose its lease.
            await client.set(key + ":delete", old_token, px=5000)
            task = asyncio.create_task(parked())
            try:
                await asyncio.wait_for(entered.wait(), 1)
                self.assertTrue(await asyncio.wait_for(second.delete(**target), 2))
                self.assertTrue(task.cancelled())
                await replacement.patch_state({"alive": True})
                self.assertTrue((await second.get(**other)).state["alive"])
            finally:
                task.cancel()
                await asyncio.gather(task, return_exceptions=True)

    async def test_slow_deletion_renews_and_checks_redis_ownership(self) -> None:
        """An expired or replaced lock cannot authorize a delayed final delete."""
        from harnest.runtime_contract import SessionConflictError

        client = FakeRedis()
        self.addAsyncCleanup(client.aclose)
        store = RedisStore("redis://unused", _client=client, lease_seconds=1)
        await store.start()
        self.addAsyncCleanup(store.close)
        scope = dict(user_id="u", session_id="s")
        await store.create(**scope, state={})
        key = store._lease_key(**scope)

        async def slow_cleanup(user, session):
            """Wait beyond the initial lease, then simulate losing the renewed lock."""
            token = await client.get(key)
            self.assertIsNotNone(token)
            await asyncio.sleep(1.1)
            self.assertEqual(await client.get(key), token)
            await client.set(key, "new-owner")

        with patch.object(store, "_purge_linked_history", slow_cleanup):
            with self.assertRaises(SessionConflictError):
                await store.delete(**scope)
        self.assertIsNotNone(await store.get(**scope))
        self.assertEqual(await client.get(key), b"new-owner")

    async def test_start_sets_and_validates_schema_version(self):
        client = _RedisClient()
        store = RedisStore("redis://example", _client=client)

        await store.start()

        schema_keys = [key for key in client.values if key.endswith(":schema")]
        # The durable-record store keeps its own marker under the same prefix.
        durable = [key for key in schema_keys if key.endswith(":durability:schema")]
        store_keys = [key for key in schema_keys if key not in durable]
        self.assertEqual(len(store_keys), 1)
        self.assertEqual(client.values[store_keys[0]], "5")
        self.assertEqual([client.values[key] for key in durable], ["1"])

    async def test_start_migrates_additive_schema_version_one(self):
        client = _RedisClient()
        store = RedisStore("redis://example", _client=client)
        client.values[store._key("schema")] = "1"

        await store.start()

        self.assertEqual(client.values[store._key("schema")], "5")

    async def test_a2a_indexes_support_filtered_page_and_status_change(self):
        client = _RedisClient()
        store = RedisStore("redis://example", _client=client)
        older = "2026-09-01T12:00:00+00:00"
        newer = "2026-09-01T12:00:01+00:00"
        await store.put_a2a_task(_a2a_task("a", timestamp=older))
        await store.put_a2a_task(_a2a_task("b", timestamp=newer))

        page = await store.list_a2a_tasks(
            application_id="support",
            user_id="u-1",
            context_id="context-1",
            status=2,
            limit=1,
        )
        await store.put_a2a_task(_a2a_task("b", status=3, timestamp=newer))
        working = await store.list_a2a_tasks(
            application_id="support", user_id="u-1", status=2
        )
        completed = await store.list_a2a_tasks(
            application_id="support", user_id="u-1", status=3
        )

        self.assertEqual([item.task_id for item in page.records], ["b"])
        self.assertEqual(page.total_size, 2)
        self.assertEqual([item.task_id for item in working.records], ["a"])
        self.assertEqual([item.task_id for item in completed.records], ["b"])
        self.assertEqual(client.mget_calls, 3)
        self.assertTrue(
            await store.delete_a2a_task(
                application_id="support", user_id="u-1", task_id="b"
            )
        )
        self.assertIsNone(
            await store.get_a2a_task(
                application_id="support", user_id="u-1", task_id="b"
            )
        )

    def test_atomic_keys_share_one_redis_cluster_slot(self):
        store = RedisStore("redis://example")
        keys = (
            store._session_key("user", "session"),
            store._a2a_task_key("app", "user", "task"),
        )

        slots = {key[key.index("{") : key.index("}") + 1] for key in keys}
        self.assertEqual(len(slots), 1)

    async def test_session_list_uses_one_set_based_mget(self):
        client = _RedisClient()
        client.session_ids = [b"a", b"b"]
        client.multi_values = [
            json.dumps(
                {
                    "id": name,
                    "user_id": "u-1",
                    "state": {},
                    "created_at": "now",
                    "updated_at": "now",
                }
            )
            for name in ("a", "b")
        ]
        store = RedisStore("redis://example", _client=client)

        sessions = await store.list(user_id="u-1")

        self.assertEqual([item.id for item in sessions], ["a", "b"])
        self.assertEqual(client.mget_calls, 1)
        self.assertTrue(all("u-1" not in key for key in client.last_mget_keys))

        client.session_ids = [b"a", b"b", b"c"]
        client.multi_values = [
            json.dumps(
                {
                    "id": "c",
                    "user_id": "u-1",
                    "state": {},
                    "created_at": "now",
                    "updated_at": "now",
                }
            )
        ]
        page = await store.list(user_id="u-1", after="b", limit=1)
        self.assertEqual([item.id for item in page], ["c"])
        _, minimum, maximum, options = client.zrangebylex_calls[-1]
        self.assertEqual((minimum, maximum), ("(b", "+"))
        self.assertEqual(options, {"start": 0, "num": 1})

    async def test_mutation_audit_excludes_tenant_identifiers_and_state(self):
        store = RedisStore("redis://example", _client=_RedisClient())

        with self.assertLogs("harnest.agent.store.audit", level="INFO") as logs:
            await store.create(
                session_id="secret-session",
                user_id="secret-user",
                state={"token": "secret-state"},
            )

        record = logs.records[-1]
        self.assertEqual(record.operation, "session.create")
        self.assertEqual(record.outcome, "committed")
        self.assertFalse(hasattr(record, "session_id"))
        self.assertFalse(hasattr(record, "user_id"))
        self.assertNotIn("secret-state", record.getMessage())

    async def test_checkpoint_and_continuation_round_trip_on_shared_redis(self):
        """Exercise real Lua for binary history, grants, CAS and cross-owner reads."""

        store = RedisStore("redis://unused", _client=FakeRedis())
        await store.start()
        self.addAsyncCleanup(store.close)
        scope = _scope()
        await store.begin_run(application_id="support", user_id="u-1", session_id="s-1",
                              run_id="run-1", framework="langgraph")
        saved = await store.put(_checkpoint(), scope=scope, expected_revision=None)
        with self.assertRaises(CheckpointConflictError):
            await store.put(_checkpoint(), scope=scope, expected_revision=None)
        foreign = replace(scope, user_id="other")
        await store.delete_run(scope=foreign)
        self.assertIsNone(await store.get_checkpoint(scope=foreign, namespace="graph"))
        self.assertEqual([item async for item in store.list_checkpoints(scope=scope)], [saved])
        await store.suspend_continuation(record=_continuation(), external_id="job-1")
        pending, = await store.list_pending_continuations(application_id="support", provider="hatchet")
        self.assertEqual(pending.record.principal_grants.permissions, ("reports.read",))
        await store.cancel_continuation(scope=scope, provider="hatchet", continuation_id="continuation-1",
                                        expected_revision=0, failure=ContinuationFailure("cancelled"))
        self.assertEqual((await store.get_run(scope=scope)).status, "cancelled")

    async def test_session_delete_after_reopening_redis(self):
        """Use persisted session ownership to remove checkpoints and task indexes."""
        client = FakeRedis()
        first = RedisStore("redis://unused", _client=client)
        await first.start()
        await first.create(session_id="s-1", user_id="u-1", state={})
        await first.begin_run(application_id="support", user_id="u-1", session_id="s-1",
                              run_id="run-1", framework="langgraph")
        await first.put(_checkpoint(), scope=_scope(), expected_revision=None)
        await first.put_a2a_task(replace(_a2a_task(), application_id="other", context_id="s-1"))
        await first.close()
        second = RedisStore("redis://unused", _client=client)
        await second.start()
        self.addAsyncCleanup(second.close)
        self.assertTrue(await second.delete(session_id="s-1", user_id="u-1"))
        self.assertIsNone(await second.get_run(scope=_scope()))
        page = await second.list_a2a_tasks(application_id="other", user_id="u-1", context_id="s-1")
        self.assertFalse(page.records)
        for kind in ("session_app", "checkpoint"):
            self.assertFalse((await second.list_records(kind, "", limit=1)).records)

    async def test_redis_checkpoint_deadline_covers_history_and_waits(self):
        """A single Redis retention deadline covers the full invocation generation."""

        store = RedisStore("redis://unused", checkpoint_ttl_seconds=60, _client=FakeRedis())
        await store.start()
        self.addAsyncCleanup(store.close)
        await store.begin_run(application_id="support", user_id="u-1", session_id="s-1",
                              run_id="run-1", framework="langgraph")
        await store.put(_checkpoint(), scope=_scope(), expected_revision=None)
        await store.suspend_continuation(record=_continuation(), external_id="job-1")
        deadlines = []
        for kind in ("run_state", "checkpoint", "wait", "wait_external"):
            row, = (await store.list_records(kind, "", limit=10)).records
            deadlines.append(row.expires_at)
        self.assertIsNotNone(deadlines[0])
        self.assertEqual(len(set(deadlines)), 1)
        self.assertEqual(await store.purge_expired_records(now=deadlines[0] + 1, limit=10), 4)
        self.assertIsNone(await store.get_run(scope=_scope()))

    async def test_redis_ttl_hidden_server_state_protected_keys_and_reaper(
        self,
    ) -> None:
        """Exercise real Lua for Redis TTL, hidden ZSETs, server_state, and reaping."""
        now = [2000.0]
        client = FakeRedis()
        self.addAsyncCleanup(client.aclose)
        store = RedisStore(
            "redis://unused",
            protected_state_keys=("role",),
            protected_state_prefixes=("_priv_",),
            clock=lambda: now[0],
            _client=client,
        )
        await store.start()
        self.addAsyncCleanup(store.close)

        await store.create(
            session_id="a",
            user_id="u-1",
            state={"v": 1, "role": "admin", "_priv_token": "drop"},
            server_state={"client_type": "web"},
        )
        created_b = await store.create(
            session_id="b",
            user_id="u-1",
            state={"v": 2},
            ttl_seconds=10,
            hidden=True,
            server_state={"client_type": "cli"},
        )
        await store.create(session_id="c", user_id="u-1", state={"v": 3})
        await store.create(session_id="d", user_id="u-1", state={"v": 4}, hidden=True)

        # Hidden sessions live only in hidden_sessions ZSET, never in visible sessions ZSET.
        visible_members = [
            item.decode() for item in await client.zrange(store._user_key("u-1"), 0, -1)
        ]
        hidden_members = [
            item.decode()
            for item in await client.zrange(store._hidden_user_key("u-1"), 0, -1)
        ]
        self.assertEqual(visible_members, ["a", "c"])
        self.assertEqual(hidden_members, ["b", "d"])

        # Visible and merged keyset pagination are both exact.
        self.assertEqual(
            [item.id for item in await store.list(user_id="u-1", limit=1)], ["a"]
        )
        self.assertEqual(
            [item.id for item in await store.list(user_id="u-1", after="a", limit=2)],
            ["c"],
        )
        merged_first = await store.list(user_id="u-1", limit=2, include_hidden=True)
        merged_next = await store.list(
            user_id="u-1", after=merged_first[-1].id, limit=2, include_hidden=True
        )
        self.assertEqual([item.id for item in merged_first], ["a", "b"])
        self.assertEqual([item.id for item in merged_next], ["c", "d"])

        # Protected client state was stripped while server_state persisted cleanly.
        record_a = await store.get(session_id="a", user_id="u-1")
        self.assertEqual(record_a.state, {"v": 1})
        self.assertEqual(dict(record_a.server_state), {"client_type": "web"})
        self.assertEqual(dict(record_a.application_data), {})

        # Attach durability + A2A records to expiring session b.
        scope_b = RunScope("support", "u-1", "b", "run-1")
        await store.begin_run(
            application_id="support",
            user_id="u-1",
            session_id="b",
            run_id="run-1",
            framework="langgraph",
        )
        await store.put_a2a_task(replace(_a2a_task(), context_id="b"))

        # Sliding TTL refreshes on get(), update(), and lease release.
        now[0] = 2006.0
        touched = await store.get(session_id="b", user_id="u-1")
        self.assertIsNotNone(touched)
        self.assertGreater(touched.expires_at, created_b.expires_at)

        now[0] = 2012.0
        updated_b = await store.update(
            session_id="b",
            user_id="u-1",
            state_delta={"v": 20, "role": "forged"},
            server_state_delta={"scoped": True},
        )
        self.assertEqual(updated_b.state, {"v": 20})
        self.assertEqual(
            dict(updated_b.server_state), {"client_type": "cli", "scoped": True}
        )

        # Active lease protects b from reaping at t=2030 and refreshes TTL on exit.
        async with store.acquire(session_id="b", user_id="u-1") as lease:
            now[0] = 2030.0
            self.assertEqual(await store.reap_expired(), 0)
            await lease.replace_application_data({"note": "keep"})
            await lease.patch_server_state({"leased": True})
            self.assertEqual(dict(lease.record.application_data), {"note": "keep"})
            self.assertEqual(
                dict(lease.record.server_state),
                {"client_type": "cli", "scoped": True, "leased": True},
            )

        # After lease exit at t=2030, b expires at t=2040 and reaping purges linked history.
        now[0] = 2035.0
        self.assertEqual(await store.reap_expired(), 0)
        now[0] = 2041.0
        self.assertEqual(await store.reap_expired(), 1)
        self.assertIsNone(await store.get(session_id="b", user_id="u-1"))
        self.assertIsNone(await store.get_run(scope=scope_b))
        self.assertIsNone(
            await store.get_a2a_task(
                application_id="support", user_id="u-1", task_id="task-1"
            )
        )

        # Toggling hidden via update() moves a session between visible and hidden ZSETs.
        toggled = await store.update(
            session_id="d", user_id="u-1", state_delta={}, hidden=False
        )
        self.assertIsNotNone(toggled)
        self.assertFalse(toggled.hidden)
        self.assertEqual(
            [item.id for item in await store.list(user_id="u-1")], ["a", "c", "d"]
        )

    async def test_missing_redis_has_actionable_error(self):
        with patch(
            "harnest.store_redis.importlib.import_module",
            side_effect=ModuleNotFoundError,
        ):
            store = RedisStore("redis://example")
            with self.assertRaisesRegex(RuntimeError, r"harnest\[redis\]"):
                await store.start()

if __name__ == "__main__":
    unittest.main()

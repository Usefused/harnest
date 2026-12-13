"""Durability storage roles in the storage registry and lifecycle discovery."""

from __future__ import annotations

import tempfile
import unittest
from pathlib import Path
from typing import Any

from pydantic import ValidationError

from harnest._durability_config import (
    ConfiguredDurabilityStore,
    DurabilitySpec,
    default_sqlite_path,
    read_durability_spec,
    resolve_reference,
)
from harnest.bundle import BundleConventionError, _execution_storage
from harnest.checkpoint import MemoryStore
from harnest.durability import MemoryDurabilityStore, Record, SQLiteDurabilityStore, durability_tier
from harnest.extension_loader import ExtensionDiscoveryError, discover_extensions
from harnest.store import StorageRegistry


class _CheckpointAndDurability(MemoryStore):
    """Stand-in for a built-in store that also implements the durability contract."""

    def __init__(self) -> None:
        super().__init__()
        self._records = MemoryDurabilityStore()

    async def get_record(self, kind: str, key: str) -> Record | None:
        return await self._records.get_record(kind, key)

    async def put_record(self, kind: str, key: str, value: Any, **options: Any) -> Record | None:
        return await self._records.put_record(kind, key, value, **options)


class _Codec:
    async def encode(self, kind: str, key: str, value: Any) -> Any:
        return value

    async def decode(self, kind: str, key: str, value: Any) -> Any:
        return value


class _ManagedCodec(_Codec):
    async def start(self) -> None:
        return None

    async def close(self) -> None:
        return None


class StorageRegistryDurabilityTests(unittest.TestCase):
    """How the registry chooses and owns the durability store."""

    def test_checkpoint_store_does_not_select_durability(self) -> None:
        store = MemoryStore()
        registry = StorageRegistry(sessions=store, checkpoints=store)
        self.assertIsNone(registry.durability)
        self.assertEqual(registry.owned_resources(), (store,))

    def test_registries_without_durable_storage_have_none(self) -> None:
        self.assertIsNone(StorageRegistry().durability)

    def test_custom_checkpoint_store_does_not_select_durability(self) -> None:
        store = _CheckpointAndDurability()
        registry = StorageRegistry(sessions=store, checkpoints=store)
        self.assertIsNone(registry.durability)
        self.assertEqual(registry.owned_resources(), (store,))

    def test_declared_store_wins_and_is_owned(self) -> None:
        durable = MemoryDurabilityStore()
        registry = StorageRegistry(checkpoints=MemoryStore(), durability=durable)
        self.assertIs(registry.durability, durable)
        self.assertIn(durable, registry.owned_resources())

    def test_declared_store_takes_priority_over_the_checkpoint_store(self) -> None:
        declared = MemoryDurabilityStore()
        registry = StorageRegistry(checkpoints=_CheckpointAndDurability(), durability=declared)
        self.assertIs(registry.durability, declared)

    def test_codec_must_implement_the_protocol(self) -> None:
        with self.assertRaisesRegex(TypeError, "durability_codec"):
            StorageRegistry(durability_codec=object())  # type: ignore[arg-type]

    def test_only_codecs_with_resources_are_started(self) -> None:
        plain, managed = _Codec(), _ManagedCodec()
        self.assertNotIn(plain, StorageRegistry(durability_codec=plain).owned_resources())
        self.assertIn(managed, StorageRegistry(durability_codec=managed).owned_resources())


class DurabilityDiscoveryTests(unittest.TestCase):
    """``@lifecycle.storage.durability`` and ``.durability_codec`` in lifecycle files."""

    def discover(self, source: str) -> Any:
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        lifecycle = Path(directory.name) / "lifecycle"
        lifecycle.mkdir()
        (lifecycle / "storage.py").write_text(source)
        return discover_extensions(lifecycle, framework="langgraph")

    def test_scaffold_style_storage_file_still_compiles(self) -> None:
        discovered = self.discover(
            "from harnest import lifecycle\n"
            "from harnest.store import MemoryStore\n"
            "store = MemoryStore()\n"
            "@lifecycle.storage.sessions\ndef sessions():\n    return store\n"
            "@lifecycle.storage.durability\ndef checkpoints():\n    return store\n"
        )
        self.assertIs(discovered.storage_registry.durability, discovered.checkpointer)
        self.assertIs(discovered.checkpointer, discovered.session_store)

    def test_durability_and_codec_factories_are_discovered(self) -> None:
        discovered = self.discover(
            "from harnest import lifecycle\n"
            "from harnest.store import MemoryStore\n"
            "from harnest.durability import MemoryDurabilityStore\n"
            "store = MemoryStore()\n"
            "@lifecycle.storage.sessions\n"
            "def sessions():\n    return store\n"
            "@lifecycle.storage.durability\ndef durability():\n    return MemoryDurabilityStore()\n"
            "class Codec:\n"
            "    async def encode(self, kind, key, value):\n        return value\n"
            "    async def decode(self, kind, key, value):\n        return value\n"
            "@lifecycle.storage.durability_codec\ndef codec():\n    return Codec()\n"
        )
        registry = discovered.storage_registry
        self.assertIsInstance(registry.durability, MemoryDurabilityStore)
        self.assertEqual(type(registry.durability_codec).__name__, "Codec")

    def test_factories_must_return_the_right_contracts(self) -> None:
        base = (
            "from harnest import lifecycle\n"
            "from harnest.store import MemoryStore\n"
            "store = MemoryStore()\n"
            "@lifecycle.storage.sessions\n"
            "def sessions():\n    return store\n"
        )
        for role in ("durability", "durability_codec"):
            with self.subTest(role=role), self.assertRaisesRegex(ExtensionDiscoveryError, "must implement"):
                self.discover(base + f"@lifecycle.storage.{role}\ndef bad():\n    return object()\n")

    def test_only_one_durability_factory_is_allowed(self) -> None:
        with self.assertRaisesRegex(ExtensionDiscoveryError, "storage.durability"):
            self.discover(
                "from harnest import lifecycle\n"
                "from harnest.store import MemoryStore\n"
                "from harnest.durability import MemoryDurabilityStore\n"
                "store = MemoryStore()\n"
                "@lifecycle.storage.sessions\n"
                "def sessions():\n    return store\n"
                "@lifecycle.storage.durability\ndef one():\n    return MemoryDurabilityStore()\n"
                "@lifecycle.storage.durability\ndef two():\n    return MemoryDurabilityStore()\n"
            )


class DurabilityConfigTests(unittest.IsolatedAsyncioTestCase):
    """``spec.durability`` in config.yaml."""

    def project(self, durability: str | None) -> Path:
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        root = Path(directory.name)
        body = "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nspec:\n  entrypoint: agent.py\n"
        if durability is not None:
            body += "  durability:\n" + "".join(f"    {line}\n" for line in durability.splitlines())
        (root / "config.yaml").write_text(body)
        return root

    def test_each_store_accepts_only_its_own_settings(self) -> None:
        valid = [
            {"store": "memory"},
            {"store": "sqlite"},
            {"store": "sqlite", "path": "/data/a.db", "synchronous": "NORMAL"},
            {"store": "postgres", "url": "${DATABASE_URL}"},
            {"store": "redis", "url": "redis://x", "prefix": "agent"},
        ]
        invalid = [
            {"store": "memory", "recovery": {"maxAttempts": -1}},
            {"store": "memory", "recovery": {"maxAttempts": True}},
            {"store": "memory", "recovery": {"leaseSeconds": 0}},
            {"store": "mongo"},
            {"store": "postgres"},
            {"store": "memory", "path": "/x"},
            {"store": "sqlite", "url": "postgres://x"},
            {"store": "redis", "url": "redis://x", "extra": 1},
        ]
        for value in valid:
            with self.subTest(value=value):
                DurabilitySpec.model_validate(value)
        for value in invalid:
            with self.subTest(value=value), self.assertRaises(ValidationError):
                DurabilitySpec.model_validate(value)

    def test_references_resolve_exactly_and_name_only_the_variable(self) -> None:
        self.assertEqual(resolve_reference("${DB}", {"DB": "postgres://secret"}, field="url"), "postgres://secret")
        self.assertEqual(resolve_reference("postgres://plain", {}, field="url"), "postgres://plain")
        with self.assertRaisesRegex(ValueError, "unset environment variable DB"):
            resolve_reference("${DB}", {}, field="url")
        with self.assertRaisesRegex(ValueError, "exact"):
            resolve_reference("postgres://${HOST}/db", {"HOST": "h"}, field="url")

    def test_default_sqlite_path_lives_outside_the_artifact(self) -> None:
        self.assertEqual(
            default_sqlite_path("helpdesk", {"HARNEST_DATA_DIR": "/srv/harnest"}),
            Path("/srv/harnest/durability/helpdesk.db"),
        )
        self.assertEqual(
            default_sqlite_path("helpdesk", {"XDG_DATA_HOME": "/xdg"}),
            Path("/xdg/harnest/durability/helpdesk.db"),
        )

    async def test_configured_sqlite_resolves_at_start_and_persists(self) -> None:
        data = tempfile.TemporaryDirectory()
        self.addCleanup(data.cleanup)
        spec = read_durability_spec(self.project("store: sqlite"))
        assert spec is not None
        environ = {"HARNEST_DATA_DIR": data.name}
        store = ConfiguredDurabilityStore(spec, agent_name="helpdesk", environ=environ)
        self.assertEqual(durability_tier(store), 3)
        with self.assertRaisesRegex(RuntimeError, "not started"):
            await store.get_record("run", "a")
        await store.start()
        await store.put_record("run", "a", {"ok": True})
        await store.close()
        reopened = SQLiteDurabilityStore(Path(data.name) / "durability" / "helpdesk.db")
        await reopened.start()
        self.addAsyncCleanup(reopened.close)
        self.assertEqual((await reopened.get_record("run", "a")).value, {"ok": True})

    async def test_relative_sqlite_paths_and_unset_references_fail_at_start(self) -> None:
        for settings, message in (("store: sqlite\npath: data/a.db", "absolute"),
                                  ("store: postgres\nurl: ${MISSING_URL}", "MISSING_URL")):
            spec = read_durability_spec(self.project(settings))
            assert spec is not None
            with self.subTest(settings=settings), self.assertRaisesRegex(ValueError, message):
                await ConfiguredDurabilityStore(spec, agent_name="a", environ={}).start()

    def test_compiler_uses_config_only_without_a_code_store(self) -> None:
        project = self.project("store: memory")
        scaffolded = StorageRegistry(sessions=MemoryStore(), checkpoints=MemoryStore())
        declared = MemoryDurabilityStore()
        configured, adapter, recovery = _execution_storage(scaffolded, project, "agent one")
        self.assertIsInstance(configured, ConfiguredDurabilityStore)
        self.assertIs(adapter._records_api.store, configured)
        self.assertEqual(recovery.max_attempts, 3)
        explicit, _, policy = _execution_storage(StorageRegistry(durability=declared),
            self.project("store: sqlite\nrecovery: {maxAttempts: 0, leaseSeconds: 9}"), "a")
        self.assertIs(explicit, declared)
        self.assertEqual((policy.max_attempts, policy.lease_seconds), (0, 9))
        default, provider, _ = _execution_storage(scaffolded, self.project(None), "a")
        self.assertIsInstance(default, MemoryStore)
        self.assertIsNot(default, scaffolded.checkpoints)
        self.assertIs(default, provider)

    def test_invalid_config_is_a_compile_error(self) -> None:
        empty = StorageRegistry()
        with self.assertRaisesRegex(BundleConventionError, "spec.durability"):
            _execution_storage(empty, self.project("store: postgres"), "a")


if __name__ == "__main__":
    unittest.main()

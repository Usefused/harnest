"""Durability storage roles in the storage registry and lifecycle discovery."""

from __future__ import annotations

import tempfile
import unittest
from pathlib import Path
from typing import Any

from harnest import durable, lifecycle
from harnest.bundle import BundleConventionError, _execution_storage, _reject_durability_yaml
from harnest.agent import Agent, tool
from harnest.task import task
from harnest.cron import cron
from harnest.checkpoint import MemoryStore
from harnest.durability import MemoryDurabilityStore, Record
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

    def test_stacked_provider_does_not_choose_run_recovery(self) -> None:
        """All roles share one instance. Only the authored root chooses recovery."""
        for suffix in ("", "()", "(order=7)"):
            with self.subTest(suffix=suffix):
                extensions = self.discover(
                    "from harnest import lifecycle\nfrom harnest.store import MemoryStore\n"
                    "@lifecycle.storage.custom('db')\n"
                    f"@lifecycle.storage.durability{suffix}\n"
                    "@lifecycle.storage.sessions\n"
                    "def storage(): return MemoryStore()\n"
                )
                store, checkpoints, _ = _execution_storage(extensions, Agent("a", "test/model"))
                self.assertIsNone(checkpoints)
                self.assertIs(store, extensions.session_store)
                self.assertIs(store, extensions.storage_registry.custom["db"])
                self.assertEqual(extensions.storage_registry.owned_resources(), (store,))
                _, checkpoints, policy = _execution_storage(extensions, durable.Agent("a", "test/model"))
                self.assertIs(checkpoints, store)
                self.assertEqual((policy.seconds, policy.max_attempts, policy.lease_seconds), (604800, 3, 30))

    def test_legacy_options_are_rejected(self) -> None:
        """Removed settings must never silently change a declaration's durability."""
        for register in (tool, task, cron, durable.tool, durable.task, durable.cron):
            with self.subTest(register=register), self.assertRaises(TypeError):
                register(**{"durable": True})
        for key in ("scope", "tools", "models", "retention", "max_attempts", "lease_seconds"):
            with self.subTest(key=key), self.assertRaises(TypeError):
                lifecycle.storage.durability(**{key: "application"})

    def test_invalid_policy_fails_at_definition(self) -> None:
        """Reject malformed recovery values before compilation starts."""
        for options in (
            {"scope": "all"}, {"journal_tools": 1}, {"journal_models": "true"}, {"retention": "0d"},
            {"retention": "7days"}, {"max_attempts": -1}, {"max_attempts": True},
            {"lease_seconds": 0}, {"lease_seconds": 0.5},
        ):
            with self.subTest(options=options), self.assertRaises((ValueError, TypeError)):
                durable.Agent("a", "test/model", **options)

    def test_yaml_cannot_override_or_silently_disable_recovery(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "config.yaml").write_text("spec: {durability: {store: sqlite}}")
            with self.assertRaisesRegex(BundleConventionError, "@lifecycle.storage.durability"):
                _reject_durability_yaml(root)


if __name__ == "__main__":
    unittest.main()

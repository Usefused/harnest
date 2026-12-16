"""Framework boundary objects used by compiled Harnest artifacts."""

from __future__ import annotations

from dataclasses import dataclass, field
import re
from types import MappingProxyType
from typing import Any, Mapping, Sequence

from .frameworks.registry import framework_names
from .agent import _AdvancedAgentDefinition
from .assets import AssetStore
from .checkpoint import CheckpointAuthority, FrameworkStorage, is_session_authority
from .context import ContextValue
from .context_sandboxes import SandboxRegistry
from .credentials import CredentialProvider
from .http_routes import HTTPRouteExtension
from .lifecycle import LifecycleListener
from .lifecycle_coverage import LifecycleCoverage, lifecycle_coverage
from .output import OutputPolicy
from .session import SessionStore
from .skills import SkillRegistry
from .learning import SkillLearning
from .storage_registry import CustomStorage, StorageRegistry
from ._record_work import RecordWork
from ._local_work import LocalWork
from ._mixed_work import MixedWork
from .memory import MemoryStore
from .durability import DurabilityCodec, DurabilityStore
from .structured import PydanticModel, validate_output_schema


_ASSET_STORE_NAME = re.compile(r"^[A-Za-z][A-Za-z0-9._~-]{0,63}$")


@dataclass(frozen=True, slots=True)
class RuntimeCapabilities:
    """Validated application-owned resources consumed by every runtime."""

    session_store: SessionStore | FrameworkStorage | None = None
    checkpointer: CheckpointAuthority | None = None
    asset_store: AssetStore | None = field(default=None, repr=False)
    asset_stores: Mapping[str, AssetStore] = field(default_factory=dict, repr=False)
    credential_provider: CredentialProvider | None = field(default=None, repr=False)
    http_routes: Sequence[HTTPRouteExtension] = field(default=(), repr=False)
    output_policy: OutputPolicy = OutputPolicy()
    telemetry_exporters: Sequence[LifecycleListener] = field(default=(), repr=False)
    context_values: Sequence[ContextValue] = ()
    custom_stores: Mapping[str, CustomStorage] = field(default_factory=dict, repr=False)
    task_store: RecordWork | LocalWork | MixedWork | None = field(default=None, repr=False)
    cron_store: RecordWork | LocalWork | MixedWork | None = field(default=None, repr=False)
    memory_store: MemoryStore | None = field(default=None, repr=False)
    durability_store: DurabilityStore | None = field(default=None, repr=False)
    durability_codec: DurabilityCodec | None = field(default=None, repr=False)
    skill_registry: SkillRegistry = field(default_factory=SkillRegistry, repr=False)
    sandbox_registry: SandboxRegistry = field(default_factory=SandboxRegistry, repr=False)
    storage_registry: StorageRegistry = field(init=False, repr=False, compare=False)

    def __post_init__(self) -> None:
        """Validate capability contracts and freeze repeatable collections."""

        _validate_session_store(self.session_store)
        _validate_optional_type(
            self.checkpointer, CheckpointAuthority, field_name="checkpointer"
        )
        stores = _asset_storage_capabilities(self.asset_store, self.asset_stores)
        registry = StorageRegistry(
            sessions=self.session_store,
            checkpoints=self.checkpointer,
            assets=stores,
            custom=self.custom_stores,
            tasks=self.task_store,
            cron=self.cron_store,
            memory=self.memory_store,
            durability=self.durability_store,
            durability_codec=self.durability_codec,
        )
        object.__setattr__(self, "storage_registry", registry)
        object.__setattr__(self, "durability_store", registry.durability)
        object.__setattr__(self, "asset_stores", registry.assets)
        object.__setattr__(self, "asset_store", registry.default_assets)
        object.__setattr__(self, "custom_stores", registry.custom)
        _validate_optional_type(
            self.credential_provider,
            CredentialProvider,
            field_name="credential_provider",
        )
        if not isinstance(self.output_policy, OutputPolicy):
            raise TypeError("output_policy must be OutputPolicy")
        object.__setattr__(
            self, "http_routes", _http_route_extensions(self.http_routes)
        )
        object.__setattr__(
            self,
            "telemetry_exporters",
            _telemetry_exporter_factories(self.telemetry_exporters),
        )
        object.__setattr__(
            self, "context_values", _context_capabilities(self.context_values)
        )
        if not isinstance(self.skill_registry, SkillRegistry):
            raise TypeError("skill_registry must be SkillRegistry")
        if not isinstance(self.sandbox_registry, SandboxRegistry):
            raise TypeError("sandbox_registry must be SandboxRegistry")


@dataclass(frozen=True, slots=True)
class CompiledApplication:
    """The framework-neutral object exported by every generated artifact."""

    name: str
    framework: str
    mode: str
    target: Any
    framework_app: Any | None = None
    managed_definition: Any | None = field(default=None, repr=False)
    framework_extensions: Sequence[Any] = field(default=(), repr=False)
    framework_checkpointer: Any | None = field(default=None, repr=False)
    kind: str = "agent"
    bridge: _AdvancedAgentDefinition | None = None
    lifecycle_extensions: Sequence[Any] = ()
    session_store: SessionStore | FrameworkStorage | None = None
    checkpointer: CheckpointAuthority | None = None
    asset_store: AssetStore | None = field(default=None, repr=False)
    asset_stores: Mapping[str, AssetStore] = field(default_factory=dict, repr=False)
    credential_provider: CredentialProvider | None = field(default=None, repr=False)
    http_routes: Sequence[HTTPRouteExtension] = field(default=(), repr=False)
    output_policy: OutputPolicy = OutputPolicy()
    telemetry_exporters: Sequence[Any] = field(default=(), repr=False)
    input_schema: PydanticModel | None = None
    output_schema: PydanticModel | None = None
    journal_tools: bool = True
    journal_models: bool = False
    retention_seconds: int = 604800
    recovery_max_attempts: int = 3
    recovery_lease_seconds: int = 30
    checkpoint_metadata: dict[str, str] | None = None
    context_values: Sequence[ContextValue] = ()
    tasks: Sequence[Any] = field(default=(), repr=False)
    crons: Sequence[Any] = field(default=(), repr=False)
    extensions: Sequence[Any] = field(default=(), repr=False)
    harnest_version: str | None = None
    framework_distribution: str | None = None
    framework_version: str | None = None
    custom_stores: Mapping[str, CustomStorage] = field(default_factory=dict, repr=False)
    task_store: RecordWork | LocalWork | MixedWork | None = field(default=None, repr=False)
    cron_store: RecordWork | LocalWork | MixedWork | None = field(default=None, repr=False)
    memory_store: MemoryStore | None = field(default=None, repr=False)
    durability_store: DurabilityStore | None = field(default=None, repr=False)
    durability_codec: DurabilityCodec | None = field(default=None, repr=False)
    skill_registry: SkillRegistry = field(default_factory=SkillRegistry, repr=False)
    sandbox_registry: SandboxRegistry = field(default_factory=SandboxRegistry, repr=False)
    skill_learning: SkillLearning | None = field(default=None, repr=False)
    _child_definitions: Mapping[str, Any] = field(default_factory=dict, repr=False, compare=False, kw_only=True)
    _child_bindings: Any = field(default=None, repr=False, compare=False, kw_only=True)
    _child_config: Any = field(default=None, repr=False, compare=False, kw_only=True)
    _child_group: str = field(default="", repr=False, compare=False, kw_only=True)
    _parent_application_id: str = field(default="", repr=False, compare=False, kw_only=True)
    # Keep an unused lifecycle provider dormant until an eligible declaration exists.
    _configured_durability: DurabilityStore | None = field(default=None, repr=False, compare=False, kw_only=True)
    _child_runs: Any = field(init=False, default=None, repr=False, compare=False)
    _scoped_durability: Any = field(init=False, default=None, repr=False, compare=False)
    runtime_capabilities: RuntimeCapabilities = field(
        init=False, repr=False, compare=False
    )
    storage_registry: StorageRegistry = field(init=False, repr=False, compare=False)
    lifecycle_coverage: LifecycleCoverage = field(
        init=False, repr=False, compare=False
    )

    @property
    def _restart_storage(self) -> bool:
        """Only stores that outlive the process need a reconstructable child configuration."""
        from .checkpoint import MemoryStore as MemoryCheckpointStore
        from .durability import MemoryDurabilityStore

        store = self._configured_durability
        return store is not None and not isinstance(store, (MemoryCheckpointStore, MemoryDurabilityStore))

    def _marked_calls(self, *, create: bool = False) -> Any:
        """Share one tool runtime, including tools first encountered at invocation."""
        if create and self._scoped_durability is None and self.checkpointer is None:
            from ._scoped_durability import ScopedDurability
            from .durability import MemoryDurabilityStore

            store = self.durability_store
            if store is None and (not self._restart_storage or getattr(self._child_runs, "records", None) is not None):
                store = self._configured_durability
            if store is None:
                store = MemoryDurabilityStore()
            calls = ScopedDurability(self, store)
            # An inline declaration can arrive after lifecycle startup.
            if self.durability_store is None:
                calls.start()
            object.__setattr__(self, "_scoped_durability", calls)
        return self._scoped_durability

    def __post_init__(self) -> None:
        """Freeze normalized metadata at the compiled framework boundary."""

        if self.framework not in framework_names():
            raise ValueError(f"unsupported compiled framework: {self.framework}")
        if self.mode not in {"managed", "advanced"}:
            raise ValueError(f"unsupported compiled mode: {self.mode}")
        if self.kind not in {"agent", "graph", "advanced"}:
            raise ValueError(f"unsupported compiled application kind: {self.kind}")
        capabilities = RuntimeCapabilities(
            session_store=self.session_store,
            checkpointer=self.checkpointer,
            asset_store=self.asset_store,
            asset_stores=self.asset_stores,
            custom_stores=self.custom_stores,
            task_store=self.task_store,
            cron_store=self.cron_store,
            memory_store=self.memory_store,
            durability_store=self.durability_store,
            durability_codec=self.durability_codec,
            credential_provider=self.credential_provider,
            http_routes=self.http_routes,
            output_policy=self.output_policy,
            telemetry_exporters=self.telemetry_exporters,
            context_values=self.context_values,
            skill_registry=self.skill_registry,
            sandbox_registry=self.sandbox_registry,
        )
        object.__setattr__(self, "runtime_capabilities", capabilities)
        if self._child_definitions or (self._configured_durability is not None and not self._child_group):
            from ._child_runs import ChildRuns

            object.__setattr__(self, "_child_runs", ChildRuns(self))
        if self.durability_store is not None and self.checkpointer is None:
            self._marked_calls(create=True)
        _publish_compatibility_attributes(self, capabilities)
        object.__setattr__(
            self,
            "lifecycle_coverage",
            lifecycle_coverage(self.framework, self.mode),
        )
        object.__setattr__(
            self, "lifecycle_extensions", tuple(self.lifecycle_extensions)
        )
        object.__setattr__(self, "framework_extensions", tuple(self.framework_extensions))
        object.__setattr__(self, "tasks", _compiled_tasks(self.tasks))
        object.__setattr__(self, "crons", _compiled_crons(self.crons, self.tasks))
        object.__setattr__(
            self,
            "extensions",
            _compiled_extensions(self.extensions),
        )
        object.__setattr__(
            self, "checkpoint_metadata", dict(self.checkpoint_metadata or {})
        )
        validate_output_schema(
            self.input_schema, field_name="compiled application input_schema"
        )
        validate_output_schema(
            self.output_schema, field_name="compiled application output_schema"
        )


def _publish_compatibility_attributes(
    application: CompiledApplication, capabilities: RuntimeCapabilities
) -> None:
    """Keep legacy fields as aliases while runtimes migrate to the grouping."""

    # The aliases preserve imported artifact behavior and direct application
    # construction without allowing validation to diverge between transports.
    for name in (
        "session_store",
        "checkpointer",
        "asset_store",
        "asset_stores",
        "custom_stores",
        "task_store",
        "cron_store",
        "memory_store",
        "durability_store",
        "durability_codec",
        "storage_registry",
        "credential_provider",
        "http_routes",
        "output_policy",
        "telemetry_exporters",
        "context_values",
        "skill_registry",
        "sandbox_registry",
    ):
        object.__setattr__(application, name, getattr(capabilities, name))


def _validate_session_store(value: Any) -> None:
    """Accept the portable protocol or framework-specific storage that owns sessions."""

    if value is not None and not is_session_authority(value):
        raise TypeError(
            "session_store must implement SessionStore or be native storage that owns sessions"
        )


def _validate_optional_type(value: Any, expected: type[Any], *, field_name: str) -> None:
    """Validate one optional capability without initializing external resources."""

    if value is not None and not isinstance(value, expected):
        raise TypeError(f"{field_name} must implement {expected.__name__}")


def _asset_storage_capabilities(
    legacy: AssetStore | None, configured: Mapping[str, AssetStore]
) -> Mapping[str, AssetStore]:
    """Normalize named stores while preserving the legacy default field."""

    if not isinstance(configured, Mapping):
        raise TypeError("asset_stores must be a mapping")
    stores = dict(configured)
    for name, store in stores.items():
        if not isinstance(name, str) or not _ASSET_STORE_NAME.fullmatch(name):
            raise ValueError(
                "asset store names must be valid storage identifiers"
            )
        _validate_optional_type(store, AssetStore, field_name=f"asset_stores[{name!r}]")
    if legacy is not None:
        _validate_optional_type(legacy, AssetStore, field_name="asset_store")
        if "default" in stores and stores["default"] is not legacy:
            raise ValueError("asset_store must match asset_stores['default']")
        stores["default"] = legacy
    return MappingProxyType(stores)


def _http_route_extensions(values: Sequence[Any]) -> tuple[HTTPRouteExtension, ...]:
    """Freeze only compiler-created HTTP route extensions on the application."""

    normalized = tuple(values)
    if any(not isinstance(item, HTTPRouteExtension) for item in normalized):
        raise TypeError("http_routes must contain HTTPRouteExtension values")
    return normalized


def _telemetry_exporter_factories(
    values: Sequence[Any],
) -> tuple[LifecycleListener, ...]:
    """Freeze only discovered telemetry factories for runtime initialization."""

    normalized = tuple(values)
    if any(not isinstance(item, LifecycleListener) for item in normalized):
        raise TypeError("telemetry_exporters must contain LifecycleListener values")
    if any(item.phase != "telemetry_exporter" for item in normalized):
        raise TypeError("telemetry_exporters must contain telemetry_exporter factories")
    return normalized


def _context_capabilities(values: Sequence[Any]) -> tuple[ContextValue, ...]:
    """Freeze typed context resources and reject ambiguous lookup names."""

    normalized = tuple(values)
    if any(not isinstance(item, ContextValue) for item in normalized):
        raise TypeError("context_values must contain ContextValue values")
    names = [item.name for item in normalized]
    duplicates = sorted({name for name in names if names.count(name) > 1})
    if duplicates:
        raise ValueError("duplicate context resource names: " + ", ".join(duplicates))
    return normalized


def _compiled_extensions(values: Sequence[Any]) -> tuple[Any, ...]:
    """Freeze only compiler-activated extension singletons on the application."""

    from .extensions import ActivatedExtension

    normalized = tuple(values)
    if any(not isinstance(item, ActivatedExtension) for item in normalized):
        raise TypeError(
            "CompiledApplication.extensions must contain ActivatedExtension values"
        )
    names = tuple(item.descriptor.name for item in normalized)
    if len(names) != len(set(names)):
        raise ValueError("compiled application extension names must be unique")
    return normalized


def _compiled_tasks(values: Sequence[Any]) -> tuple[Any, ...]:
    """Freeze compiler-created tasks without importing their queue backend."""

    from .task import CompiledTask

    normalized = tuple(values)
    if any(not isinstance(item, CompiledTask) for item in normalized):
        raise TypeError("tasks must contain CompiledTask values")
    names = tuple(item.name for item in normalized)
    if len(names) != len(set(names)):
        raise ValueError("compiled task names must be unique")
    return normalized


def _compiled_crons(values: Sequence[Any], tasks: Sequence[Any]) -> tuple[Any, ...]:
    """Freeze compiler-created schedules and enforce target ownership."""

    from .cron import CompiledCron

    normalized = tuple(values)
    if any(not isinstance(item, CompiledCron) for item in normalized):
        raise TypeError("crons must contain CompiledCron values")
    names = tuple(item.name for item in normalized)
    if len(names) != len(set(names)):
        raise ValueError("compiled cron names must be unique")
    owned = {id(item) for item in tasks}
    if any(id(item.task) not in owned for item in normalized):
        raise ValueError("compiled cron targets must belong to application tasks")
    return normalized


# RuntimeCapabilities remains an internal compiler/runtime seam; authored agents
# continue to depend on CompiledApplication's established flat attributes.
__all__ = ["CompiledApplication"]

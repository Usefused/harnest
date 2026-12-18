"""Framework boundary objects used by compiled Harnest artifacts."""

from __future__ import annotations

from dataclasses import dataclass, field
import re
from types import MappingProxyType
from typing import TYPE_CHECKING, Any, Mapping, Sequence

from .output import OutputPolicy

if TYPE_CHECKING:
    from ._local_work import LocalWork
    from ._mixed_work import MixedWork
    from ._record_work import RecordWork
    from .agent import _AdvancedAgentDefinition
    from .assets import AssetStore
    from .checkpoint import CheckpointAuthority, FrameworkStorage
    from .context import ContextValue
    from .context_sandboxes import SandboxRegistry
    from .credentials import CredentialProvider
    from .durability import DurabilityCodec, DurabilityStore
    from .http_routes import HTTPRouteExtension
    from .learning import SkillLearning
    from .lifecycle import LifecycleListener
    from .lifecycle_coverage import LifecycleCoverage
    from .memory import MemoryStore
    from .session import SessionStore
    from .skills import SkillRegistry
    from .storage_registry import CustomStorage, StorageRegistry
    from .structured import PydanticModel


_ASSET_STORE_NAME = re.compile(r"^[A-Za-z][A-Za-z0-9._~-]{0,63}$")


def _default_skill_registry() -> SkillRegistry:
    """Instantiate an empty skill registry lazily when capabilities are constructed."""

    from .skills import SkillRegistry

    return SkillRegistry()


def _default_sandbox_registry() -> SandboxRegistry:
    """Instantiate an empty sandbox registry lazily when capabilities are constructed."""

    from .context_sandboxes import SandboxRegistry

    return SandboxRegistry()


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
    skill_registry: SkillRegistry = field(default_factory=_default_skill_registry, repr=False)
    sandbox_registry: SandboxRegistry = field(default_factory=_default_sandbox_registry, repr=False)
    storage_registry: StorageRegistry = field(init=False, repr=False, compare=False)

    def __post_init__(self) -> None:
        """Validate capability contracts and freeze repeatable collections."""

        from .storage_registry import StorageRegistry

        _validate_session_store(self.session_store)
        _validate_checkpointer(self.checkpointer)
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
        _validate_credential_provider(self.credential_provider)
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
        _validate_registries(self.skill_registry, self.sandbox_registry)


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
    skill_registry: SkillRegistry = field(default_factory=_default_skill_registry, repr=False)
    sandbox_registry: SandboxRegistry = field(default_factory=_default_sandbox_registry, repr=False)
    skill_learning: SkillLearning | None = field(default=None, repr=False)
    compiled_units: Any | None = field(default=None, repr=False)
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

    def _has_declared_marked_work(self) -> bool:
        """Report whether compiled tools, tasks, or static children opt into durability."""

        from ._scoped_durability import marked_tools

        # Static durable children need scoped durability during startup recovery.
        if self._child_definitions:
            return True
        # Marked tasks carry their opt-in flag on each compiled task definition.
        if any(getattr(getattr(task, "definition", None), "durable", False) for task in self.tasks):
            return True
        root = self.managed_definition if self.managed_definition is not None else self.target
        # Scan the compiled agent or graph tree for @durable.tool declarations only.
        return bool(marked_tools(root))

    def _should_prepare_marked_calls(self) -> bool:
        """Prepare scoped durability at startup only when declared durable work exists."""

        # Whole-run checkpoints own journaling; absent stores are tier 0 and skip durability import.
        if self.checkpointer is not None or self.durability_store is None:
            return False
        from .durability import durability_tier

        if durability_tier(self.durability_store) < 2:
            return False
        # A shared session/durability pool alone must never start background purge loops.
        return self._has_declared_marked_work()

    def _marked_calls(self, *, create: bool = False, _eager: bool = False) -> Any:
        """Share one tool runtime, including tools first encountered at invocation."""

        # Skip creation on read-only probes or when whole-run checkpoints own journaling.
        if create and self._scoped_durability is None and self.checkpointer is None:
            from ._scoped_durability import ScopedDurability
            from .durability import MemoryDurabilityStore

            store = self.durability_store
            # Reuse the configured store only when it is in-memory or already opened for children.
            if store is None and (not self._restart_storage or getattr(self._child_runs, "records", None) is not None):
                store = self._configured_durability
            # Fall back to process-local memory when no persistent durability store was configured.
            if store is None:
                store = MemoryDurabilityStore()
            calls = ScopedDurability(self, store)
            # Start lazily created runtimes immediately when invoked after lifecycle startup.
            if not _eager:
                calls.start()
            object.__setattr__(self, "_scoped_durability", calls)
        return self._scoped_durability

    def __post_init__(self) -> None:
        """Freeze normalized metadata at the compiled framework boundary."""

        from .frameworks.registry import framework_names
        from .lifecycle_coverage import lifecycle_coverage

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
        # Only prepare scoped durability for declared durable work so shared pools stay idle.
        if self._should_prepare_marked_calls():
            self._marked_calls(create=True, _eager=True)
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
        _validate_application_schemas(self.input_schema, self.output_schema)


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

    if value is None:
        return
    from .checkpoint import is_session_authority

    if not is_session_authority(value):
        raise TypeError(
            "session_store must implement SessionStore or be native storage that owns sessions"
        )


def _validate_checkpointer(value: Any) -> None:
    """Validate an optional checkpoint authority lazily when configured."""

    if value is None:
        return
    from .checkpoint import CheckpointAuthority

    _validate_optional_type(value, CheckpointAuthority, field_name="checkpointer")


def _validate_credential_provider(value: Any) -> None:
    """Validate an optional credential provider lazily when configured."""

    if value is None:
        return
    from .credentials import CredentialProvider

    _validate_optional_type(
        value, CredentialProvider, field_name="credential_provider"
    )


def _validate_registries(skill_registry: Any, sandbox_registry: Any) -> None:
    """Validate skill and sandbox registries without top-level subsystem imports."""

    from .context_sandboxes import SandboxRegistry
    from .skills import SkillRegistry

    if not isinstance(skill_registry, SkillRegistry):
        raise TypeError("skill_registry must be SkillRegistry")
    if not isinstance(sandbox_registry, SandboxRegistry):
        raise TypeError("sandbox_registry must be SandboxRegistry")


def _validate_application_schemas(input_schema: Any, output_schema: Any) -> None:
    """Validate optional Pydantic schemas only when declared on the application."""

    if input_schema is None and output_schema is None:
        return
    from .structured import validate_output_schema

    validate_output_schema(
        input_schema, field_name="compiled application input_schema"
    )
    validate_output_schema(
        output_schema, field_name="compiled application output_schema"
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
    # Skip importing AssetStore when neither default nor named asset stores are configured.
    if not stores and legacy is None:
        return MappingProxyType(stores)
    from .assets import AssetStore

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
    # Avoid importing http_routes when the application declares no custom routes.
    if not normalized:
        return ()
    from .http_routes import HTTPRouteExtension

    if any(not isinstance(item, HTTPRouteExtension) for item in normalized):
        raise TypeError("http_routes must contain HTTPRouteExtension values")
    return normalized


def _telemetry_exporter_factories(
    values: Sequence[Any],
) -> tuple[LifecycleListener, ...]:
    """Freeze only discovered telemetry factories for runtime initialization."""

    normalized = tuple(values)
    # Avoid importing lifecycle when no telemetry exporters are configured.
    if not normalized:
        return ()
    from .lifecycle import LifecycleListener

    if any(not isinstance(item, LifecycleListener) for item in normalized):
        raise TypeError("telemetry_exporters must contain LifecycleListener values")
    if any(item.phase != "telemetry_exporter" for item in normalized):
        raise TypeError("telemetry_exporters must contain telemetry_exporter factories")
    return normalized


def _context_capabilities(values: Sequence[Any]) -> tuple[ContextValue, ...]:
    """Freeze typed context resources and reject ambiguous lookup names."""

    normalized = tuple(values)
    # Avoid importing context when no static context values are declared.
    if not normalized:
        return ()
    from .context import ContextValue

    if any(not isinstance(item, ContextValue) for item in normalized):
        raise TypeError("context_values must contain ContextValue values")
    names = [item.name for item in normalized]
    duplicates = sorted({name for name in names if names.count(name) > 1})
    if duplicates:
        raise ValueError("duplicate context resource names: " + ", ".join(duplicates))
    return normalized


def _compiled_extensions(values: Sequence[Any]) -> tuple[Any, ...]:
    """Freeze only compiler-activated extension singletons on the application."""

    normalized = tuple(values)
    # Avoid loading extension runtime modules when no extensions are compiled.
    if not normalized:
        return ()
    from .extensions import ActivatedExtension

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

    normalized = tuple(values)
    # Avoid loading task modules when the application has no background tasks.
    if not normalized:
        return ()
    from .task import CompiledTask

    if any(not isinstance(item, CompiledTask) for item in normalized):
        raise TypeError("tasks must contain CompiledTask values")
    names = tuple(item.name for item in normalized)
    if len(names) != len(set(names)):
        raise ValueError("compiled task names must be unique")
    return normalized


def _compiled_crons(values: Sequence[Any], tasks: Sequence[Any]) -> tuple[Any, ...]:
    """Freeze compiler-created schedules and enforce target ownership."""

    normalized = tuple(values)
    # Avoid loading cron modules (and croniter) when no schedules are compiled.
    if not normalized:
        return ()
    from .cron import CompiledCron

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

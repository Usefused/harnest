"""The compiler: turns an agent folder into a framework-native application.

``compile_application`` imports the authored entrypoint, composes the managed
folders (tools, MCP clients, skills, subagents, extensions) into an
``AgentDefinition`` or ``Graph``, and asks the selected framework adapter to
lower it. ``compile_artifact`` writes the result as an artifact folder: the
copied source, a generated loader (``agent.py``/``__main__.py``) and
``harnest-manifest.json``. The runtime recompiles from that folder at start.
"""

from __future__ import annotations

import hashlib
import importlib.util
import inspect
import json
import warnings
import os
import re
import shutil
import sys
import tempfile
from contextlib import contextmanager, nullcontext
from dataclasses import dataclass, replace
from functools import wraps
from importlib.machinery import ModuleSpec
from pathlib import Path
from types import ModuleType
from typing import TYPE_CHECKING, Any, Callable, Iterator, Mapping, Sequence, TypeVar

if TYPE_CHECKING:
    from ._learning_config import SkillPolicy
    from .compiled_units import CompiledUnits, UnitCompilation
    from .durability import DurabilityStore
    from ._durability_config import RunPolicy
    from .learning import SkillLearning
    from .lifecycle import LifecycleListener

from ._compile_state import (
    _COMPILING as _COMPILING,
    _compile_scope as _compile_scope,
    is_compiling as is_compiling,
)
from .agent import AgentDefinition, _AdvancedAgentDefinition
from .authoring_errors import authoring_guidance, folder_entry_error, inactive_entry_hint
from .application import CompiledApplication
from .checkpoint import (
    CheckpointAuthority,
    HarnestStore,
    checkpoint_metadata,
)
from .compatibility import (
    FrameworkCompatibilityError,
    validate_framework_compatibility,
)
from .cron import CompiledCron, Cron
from .cron import _registration_for as cron_registration_for
from .compile_selection import read_compile_selection, write_compile_report
from .compile_source import compile_source_paths
from .frameworks.base import (
    AdvancedTargetError,
    Capability,
    FrameworkConventionError,
    FrameworkDependencyError,
    UnknownFrameworkError,
)
from .frameworks.registry import DEFAULT_FRAMEWORK, get_framework
from .frameworks.context import current_framework, framework_scope
from .graph import Graph
from .extension_loader import (
    DiscoveredExtensions,
    ExtensionDiscoveryError,
    ExtensionSource,
    discover_extension_sources,
)
from ._library import (
    LibraryConventionError,
    LibraryImportError as AuthoredLibraryImportError,
    authored_library,
)
from .mcp import MCPClient, _mcp_connection_configuration
from .model_hooks import portable_model_extension
from .agent.approval import approval_policy
from .plugin import PluginConventionError, PluginResources, discover_plugins
from .extensions import (
    ActivatedExtension,
    ExtensionImportError,
    ExtensionNamespaceError,
    _format_extension_import_failure,
    _resolve_extension_submodule,
    activate_extensions,
    release_extensions,
)
from .extension_descriptors import (
    EXTENSION_CONTRIBUTION_KINDS,
    EXTENSION_CONTENT_CAPABILITIES,
    ExtensionConventionError,
    ExtensionDescriptor,
    discover_extensions,
    discover_merged_extensions,
    validate_extension_dependencies,
)
from .sandbox import Sandbox
from .sandbox_catalog import (
    SandboxCatalogError, current_sandbox_catalog, independent_sandbox_catalog, resolve_sandbox_assignments,
    sandbox_catalog_scope,
)
from .server_config import (
    SERVER_CONFIG_FILENAME,
    load_compile_server_capabilities,
    project_server_config_yaml,
)
from .skills import (
    FilesystemSkillSource,
    SkillRegistry,
    SkillScope,
    SkillSource,
    SkillValidationError,
    create_skill_tools,
    scoped_skill_sources,
)
from .source_tree import ignored_source_path
from .stored_media_view import VIEW_STORED_FILE, view_tool_for
from .application_layout import ApplicationLayoutError, lifecycle_directory
from .task import CompiledTask, registration_for as task_registration_for

_T = TypeVar("_T")
_IGNORED_FILE_NAMES = {"__init__.py"}
_MAX_METADATA_FILE_BYTES = 16 * 1024 * 1024
_SKILL_TOOL_NAMES = {
    "list_skills",
    "load_skill",
    "load_skill_resource",
    "run_skill_script",
}
_EXTENSION_ENTRIES = frozenset(
    {
        "README.md",
        "extension.yaml",
        "extension.py",
        "pyproject.toml",
        "lifecycle",
        "lib",
        "mcp",
        "skills",
        "subagents",
        "tools",
    }
)
_EXTENSION_PHASE_CAPABILITIES = {
    "authenticate": "lifecycle.http",
    "before_invoke": "lifecycle.agent",
    "after_invoke": "lifecycle.agent",
    "on_event": "lifecycle.agent",
    "on_error": "lifecycle.agent",
    "before_model": "lifecycle.model",
    "after_model": "lifecycle.model",
    "on_model_error": "lifecycle.model",
    "before_tool": "lifecycle.tool",
    "after_tool": "lifecycle.tool",
    "on_tool_error": "lifecycle.tool",
    "http_scope": "lifecycle.http",
    "before_create_session": "lifecycle.session",
    "before_list_sessions": "lifecycle.session",
    "session_created": "lifecycle.session",
    "before_http": "lifecycle.http",
    "after_http": "lifecycle.http",
    "on_http_error": "lifecycle.http",
    "http_agent_principal": "lifecycle.http",
    "before_mcp": "lifecycle.mcp",
    "after_mcp": "lifecycle.mcp",
    "on_mcp_error": "lifecycle.mcp",
    "resource": "context.resources",
    "context": "context.resources",
    "session_store": "storage.sessions",
    "asset_store": "storage.assets",
    "custom_store": "storage.custom",
    "memory_store": "storage.memory",
    "durability_store": "storage.durability",
    "durability_codec": "storage.durability_codec",
    "credential_provider": "context.credentials",
    "skill_source": "lifecycle.skills",
    "http_routes": "http.routes",
    "output_policy": "policy.output",
    "telemetry_exporter": "telemetry.exporter",
    "framework_extension": "framework.extension",
}


class BundleError(RuntimeError):
    """Base error for invalid filesystem agent bundles."""


class BundleConventionError(BundleError):
    """A bundle path does not follow the filesystem convention."""


class BundleImportError(BundleError):
    """A discovered resource module could not be imported."""


class BundleExportError(BundleError):
    """A discovered module does not export its file-stem resource."""


class BundleDuplicateError(BundleError):
    """Two explicit or discovered resources have the same identity."""


class BundleSkillError(BundleError):
    """A discovered progressive skill is invalid or cannot be loaded."""


class BundleEvalError(BundleError):
    """A discovered ADK evaluation file is invalid."""


@dataclass(frozen=True, slots=True)
class EvalSuite:
    """Validated evaluation files associated with one agent folder."""

    eval_sets: tuple[Path, ...]
    config: Path | None = None
    set_configs: tuple[Path, ...] = ()

    def for_set(self, path: Path) -> EvalSuite:
        """Resolve the validated sidecar or shared fallback for one set."""
        config = path.with_name(path.name.removesuffix(".evalset.json") + ".test_config.json")
        return EvalSuite((path,), config if config in self.set_configs else self.config)

    def scoring_groups(self) -> tuple[EvalSuite, ...]:
        """Keep the shared-config batch intact unless individual sets override it."""
        if not self.set_configs:
            return (self,)
        return tuple(self.for_set(path) for path in self.eval_sets)


@dataclass(frozen=True, slots=True)
class _DiscoveredResources:
    """Resources discovered once for a single folder-owned agent scope."""

    tools: tuple[Callable[..., Any], ...]
    subagents: tuple[AgentDefinition | _AdvancedAgentDefinition, ...]
    mcp: tuple[MCPClient, ...]
    sandboxes: Mapping[str, Sandbox]
    skill_directories: tuple[Path, ...]


def compile_agent(
    source: str | Path,
    *,
    entrypoint: str = "agent:root_agent",
    framework: str = DEFAULT_FRAMEWORK,
    mode: str = "managed",
) -> Any:
    """Compile a filesystem definition into its framework-specific target.

    ``source`` may be the agent directory or its ``agent.py`` file. Authored
    modules import the compiler-provided namespace explicitly, for example
    ``from harnest.agent import Agent``. The Harnest compiler/runtime provides
    that namespace; it does not belong in the agent's requirements file.
    """

    return compile_application(
        source, entrypoint=entrypoint, framework=framework, mode=mode
    ).target


def compile_app(
    source: str | Path,
    *,
    entrypoint: str = "agent:root_agent",
    framework: str = DEFAULT_FRAMEWORK,
    mode: str = "managed",
) -> Any:
    """Compile a filesystem definition and return its provider application."""

    compiled = compile_application(
        source, entrypoint=entrypoint, framework=framework, mode=mode
    )
    return compiled.framework_app if compiled.framework_app is not None else compiled.target


def compile_application(
    source: str | Path,
    *,
    entrypoint: str,
    framework: str = DEFAULT_FRAMEWORK,
    mode: str = "managed",
) -> CompiledApplication:
    """Compile one managed definition or advanced framework application."""

    try:
        backend = _lowering_adapter(framework)
    except UnknownFrameworkError as exc:
        raise BundleConventionError(str(exc)) from exc
    if mode not in {"managed", "advanced"}:
        raise BundleConventionError("framework mode must be managed or advanced")
    try:
        compatibility = validate_framework_compatibility(framework)
    except FrameworkCompatibilityError as exc:
        raise BundleImportError(str(exc)) from exc
    anchor = _resolve_compile_anchor(source, entrypoint)
    from .project_lock import verify_framework_lock
    from ._child_config import collect_bindings

    try:
        verify_framework_lock(anchor.parent, compatibility)
    except FrameworkCompatibilityError as exc:
        raise BundleImportError(str(exc)) from exc
    # Both modes must report retired layouts before importing authored code.
    _reject_legacy_plugins_directory(anchor.parent)
    _reject_legacy_evals(anchor.parent)
    _reject_durability_yaml(anchor.parent)
    if mode == "advanced":
        _reject_advanced_plugin_files(anchor.parent, framework)
    extension_descriptors = _discover_extensions(anchor.parent)
    _validate_extension_project_set(anchor.parent, extension_descriptors)
    _validate_extension_layouts(extension_descriptors)
    export_name = entrypoint.partition(":")[2]
    activated_extensions: tuple[ActivatedExtension, ...] = ()
    try:
        with (
            framework_scope(framework),
            collect_bindings(anchor.parent) as bindings,
            _bundle_library(anchor.parent),
            independent_sandbox_catalog(),
        ):
            # Bind loaded compiled units before importing extensions or agent.py so
            # private hook calls and binary lookups work at module import time.
            compiled_units = _load_initial_units(anchor.parent, mode=mode)
            with _optional_bind_active_units(compiled_units):
                # Extensions share the agent interpreter and may import application
                # helpers, so the authored namespace must exist before extension.py.
                activated_extensions = _activate_bundle_extensions(extension_descriptors)
                module, value = _load_export(anchor, export_name)
                if mode == "advanced":
                    return _compile_advanced_application(
                        anchor,
                        module,
                        value,
                        export_name,
                        framework,
                        backend,
                        compatibility,
                        extension_descriptors,
                        activated_extensions,
                    )
                return _compile_managed_application(
                    anchor,
                    module,
                    value,
                    export_name,
                    framework,
                    mode,
                    backend,
                    compatibility,
                    extension_descriptors,
                    activated_extensions,
                    bindings,
                )
    except Exception:
        # A successful compilation transfers this acquisition to the runtime
        # manager; failed compilation has no later owner that could release it.
        if activated_extensions:
            release_extensions(extension_descriptors)
        raise


@contextmanager
def _optional_unit_compilation(bundle_root: Path) -> Iterator[Any | None]:
    """Enter unit_compilation lazily, skipping cleanly when compiled units were pruned."""

    try:
        from .compiled_units import CompiledUnitError, unit_compilation
    except ModuleNotFoundError:
        yield None
        return
    try:
        with unit_compilation(bundle_root) as session:
            yield session
    except CompiledUnitError as exc:
        raise BundleConventionError(str(exc)) from exc


def _optional_bind_active_units(compiled_units: CompiledUnits | None) -> Any:
    """Bind compiled units into ContextVar scope only when compiled units exist."""

    # Skip importing units.py when no compiled units are present (e.g., pruned executables).
    if compiled_units is None:
        return nullcontext()
    from .units import _bind_active_units

    return _bind_active_units(compiled_units)


def _compiled_suffixes() -> frozenset[str]:
    """Return compiled-unit file suffixes, or empty set when compiled units were pruned."""

    try:
        from .compiled_units import compiled_suffixes
    except ModuleNotFoundError:
        return frozenset()
    return frozenset(compiled_suffixes())


@contextmanager
def _bundle_library(bundle_root: Path) -> Iterator[None]:
    """Resolve judge selections before loading authored packages or extensions."""
    from ._eval_components import evaluation_scope

    try:
        with _optional_unit_compilation(bundle_root), evaluation_scope(bundle_root), authored_library(bundle_root):
            yield
    except LibraryConventionError as exc:
        raise BundleConventionError(str(exc)) from exc
    except AuthoredLibraryImportError as exc:
        raise BundleImportError(str(exc)) from exc


def _load_initial_units(bundle_root: Path, *, mode: str) -> CompiledUnits | None:
    """Load compiled units ahead of module imports without shadowing advanced layout checks."""

    # In advanced mode, defer loading when tools/ has entries so the advanced
    # filesystem-resource guard reports the clearer convention error first.
    if mode == "advanced" and _has_public_entries(bundle_root / "tools", kind="tools"):
        return None
    return _compiled_units(bundle_root)


def _activate_bundle_extensions(
    descriptors: Sequence[ExtensionDescriptor],
) -> tuple[ActivatedExtension, ...]:
    """Acquire namespaces whose lifetime transfers to the compiled runtime."""

    try:
        return activate_extensions(descriptors)
    except ExtensionImportError as exc:
        raise BundleImportError(str(exc)) from exc
    except ExtensionNamespaceError as exc:
        raise BundleConventionError(str(exc)) from exc


def _compile_advanced_application(
    anchor: Path,
    module: ModuleType,
    value: Any,
    export_name: str,
    framework: str,
    backend: Any,
    compatibility: Any,
    extension_descriptors: Sequence[ExtensionDescriptor],
    activated_extensions: Sequence[ActivatedExtension],
) -> CompiledApplication:
    """Validate native ownership while retaining Harnest's runtime boundaries."""

    if not isinstance(value, _AdvancedAgentDefinition):
        raise BundleExportError(
            f"advanced agent module {anchor} must export the result of "
            f"Agent.advanced(...) as {export_name!r}; got {type(value).__name__}"
        )
    _reject_extra_exports(
        module,
        anchor,
        export_name,
        kind="advanced application",
        predicate=lambda item: isinstance(item, _AdvancedAgentDefinition),
    )
    _reject_advanced_filesystem_resources(anchor.parent, framework=framework)
    _reject_advanced_package_resources(anchor.parent, extension_descriptors, framework)
    discovered_extensions = _load_extensions(
        anchor.parent,
        framework,
        extension_descriptors,
        mode="advanced",
        agent_name=anchor.parent.name,
    )
    _validate_extension_capabilities(
        extension_descriptors, discovered_extensions.declared_listeners
    )
    try:
        advanced = backend.validate_advanced(
            value, fallback_name=anchor.parent.name
        )
    except FrameworkDependencyError as exc:
        raise BundleImportError(str(exc)) from exc
    except AdvancedTargetError as exc:
        raise BundleExportError(str(exc)) from exc
    credential_extensions = _credential_framework_extensions(
        discovered_extensions.credential_provider,
        discovered_extensions.framework_extensions,
        framework=framework,
    )
    advanced = _attach_advanced_framework_extensions(
        advanced,
        discovered_extensions.framework_extensions,
        framework=framework,
        prepend_extensions=credential_extensions,
    )
    store, provider, recovery = _execution_storage(discovered_extensions, value)
    _learning_policy(anchor.parent, managed_root=False)
    skill_registry = _advanced_skill_registry(
        advanced.name, discovered_extensions.skill_sources
    )
    tasks, crons = _discover_tasks_and_crons(anchor.parent, advanced.name)
    advanced = _prepare_advanced(advanced, framework=framework, provider=provider)
    store = _selected_store(store, provider, tasks, advanced.target)
    work = _work_store(
        tasks, store, discovered_extensions.storage_registry.durability_codec,
        recovery.seconds,
    )
    return CompiledApplication(
        name=advanced.name,
        framework=framework,
        mode="advanced",
        target=advanced.target,
        framework_app=advanced.framework_app,
        kind="advanced",
        bridge=value,
        lifecycle_extensions=discovered_extensions.listeners,
        session_store=discovered_extensions.session_store,
        checkpointer=provider,
        asset_store=discovered_extensions.asset_store,
        asset_stores=discovered_extensions.asset_stores,
        custom_stores=discovered_extensions.storage_registry.custom,
        task_store=work,
        cron_store=work,
        memory_store=discovered_extensions.storage_registry.memory,
        durability_store=store,
        journal_tools=recovery.journal_tools,
        journal_models=recovery.journal_models,
        retention_seconds=recovery.seconds,
        recovery_max_attempts=recovery.max_attempts,
        recovery_lease_seconds=recovery.lease_seconds,
        durability_codec=discovered_extensions.storage_registry.durability_codec,
        credential_provider=discovered_extensions.credential_provider,
        http_routes=discovered_extensions.http_routes,
        output_policy=discovered_extensions.output_policy,
        telemetry_exporters=discovered_extensions.telemetry_exporters,
        checkpoint_metadata=checkpoint_metadata(provider),
        context_values=discovered_extensions.context_values,
        skill_registry=skill_registry,
        tasks=tasks,
        crons=crons,
        extensions=activated_extensions,
        compiled_units=_compiled_units(anchor.parent),
        harnest_version=compatibility.harnest_version,
        framework_distribution=compatibility.distribution,
        framework_version=compatibility.distribution_version,
    )


def _validate_managed_export(anchor: Path, module: ModuleType, export_name: str, value: Any) -> None:
    """Permit named descendants but reject independent competing roots."""
    if not isinstance(value, (AgentDefinition, Graph)):
        raise BundleExportError(
            f"managed agent module {anchor} must export Agent or Graph "
            f"{export_name!r}; got {type(value).__name__}"
        )
    from ._child_definitions import descendants

    nested = descendants(value)
    _reject_extra_exports(
        module,
        anchor,
        export_name,
        kind="managed application",
        predicate=lambda item: isinstance(item, (AgentDefinition, Graph)) and id(item) not in nested,
    )


def _compile_managed_application(
    anchor: Path,
    module: ModuleType,
    value: Any,
    export_name: str,
    framework: str,
    mode: str,
    backend: Any,
    compatibility: Any,
    extension_descriptors: Sequence[ExtensionDescriptor],
    activated_extensions: Sequence[ActivatedExtension],
    bindings: Any,
) -> CompiledApplication:
    """Compose portable resources before lowering once to the selected framework."""

    from ._child_definitions import bind_children

    _validate_managed_export(anchor, module, export_name, value)
    discovered_extensions = _load_extensions(
        anchor.parent,
        framework,
        extension_descriptors,
        mode=mode,
        agent_name=getattr(value, "name", ""),
    )
    _validate_extension_capabilities(
        extension_descriptors, discovered_extensions.declared_listeners
    )
    store, provider, recovery = _execution_storage(discovered_extensions, value)
    learning, sources, portable_extensions = _learning_sources(
        anchor.parent, value, discovered_extensions, store
    )
    model_extension = portable_model_extension(
        portable_extensions, framework=framework, journal=recovery.journal_models
    )
    authored_framework_extensions = discovered_extensions.framework_extensions + (
        (model_extension,) if model_extension is not None else ()
    )
    credential_extensions = _credential_framework_extensions(
        discovered_extensions.credential_provider,
        authored_framework_extensions,
        framework=framework,
    )
    # Credentials bind first so every authored native callback observes the
    # same private invocation authority as tools and subagents.
    framework_extensions = credential_extensions + authored_framework_extensions
    skill_scopes: dict[str, SkillScope] = {}
    if isinstance(value, AgentDefinition):
        definition = _compose_definition(
            anchor,
            value,
            framework=framework,
            extension_descriptors=extension_descriptors,
            skill_sources=sources,
            skill_scopes=skill_scopes,
        )
        sandbox_definition = definition
    else:
        graph = _resolve_graph_resources(
            anchor,
            value,
            framework=framework,
            extension_descriptors=extension_descriptors,
            skill_sources=sources,
            skill_scopes=skill_scopes,
        )
        sandbox_definition = graph

    child_definitions: dict[str, Any] = {}
    lowered = bind_children(sandbox_definition, child_definitions)
    framework_checkpointer = _managed_checkpointer(provider, framework)
    from ._journal import lowering_policy

    with lowering_policy(provider is not None):
        target = backend.lower_managed(
            lowered,
            framework_extensions=framework_extensions,
            checkpointer=framework_checkpointer,
        )

    # Extensions wrap the completed target because capability composition must
    # finish first and remain independent of runtime lifecycle behavior.
    try:
        with lowering_policy(provider is not None):
            framework_app = backend.wrap_managed(
                target, framework_extensions=framework_extensions
            )
    except FrameworkDependencyError as exc:
        raise BundleImportError(str(exc)) from exc
    except AdvancedTargetError as exc:
        raise BundleConventionError(str(exc)) from exc
    application_name = getattr(target, "name", value.name)
    tasks, crons = _discover_tasks_and_crons(anchor.parent, application_name)
    store = _selected_store(
        store, provider, tasks, sandbox_definition, children=bool(child_definitions),
        sessions=discovered_extensions.session_store, learning=learning is not None,
    )
    work = _work_store(
        tasks, store, discovered_extensions.storage_registry.durability_codec,
        recovery.seconds,
    )
    from .context_sandboxes import SandboxRegistry

    # Named sandboxes are runtime capabilities, not additions to model schemas.
    sandbox_registry = SandboxRegistry.from_definition(sandbox_definition, framework)
    return CompiledApplication(
        name=application_name,
        framework=framework,
        mode=mode,
        target=target,
        framework_app=framework_app,
        managed_definition=sandbox_definition,
        _child_definitions=child_definitions,
        _child_bindings=bindings,
        _configured_durability=discovered_extensions.storage_registry.durability,
        framework_extensions=framework_extensions,
        framework_checkpointer=framework_checkpointer,
        kind="agent" if isinstance(value, AgentDefinition) else "graph",
        lifecycle_extensions=portable_extensions,
        session_store=discovered_extensions.session_store,
        checkpointer=provider,
        asset_store=discovered_extensions.asset_store,
        asset_stores=discovered_extensions.asset_stores,
        custom_stores=discovered_extensions.storage_registry.custom,
        task_store=work,
        cron_store=work,
        memory_store=discovered_extensions.storage_registry.memory,
        durability_store=store,
        journal_tools=recovery.journal_tools,
        journal_models=recovery.journal_models,
        retention_seconds=recovery.seconds,
        recovery_max_attempts=recovery.max_attempts,
        recovery_lease_seconds=recovery.lease_seconds,
        durability_codec=discovered_extensions.storage_registry.durability_codec,
        credential_provider=discovered_extensions.credential_provider,
        http_routes=discovered_extensions.http_routes,
        output_policy=discovered_extensions.output_policy,
        telemetry_exporters=discovered_extensions.telemetry_exporters,
        input_schema=(
            definition.input_schema if isinstance(value, AgentDefinition) else None
        ),
        output_schema=(
            definition.output_schema
            if isinstance(value, AgentDefinition)
            else graph.output_schema
        ),
        checkpoint_metadata=checkpoint_metadata(provider),
        context_values=discovered_extensions.context_values,
        skill_learning=learning,
        skill_registry=SkillRegistry(skill_scopes),
        sandbox_registry=sandbox_registry,
        tasks=tasks,
        crons=crons,
        extensions=activated_extensions,
        compiled_units=_compiled_units(anchor.parent),
        harnest_version=compatibility.harnest_version,
        framework_distribution=compatibility.distribution,
        framework_version=compatibility.distribution_version,
    )


def _learning_policy(root: Path, *, managed_root: bool) -> SkillPolicy | None:
    """Require a managed root with an enumerable, governed set of tools."""

    config = root / "config.yaml"
    # Skip importing _learning_config when config.yaml is absent or omits learning.
    if not config.is_symlink():
        if not config.is_file():
            return None
        try:
            if "learning" not in config.read_text(encoding="utf-8", errors="ignore"):
                return None
        except OSError:
            pass
    from ._learning_config import read_skill_policy

    try:
        policy = read_skill_policy(root)
    except ValueError as exc:
        raise BundleConventionError(f"invalid spec.learning in config.yaml: {exc}") from None
    if policy is not None and not managed_root:
        raise BundleConventionError("spec.learning.skills requires a managed root Agent")
    return policy


def _learning_sources(
    root: Path,
    value: AgentDefinition | Graph,
    extensions: DiscoveredExtensions,
    durable: DurabilityStore | None,
) -> tuple[SkillLearning | None, Mapping[str, SkillSource], Sequence[LifecycleListener]]:
    """Register one learned catalog beside existing sources only on explicit opt-in."""

    policy = _learning_policy(root, managed_root=isinstance(value, AgentDefinition))
    sources = extensions.skill_sources
    if policy is None:
        return None, sources, extensions.listeners
    from ._durability_records import DurableRecords
    from ._learning_runtime import LearnedSource, learning_listeners
    from .learning import SkillLearning

    if "learned" in sources:
        raise BundleDuplicateError("skill source 'learned' conflicts with spec.learning.skills")
    if durable is None:
        # Without a configured store, drafts last as long as the process.
        from .durability import MemoryDurabilityStore

        durable = MemoryDurabilityStore()
    records = DurableRecords(durable, codec=extensions.storage_registry.durability_codec)
    learning = SkillLearning(value.name, policy, records)
    listeners = (*extensions.listeners, *learning_listeners())
    return learning, {**sources, "learned": LearnedSource(learning)}, listeners


def _advanced_skill_registry(
    agent_name: str, sources: Mapping[str, SkillSource]
) -> SkillRegistry:
    """Expose dynamic sources to advanced code without mutating its native tools."""

    try:
        return SkillRegistry({agent_name: SkillScope(sources)})
    except (TypeError, ValueError, SkillValidationError) as exc:
        raise BundleSkillError(str(exc)) from exc


def _lowering_adapter(framework: str) -> Any:
    """Select the adapter that lowers this compile's root; tests replace this seam."""

    return get_framework(framework)


def _supports(framework: str, capability: Capability) -> bool:
    """Report one optional capability; unregistered names are rejected elsewhere."""

    try:
        return get_framework(framework).supports(capability)
    except UnknownFrameworkError:
        return False


def _warn_unused_generation_config(root: Any | None, framework: str) -> None:
    """Tell authors when the selected framework ignores generate_content_config."""

    # Advanced roots are native objects; only managed definitions carry the field.
    if root is None or _supports(framework, Capability.GENERATE_CONTENT_CONFIG):
        return
    from .agent_tree import walk_agent_tree

    names = sorted(
        value.name
        for value in walk_agent_tree(root)
        if isinstance(value, AgentDefinition) and value.generate_content_config is not None
    )
    if names:
        display = get_framework(framework).metadata.display_name
        warnings.warn(
            f"{display} does not use generate_content_config; ignoring it on "
            f"{', '.join(repr(name) for name in names)}",
            UserWarning,
            stacklevel=2,
        )


def _framework_rule(call: Callable[..., _T], *args: Any) -> _T:
    """Report a framework ownership rule as a bundle convention error."""

    try:
        return call(*args)
    except FrameworkConventionError as exc:
        raise BundleConventionError(str(exc)) from exc


def _managed_checkpointer(provider: CheckpointAuthority | None, framework: str) -> Any:
    """Adapt Harnest storage only when the framework owns checkpoint calls."""

    if provider is None:
        return None
    # Native wrappers would create a second authority outside managed lowering.
    if not isinstance(provider, HarnestStore):
        raise BundleConventionError(
            "managed agents require a Harnest checkpoint store; framework-specific "
            "storage is an advanced-mode ownership wrapper"
        )
    return get_framework(framework).managed_checkpointer(provider)


def _prepare_advanced(
    advanced: Any, *, framework: str, provider: CheckpointAuthority | None
) -> Any:
    """Prepare the native application and validate its optional checkpoint owner."""
    from ._journal import lowering_policy

    adapter = get_framework(framework)
    with lowering_policy(provider is not None):
        advanced = adapter.prepare_advanced(advanced)
    bound = _framework_rule(adapter.validate_advanced_checkpointer, advanced, provider)
    # Existing adapters validate in place and return None.
    return advanced if bound is None else bound


def _attach_advanced_framework_extensions(
    advanced: Any,
    framework_extensions: Sequence[Any],
    *,
    framework: str,
    prepend_extensions: Sequence[Any] = (),
) -> Any:
    """Attach native extensions only where the framework keeps construction mutable."""

    return _framework_rule(
        get_framework(framework).attach_advanced_extensions,
        advanced,
        framework_extensions,
        prepend_extensions,
    )


def _credential_framework_extensions(
    provider: Any,
    framework_extensions: Sequence[Any],
    *,
    framework: str,
) -> tuple[Any, ...]:
    """Bind private credentials through any framework-specific run surface."""

    return _framework_rule(
        get_framework(framework).credential_extensions, provider, framework_extensions
    )


def _load_extensions(
    bundle_root: Path,
    framework: str,
    extension_descriptors: Sequence[ExtensionDescriptor] = (),
    *,
    mode: str = "managed",
    agent_name: str = "",
) -> Any:
    """Compile explicit lifecycle roots with format-specific capability provenance."""

    from .lifecycle import FrameworkExtensionContext

    directory = lifecycle_directory(bundle_root)
    sources = (
        ExtensionSource(directory, f"root/{directory.name}"),
        *(
            ExtensionSource(
                path,
                extension.contribution_origin(path),
            )
            for extension in extension_descriptors
            for path in extension.contribution_paths("lifecycle")
        ),
    )
    framework_context = FrameworkExtensionContext(
        framework=framework,
        mode=mode,
        agent_name=agent_name or bundle_root.name,
        project_root=bundle_root.resolve(),
    )
    try:
        return discover_extension_sources(
            sources, framework=framework, framework_context=framework_context
        )
    except ExtensionDiscoveryError as exc:
        raise BundleConventionError(str(exc)) from exc


def _artifact_application(
    anchor: Path, entrypoint: str, framework: str, mode: str,
) -> tuple[CompiledApplication, UnitCompilation]:
    """Retain the same unit programs for artifact staging and framework registration."""
    from .compiled_units import CompiledUnitError, unit_compilation

    try:
        with unit_compilation(anchor.parent) as session:
            built = compile_application(anchor, entrypoint=entrypoint, framework=framework, mode=mode)
            return built, session
    except CompiledUnitError as exc:
        raise BundleConventionError(str(exc)) from exc


def compile_artifact(
    source: str | Path,
    output: str | Path,
    *,
    entrypoint: str = "agent:root_agent",
    framework: str = DEFAULT_FRAMEWORK,
    mode: str = "managed",
    cli_enabled: bool = False,
    bundle_selection: bool = True,
) -> dict[str, Any]:
    """Build an artifact; source-run callers bypass compile-only bundle declarations."""

    if not isinstance(cli_enabled, bool):
        raise TypeError("cli_enabled must be a boolean")

    anchor = _resolve_compile_anchor(source, entrypoint)
    source_directory = anchor.parent
    output_directory = Path(output).resolve()
    if output_directory == source_directory:
        raise BundleConventionError(
            "compiled output must not replace the authored agent directory"
        )
    if output_directory.is_symlink():
        raise BundleConventionError(
            f"compiled output cannot be a symlink: {output_directory}"
        )
    try:
        output_relative = output_directory.relative_to(source_directory)
    except ValueError:
        output_relative = None
    if output_relative is not None and (
        len(output_relative.parts) < 2 or output_relative.parts[0] != ".harnest"
    ):
        raise BundleConventionError(
            "output inside an authored agent must be below .harnest/ so it is "
            "excluded from the copied source"
        )

    # Reject conflicting or invalid server settings before importing authored Python.
    server_contents = project_server_config_yaml(source_directory)
    selection = _compile_selection(source_directory, bundle_selection)
    # Mark only offline artifact compilation so DeferredModel and defer_on_compile
    # bypass runtime credentials here while still resolving normally on app startup.
    with _compile_scope():
        built, unit_build = _artifact_application(anchor, entrypoint, framework, mode)
    try:
        # Keep warning-as-error failures inside extension cleanup. The loader
        # recompiles on startup, so emit this warning only when building artifacts.
        _warn_unused_generation_config(built.managed_definition, framework)
        output_directory.parent.mkdir(parents=True, exist_ok=True)
        staging = Path(
            tempfile.mkdtemp(
                prefix=f".{output_directory.name}.tmp-",
                dir=output_directory.parent,
            )
        )
        try:
            _copy_selected_source(source_directory, staging / "source", selection)
            from .compiled_units import copy_built_units

            copy_built_units(source_directory, staging / "source", unit_build)
            _copy_pack_extensions(source_directory, staging / "source")
            # Runtime policy stays mutable beside the launcher; source remains hashed.
            (staging / SERVER_CONFIG_FILENAME).write_text(
                server_contents, encoding="utf-8"
            )
            _write_artifact_loader(staging, entrypoint, framework, mode, source_directory)
            write_compile_report(
                staging,
                selection,
                built.lifecycle_extensions,
                application=built,
                server=load_compile_server_capabilities(
                    staging / SERVER_CONFIG_FILENAME
                ),
            )
            file_records = _artifact_file_records(staging)
            extension_records = _compiled_extension_records(
                built.extensions
            )
            task_records = _compiled_task_records(built.tasks)
            cron_records = _compiled_cron_records(built.crons)
            # Workers ship in Harnest; provider dependencies belong to the project.
            runtime_dependencies: list[str] = []
            interfaces = {"cli": cli_enabled}
            manifest = {
                "apiVersion": "harnest.dev/v1alpha1",
                "kind": "CompiledAgent",
                "name": built.name,
                "entrypoint": "agent:root_agent",
                "sourceEntrypoint": entrypoint,
                "sourceDirectory": "source",
                "harnestVersion": built.harnest_version,
                "framework": {
                    "name": framework,
                    "mode": mode,
                    "distribution": built.framework_distribution,
                    "version": built.framework_version,
                },
                "interfaces": interfaces,
                "checkpoint": dict(built.checkpoint_metadata or {}),
                "extensions": extension_records,
                "tasks": task_records,
                "crons": cron_records,
                "runtimeDependencies": runtime_dependencies,
                "digest": _artifact_digest(
                    file_records,
                    extension_records,
                    task_records,
                    cron_records,
                    runtime_dependencies,
                    interfaces=interfaces,
                ),
                "files": file_records,
            }
            (staging / "harnest-manifest.json").write_text(
                json.dumps(manifest, indent=2, sort_keys=True) + "\n",
                encoding="utf-8",
            )
            _replace_artifact(staging, output_directory)
            return manifest
        finally:
            if staging.exists():
                shutil.rmtree(staging)
    finally:
        _release_compiled_extensions(built.extensions)


def _compile_selection(source: Path, enabled: bool) -> dict[str, Any] | None:
    """Keep regular source runs independent from compile-only bundle declarations."""
    if not enabled:
        return None
    try:
        return read_compile_selection(source)
    except (ValueError, OSError) as exc:
        raise BundleConventionError(str(exc)) from exc


def _compiled_extension_records(
    extensions: Sequence[ActivatedExtension],
) -> list[dict[str, Any]]:
    """Serialize dependency-ordered extension provenance without executable state."""

    return [
        {
            "name": item.descriptor.name,
            "version": item.descriptor.version,
            "digest": item.descriptor.digest,
            "requires": list(item.descriptor.requires),
            "capabilities": list(item.descriptor.capabilities),
            "dependencies": list(item.descriptor.dependencies),
        }
        for item in extensions
    ]


def _compiled_task_records(tasks: Sequence[CompiledTask]) -> list[dict[str, Any]]:
    """Serialize queue policy without executable functions or customer data."""

    return [
        {
            "name": item.name,
            "source": item.source,
            "queue": item.queue,
            "maxRetries": item.max_retries,
        }
        for item in tasks
    ]


def _compiled_cron_records(crons: Sequence[CompiledCron]) -> list[dict[str, Any]]:
    """Serialize schedules without exposing their private static arguments."""

    return [
        {
            "name": item.name,
            "source": item.source,
            "schedule": item.schedule,
            "timezone": item.timezone,
            "task": item.task_name,
        }
        for item in crons
    ]


def _release_compiled_extensions(extensions: Sequence[ActivatedExtension]) -> None:
    """Release the compiler-owned acquisition when no runtime will adopt it."""

    release_extensions(tuple(item.descriptor for item in extensions))


def _copy_selected_source(source: Path, destination: Path, selection: dict[str, Any] | None) -> None:
    """Apply runtime content rules only for compilation, leaving source runs unchanged."""
    included = compile_source_paths(source) if selection is not None else None
    _copy_agent_source(source, destination, included=included)


def _copy_agent_source(source: Path, destination: Path, *, included: frozenset[Path] | None = None) -> None:
    """Copy selected compile content, or the full authored tree for ordinary source runs."""

    destination.mkdir()
    paths = sorted(
        source.rglob("*"),
        key=lambda item: item.relative_to(source).as_posix(),
    )
    for path in paths:
        relative = path.relative_to(source)
        # Managed environments are neither authored source nor capabilities;
        # skip their entire subtree before inspecting ordinary venv symlinks.
        if ignored_source_path(relative):
            continue
        if path.is_symlink():
            raise BundleConventionError(
                f"agent source copied into an artifact cannot contain symlinks: {path}"
            )
        if path.is_dir():
            continue
        if not path.is_file():
            raise BundleConventionError(f"unsupported agent source resource: {path}")
        if path.suffix in {".pyc", ".pyo"}:
            continue
        if included is not None and relative not in included:
            continue
        target = destination / relative
        target.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(path, target)
        # Package-local MCP executables must remain runnable after compilation,
        # but source setuid/setgid and sticky bits must never enter the artifact.
        target.chmod((target.stat().st_mode & 0o666) | (path.stat().st_mode & 0o111))


def _write_artifact_loader(
    directory: Path, source_entrypoint: str, framework: str, mode: str,
    source_directory: Path | None = None,
) -> None:
    """Carry stable installation ownership across fresh immutable source generations."""
    from .agent_plugin_runtime import installation_id
    scope = installation_id(source_directory or directory)
    (directory / "agent.py").write_text(
        '"""Generated Harnest application entrypoint; do not edit."""\n\n'
        "from pathlib import Path\n\n"
        "from harnest.bundle import compile_application\n\n"
        "from harnest.agent_plugin_runtime import plugin_installation\n\n"
        f"with plugin_installation({scope!r}):\n"
        "    application = compile_application(\n"
        '        Path(__file__).parent / "source",\n'
        f"        entrypoint={source_entrypoint!r},\n"
        f"        framework={framework!r},\n"
        f"        mode={mode!r},\n"
        "    )\n"
        "app = application.framework_app or application.target\n"
        "root_agent = application.target\n",
        encoding="utf-8",
    )
    (directory / "__init__.py").write_text(
        '"""Generated Harnest agent package."""\n\n'
        "from .agent import app, application, root_agent\n\n"
        '__all__ = ["application", "app", "root_agent"]\n',
        encoding="utf-8",
    )
    (directory / "__main__.py").write_text(
        '"""Run this compiled agent with ``python <artifact> serve|run``."""\n\n'
        "from pathlib import Path\n\n"
        "import sys\n\n"
        "from harnest.runtime import main\n\n"
        "raise SystemExit(\n"
        "    main([\"--artifact\", str(Path(__file__).parent), *sys.argv[1:]])\n"
        ")\n",
        encoding="utf-8",
    )
    launcher = directory / "harnest-agent"
    launcher.write_text(
        "#!/usr/bin/env python3\n"
        "from pathlib import Path\n"
        "import sys\n"
        "from harnest.runtime import main\n"
        "raise SystemExit(main([\"--artifact\", str(Path(__file__).parent), *sys.argv[1:]]))\n",
        encoding="utf-8",
    )
    launcher.chmod(0o755)


def _artifact_file_records(directory: Path) -> list[dict[str, Any]]:
    """Record deterministic file identity for artifact verification."""

    records = []
    paths = sorted(
        directory.rglob("*"),
        key=lambda item: item.relative_to(directory).as_posix(),
    )
    for path in paths:
        if not path.is_file():
            continue
        if path == directory / SERVER_CONFIG_FILENAME:
            # Deployment may replace server.yaml without changing compiled
            # agent identity; authored policy remains hashed under source/.
            continue
        contents = path.read_bytes()
        records.append(
            {
                "path": path.relative_to(directory).as_posix(),
                "sha256": hashlib.sha256(contents).hexdigest(),
                "size": len(contents),
            }
        )
    return records


def _artifact_digest(
    records: Sequence[dict[str, Any]],
    extensions: Sequence[dict[str, Any]] = (),
    tasks: Sequence[dict[str, Any]] = (),
    crons: Sequence[dict[str, Any]] = (),
    runtime_dependencies: Sequence[str] = (),
    *,
    interfaces: Mapping[str, bool],
) -> str:
    """Bind files, capabilities, and explicit interface policy into one identity."""

    digest = hashlib.sha256()
    for record in records:
        digest.update(record["path"].encode("utf-8"))
        digest.update(b"\0")
        digest.update(record["sha256"].encode("ascii"))
        digest.update(b"\0")
        digest.update(str(record["size"]).encode("ascii"))
        digest.update(b"\n")
    _update_artifact_digest_field(
        digest,
        "interface.cli",
        str(interfaces["cli"]).lower(),
    )
    for extension in extensions:
        # Extension records live in the manifest rather than the file set, so bind
        # their canonical compiler output explicitly to prevent provenance drift.
        _update_artifact_digest_field(digest, "extension.name", extension["name"])
        _update_artifact_digest_field(digest, "extension.version", extension["version"])
        _update_artifact_digest_field(digest, "extension.digest", extension["digest"])
        requires = extension["requires"]
        _update_artifact_digest_field(digest, "extension.requires", str(len(requires)))
        for dependency in requires:
            _update_artifact_digest_field(digest, "extension.require", dependency)
        capabilities = extension["capabilities"]
        _update_artifact_digest_field(
            digest, "extension.capabilities", str(len(capabilities))
        )
        for capability in capabilities:
            _update_artifact_digest_field(digest, "extension.capability", capability)
        dependencies = extension["dependencies"]
        _update_artifact_digest_field(
            digest, "extension.dependencies", str(len(dependencies))
        )
        for requirement in dependencies:
            _update_artifact_digest_field(
                digest, "extension.dependency", requirement
            )
    for task_record in tasks:
        _update_artifact_digest_field(digest, "task.name", task_record["name"])
        _update_artifact_digest_field(digest, "task.source", task_record["source"])
        _update_artifact_digest_field(digest, "task.queue", task_record["queue"])
        _update_artifact_digest_field(
            digest, "task.max_retries", str(task_record["maxRetries"])
        )
    for cron_record in crons:
        _update_artifact_digest_field(digest, "cron.name", cron_record["name"])
        _update_artifact_digest_field(digest, "cron.source", cron_record["source"])
        _update_artifact_digest_field(
            digest, "cron.schedule", cron_record["schedule"]
        )
        _update_artifact_digest_field(
            digest, "cron.timezone", cron_record["timezone"]
        )
        _update_artifact_digest_field(digest, "cron.task", cron_record["task"])
    for requirement in runtime_dependencies:
        _update_artifact_digest_field(digest, "runtime.dependency", requirement)
    return f"sha256:{digest.hexdigest()}"


def _update_artifact_digest_field(digest: Any, label: str, value: str) -> None:
    """Frame one provenance field identically across Python and Go."""

    encoded = value.encode("utf-8")
    digest.update(label.encode("ascii"))
    digest.update(b"\0")
    digest.update(str(len(encoded)).encode("ascii"))
    digest.update(b":")
    digest.update(encoded)
    digest.update(b"\n")


def _replace_artifact(staging: Path, output: Path) -> None:
    """Publish a complete staged artifact without leaving partial output."""

    if not output.exists():
        os.replace(staging, output)
        return
    if not output.is_dir():
        raise BundleConventionError(
            f"compiled output exists and is not a directory: {output}"
        )

    backup = Path(
        tempfile.mkdtemp(prefix=f".{output.name}.old-", dir=output.parent)
    )
    backup.rmdir()
    os.replace(output, backup)
    try:
        os.replace(staging, output)
    except Exception:
        os.replace(backup, output)
        raise
    shutil.rmtree(backup)


def bundle_agent(anchor: str | Path, root: AgentDefinition) -> Any:
    """Discover sibling resources and lower with Harnest's selected framework.

    Pass ``__file__`` from an agent folder's ``agent.py``. Public Python files
    below ``tools/``, ``subagents/``, and ``mcp/`` are imported in
    sorted path order and must export an object named after their file stem.
    Directory-first ``agent-plugins/`` contribute MCP clients and skills without an
    aggregation import.
    """

    if not isinstance(root, AgentDefinition):
        raise TypeError("bundle_agent root must be an AgentDefinition")
    validated_anchor = _validate_anchor(anchor)
    with _bundle_library(validated_anchor.parent), independent_sandbox_catalog():
        definition = _compose_definition(validated_anchor, root)
        return current_framework().lower_agent(
            definition, framework_extensions=(), checkpointer=None
        )


def discover_evals(anchor: str | Path, *, framework: str = DEFAULT_FRAMEWORK) -> EvalSuite:
    """Return validated, sorted eval paths without building the agent.

    ``framework`` selects the evaluation engine whose schemas validate the files.
    """

    return _discover_evals(_validate_anchor(anchor).parent, framework)


def _resolve_compile_anchor(source: str | Path, entrypoint: str) -> Path:
    if not isinstance(entrypoint, str):
        raise TypeError("agent entrypoint must be a module:symbol string")
    module_name, separator, export_name = entrypoint.partition(":")
    if (
        separator != ":"
        or module_name != "agent"
        or not export_name.isidentifier()
    ):
        raise BundleConventionError(
            "filesystem agent entrypoint must use agent:<python_identifier>"
        )

    path = Path(source)
    if path.is_symlink():
        raise BundleConventionError(f"agent source cannot be a symlink: {path}")
    if path.is_dir():
        path = path / "agent.py"
    return _validate_anchor(path)


def _validate_anchor(anchor: str | Path) -> Path:
    path = Path(anchor)
    if path.is_symlink():
        raise BundleConventionError(f"agent bundle anchor cannot be a symlink: {path}")
    path = path.resolve()
    if not path.is_file():
        raise BundleConventionError(f"agent bundle anchor does not exist: {path}")
    if path.name != "agent.py":
        raise BundleConventionError(
            f"agent bundle anchor must be named agent.py, got: {path}"
        )
    return path


def _has_public_entries(directory: Path, *, kind: str) -> bool:
    """Return whether an optional resource directory contains authored content."""

    if directory.is_symlink():
        raise BundleConventionError(f"{kind} directory cannot be a symlink: {directory}")
    if not directory.exists():
        return False
    if not directory.is_dir():
        raise BundleConventionError(f"{kind} path must be a directory: {directory}")
    for path in directory.iterdir():
        if path.is_symlink():
            raise BundleConventionError(f"{kind} resource cannot be a symlink: {path}")
        if _is_ignored(path):
            continue
        if path.is_dir():
            if _has_public_entries(path, kind=kind):
                return True
            continue
        if path.is_file():
            return True
        raise BundleConventionError(f"unsupported {kind} resource: {path}")
    return False


def _reject_advanced_filesystem_resources(bundle_root: Path, *, framework: str) -> None:
    """Advanced applications own wiring, so resources must be explicit."""

    resource_directories = (
        "tools",
        "subagents",
        "mcp",
        "sandbox",
        "skills",
    )
    populated = [
        name
        for name in resource_directories
        if _has_public_entries(bundle_root / name, kind=name)
    ]
    if populated:
        rendered = ", ".join(f"{name}/" for name in populated)
        raise BundleConventionError(
            f"advanced {framework} mode does not compose filesystem resources from: "
            f"{rendered}; wire them into Agent.advanced(...) in agent.py or remove them"
        )


def _reject_advanced_package_resources(
    bundle_root: Path,
    extension_descriptors: Sequence[ExtensionDescriptor],
    framework: str,
) -> None:
    """Allow only Harnest-owned runtime boundaries in advanced mode."""

    agent_plugins = _discover_capability_plugins(bundle_root / "agent-plugins")
    # Advanced mode owns native wiring directly and never auto-composes Agent Plugins.
    if agent_plugins:
        raise BundleConventionError(
            f"advanced {framework} mode does not compose agent-plugins"
        )
    for extension in extension_descriptors:
        populated = tuple(
            kind
            for kind in EXTENSION_CONTENT_CAPABILITIES
            if extension.contribution_paths(kind)
        )
        if populated:
            raise BundleConventionError(
                f"advanced {framework} mode cannot auto-compose extension "
                f"{extension.name!r} content: " + ", ".join(populated)
            )


def _reject_advanced_plugin_files(bundle_root: Path, framework: str) -> None:
    """Preserve the advanced-mode diagnostic for flat files inside agent-plugins/."""

    directory = bundle_root / "agent-plugins"
    # Reject symlinked roots before inspecting entries to prevent boundary escapes.
    if directory.is_symlink():
        raise BundleConventionError(
            f"agent-plugins directory cannot be a symlink: {directory}"
        )
    # Missing optional agent-plugins/ directory is valid in advanced mode.
    if not directory.exists():
        return
    # Regular files cannot occupy the reserved agent-plugins/ folder path.
    if not directory.is_dir():
        raise BundleConventionError(f"agent-plugins path must be a directory: {directory}")
    for path in directory.iterdir():
        # Reject symlinked children without following them.
        if path.is_symlink():
            raise BundleConventionError(
                f"plugin resource cannot be a symlink: {path}"
            )
        # Underscore/dot-prefixed guides and nested package directories are handled elsewhere.
        if _is_ignored(path) or path.is_dir():
            continue
        raise BundleConventionError(
            f"advanced {framework} mode does not compose filesystem resources from: "
            "agent-plugins/; wire them into Agent.advanced(...) in agent.py or remove them"
        )


def _reject_legacy_evals(root: Path) -> None:
    """Direct both compiler and standalone discovery callers to the backed-up move."""
    legacy = root / "evals"
    if legacy.exists() or legacy.is_symlink():
        raise BundleConventionError(
            f"unsupported legacy evals directory {legacy}; "
            "use tests/evals/ (run 'harnest upgrade' from the agent root)"
        )


def _reject_legacy_plugins_directory(bundle_root: Path) -> None:
    """Reject the retired plugins/ folder and direct authors to harnest upgrade."""

    legacy_plugins = bundle_root / "plugins"
    # Fail closed on any existing plugins/ entry (directory, file, or symlink) so legacy
    # packages are never silently ignored after the rename to agent-plugins/.
    if legacy_plugins.exists() or legacy_plugins.is_symlink():
        raise BundleConventionError(
            f"unsupported legacy plugins directory {legacy_plugins}; "
            "use agent-plugins/ (run 'harnest upgrade')"
        )


def _graph_contains_agent(graph: Graph) -> bool:
    return any(
        isinstance(value, AgentDefinition)
        or (isinstance(value, Graph) and _graph_contains_agent(value))
        for value in graph.nodes.values()
    )


def _graph_string_references(graph: Graph) -> set[str]:
    references: set[str] = set()
    for value in graph.nodes.values():
        if isinstance(value, str):
            references.add(value)
        elif isinstance(value, Graph):
            references.update(_graph_string_references(value))
    return references


def _with_sandbox_catalog(function: Callable[..., Any]) -> Callable[..., Any]:
    """Establish the registry before recursively composing agents or graph nodes."""
    @wraps(function)
    def compose(anchor: Path, *args: Any, **kwargs: Any) -> Any:
        """Restore compiler scope even when declaration loading or assignment fails."""
        try:
            with sandbox_catalog_scope(anchor.parent, _discover_sandboxes):
                return function(anchor, *args, **kwargs)
        except SandboxCatalogError as error:
            raise BundleConventionError(str(error)) from None
    return compose


@_with_sandbox_catalog
def _resolve_graph_resources(
    anchor: Path,
    graph: Graph,
    *,
    framework: str,
    extension_descriptors: Sequence[ExtensionDescriptor] = (),
    skill_sources: Mapping[str, SkillSource] | None = None,
    skill_scopes: dict[str, SkillScope] | None = None,
) -> Graph:
    """Resolve string graph nodes from filesystem-discovered tools/subagents."""

    resources = _discover_folder_resources(
        anchor.parent,
        framework,
        is_root=True,
        capability_scope="",
        extension_descriptors=extension_descriptors,
        skill_sources=skill_sources,
        skill_scopes=skill_scopes,
    )
    has_root_agent_node = _graph_contains_agent(graph)
    referenced = _graph_string_references(graph)
    registry, resource_kinds = _graph_resource_registry(resources)
    _validate_graph_resource_consumption(
        graph, resources, resource_kinds, referenced, has_root_agent_node, framework
    )
    return replace(
        graph,
        nodes={
            name: _resolve_graph_node(
                value,
                graph.name,
                registry,
                anchor,
                framework,
                extension_descriptors,
                skill_sources,
                skill_scopes,
            )
            for name, value in graph.nodes.items()
        },
    )


def _graph_resource_registry(
    resources: _DiscoveredResources,
) -> tuple[dict[str, Any], dict[str, str]]:
    registry: dict[str, Any] = {}
    kinds: dict[str, str] = {}
    values = (
        *((value, "tool", _tool_name(value)) for value in resources.tools),
        *((value, "subagent", _subagent_name(value)) for value in resources.subagents),
    )
    for value, kind, name in values:
        if name in registry:
            raise BundleDuplicateError(f"duplicate graph resource {name!r}")
        registry[name] = value
        kinds[name] = kind
    return registry, kinds


def _validate_graph_resource_consumption(
    graph: Graph,
    resources: _DiscoveredResources,
    resource_kinds: dict[str, str],
    referenced: set[str],
    has_root_agent: bool,
    framework: str,
) -> None:
    """Fail when graph structure would leave discovered capabilities unused."""

    ignored = [
        f"{kind} {name!r}"
        for name, kind in resource_kinds.items()
        if name not in referenced
        and not _root_agent_consumes(kind, has_root_agent, framework)
    ]
    if ignored:
        raise BundleConventionError(
            f"graph {graph.name!r} does not consume discovered resources: "
            + ", ".join(sorted(ignored))
            + "; reference them as graph nodes or remove them"
        )
    if has_root_agent:
        return
    _reject_unconsumed_graph_capabilities(graph.name, resources)


def _root_agent_consumes(kind: str, present: bool, framework: str) -> bool:
    """Report whether a managed root agent consumes one resource kind directly."""

    if not present:
        return False
    return kind == "tool" or (
        kind == "subagent"
        and _supports(framework, Capability.ROOT_AGENT_SUBAGENTS)
    )


def _reject_unconsumed_graph_capabilities(
    graph_name: str, resources: _DiscoveredResources
) -> None:
    if resources.mcp:
        detail = "MCP clients"
    elif resources.skill_directories:
        detail = "skills"
    else:
        # Registry entries are definitions, not enabled capabilities. A graph
        # may deliberately leave some or all sandbox declarations unassigned.
        return
    raise BundleConventionError(
        f"graph {graph_name!r} has {detail} but no Agent node in the root graph "
        "to consume them; filesystem subagents use only their own resources"
    )


def _resolve_graph_node(
    value: Any,
    graph_name: str,
    registry: dict[str, Any],
    anchor: Path,
    framework: str,
    extension_descriptors: Sequence[ExtensionDescriptor] = (),
    skill_sources: Mapping[str, SkillSource] | None = None,
    skill_scopes: dict[str, SkillScope] | None = None,
) -> Any:
    if isinstance(value, str):
        try:
            # String nodes retain the folder scope established during discovery;
            # recomposing them here would leak root resources into subagents.
            return registry[value]
        except KeyError as exc:
            raise BundleExportError(
                f"graph {graph_name!r} references unknown filesystem resource {value!r}"
            ) from exc
    if isinstance(value, Graph):
        return replace(
            value,
            nodes={
                name: _resolve_graph_node(
                    node,
                    graph_name,
                    registry,
                    anchor,
                    framework,
                    extension_descriptors,
                    skill_sources,
                    skill_scopes,
                )
                for name, node in value.nodes.items()
            },
        )
    if isinstance(value, AgentDefinition):
        return _compose_definition(
            anchor,
            value,
            framework=framework,
            graph_resource_context=True,
            extension_descriptors=extension_descriptors,
            skill_sources=skill_sources,
            skill_scopes=skill_scopes,
        )
    return value


@_with_sandbox_catalog
def _compose_definition(
    anchor: Path,
    root: AgentDefinition,
    *,
    is_root: bool = True,
    framework: str = DEFAULT_FRAMEWORK,
    graph_resource_context: bool = False,
    capability_scope: str = "",
    extension_descriptors: Sequence[ExtensionDescriptor] = (),
    skill_sources: Mapping[str, SkillSource] | None = None,
    skill_scopes: dict[str, SkillScope] | None = None,
) -> AgentDefinition:
    """Attach only resources owned by this agent's filesystem scope."""

    bundle_root = anchor.parent
    _validate_folder_scope(bundle_root, is_root)
    instruction = _resolve_instruction(bundle_root, root.instruction)
    resources = _discover_folder_resources(
        bundle_root,
        framework,
        is_root=is_root,
        capability_scope=capability_scope,
        extension_descriptors=extension_descriptors if is_root else (),
        skill_sources=skill_sources,
        skill_scopes=skill_scopes,
    )
    tools = _merge_named_sources(
        "tool",
        ("explicit", root.tools),
        ("discovered", resources.tools),
        identity=_tool_name,
    )
    discovered_subagents = _agent_subagents_for_framework(
        resources.subagents, framework, graph_resource_context
    )
    explicit_subagents = tuple(
        _compose_explicit_subagent_skills(
            value,
            skill_sources=skill_sources,
            skill_scopes=skill_scopes,
        )
        for value in root.subagents
    )
    subagents = _merge_named_sources(
        "subagent",
        ("explicit", explicit_subagents),
        ("discovered", discovered_subagents),
        identity=_subagent_name,
    )
    mcp = _merge_mcp_sources(
        ("explicit", root.mcp),
        ("discovered", resources.mcp),
    )
    tools = _attach_skill_tools(
        resources.skill_directories,
        tools,
        agent_name=root.name,
        skill_sources=skill_sources,
        skill_scopes=skill_scopes,
    )
    tools = _attach_view_tool(replace(root, mcp=mcp), tools)
    return replace(
        root,
        instruction=instruction,
        tools=tools,
        subagents=subagents,
        mcp=mcp,
        _sandbox_bindings=resolve_sandbox_assignments(root.name, root.sandboxes),
    )


def _validate_folder_scope(bundle_root: Path, is_root: bool) -> None:
    """Reject retired folder names and enforce root-only resource boundaries."""

    legacy_mcp = bundle_root / "mcp_servers"
    # Fail closed on the removed mcp_servers/ layout.
    if legacy_mcp.exists() or legacy_mcp.is_symlink():
        raise BundleConventionError(
            f"unsupported legacy MCP directory {legacy_mcp}; use mcp/"
        )
    # Fail closed on the retired plugins/ folder at both root and subagent scopes.
    _reject_legacy_plugins_directory(bundle_root)
    # Root scopes own application-wide folders; only nested subagents are restricted below.
    if is_root:
        return
    root_only_resources = (
        ("agent-plugins", "Agent Plugins"),
        ("extensions", "runtime extensions"),
        ("lifecycle", "application lifecycle"),
        ("lib", "authored libraries"),
        ("models", "authored models"),
    )
    for directory, label in root_only_resources:
        path = bundle_root / directory
        if _has_public_entries(path, kind=directory):
            # These hooks affect the whole application, so accepting them below
            # a subagent would create ambiguous lifecycle and ownership order.
            raise BundleConventionError(
                f"{label} are root-only; move {path} to the root agent folder"
            )


def _discover_folder_resources(
    bundle_root: Path,
    framework: str,
    *,
    is_root: bool,
    capability_scope: str,
    extension_descriptors: Sequence[ExtensionDescriptor] = (),
    skill_sources: Mapping[str, SkillSource] | None = None,
    skill_scopes: dict[str, SkillScope] | None = None,
) -> _DiscoveredResources:
    """Compose local and extension resources within one agent's folder scope."""
    tools = _merge_named_sources(
        "tool",
        ("root", _local_tools(bundle_root, is_root)),
        *_extension_tool_sources(extension_descriptors),
        identity=_tool_name,
    )
    if is_root:
        _bind_unit_tools(bundle_root, tools)
    subagents = _merge_named_sources(
        "subagent",
        (
            "root",
            _discover_subagents(
                bundle_root / "subagents",
                framework=framework,
                capability_scope=capability_scope,
                skill_sources=skill_sources,
                skill_scopes=skill_scopes,
            ),
        ),
        *_extension_subagent_sources(
            extension_descriptors,
            framework=framework,
            skill_sources=skill_sources,
            skill_scopes=skill_scopes,
        ),
        identity=_subagent_name,
    )
    discovered_mcp = _discover_mcp(
        bundle_root / "mcp", capability_scope=_mcp_scope(capability_scope)
    )
    # Discover portable Agent Plugins only at the root application folder.
    plugins = _discover_capability_plugins(bundle_root / "agent-plugins") if is_root else ()
    plugin_mcp = _discover_plugin_mcp(plugins)
    extension_mcp = _extension_mcp_sources(extension_descriptors)
    mcp = _merge_mcp_sources(
        ("discovered", discovered_mcp),
        *((f"plugin {plugin.name!r}", clients) for plugin, clients in plugin_mcp),
        *(
            (f"extension {extension.name!r}", clients)
            for extension, clients in extension_mcp
        ),
    )
    sandboxes = current_sandbox_catalog()
    skill_directories = _merge_skill_directories(
        _bundle_skill_directories(bundle_root, plugins),
        *_extension_skill_directories(extension_descriptors),
    )
    _validate_framework_evals(bundle_root, framework)
    return _DiscoveredResources(
        tools=tools,
        subagents=subagents,
        mcp=mcp,
        sandboxes=sandboxes,
        skill_directories=skill_directories,
    )


def _extension_tool_sources(
    extensions: Sequence[ExtensionDescriptor],
) -> tuple[tuple[str, tuple[Callable[..., Any], ...]], ...]:
    """Discover every explicitly projected Extension tool directory."""

    return tuple(
        (f"extension {extension.name!r}", _discover_tools(path))
        for extension in extensions
        for path in extension.contribution_paths("tools")
    )


def _extension_subagent_sources(
    extensions: Sequence[ExtensionDescriptor],
    *,
    framework: str,
    skill_sources: Mapping[str, SkillSource] | None,
    skill_scopes: dict[str, SkillScope] | None,
) -> tuple[tuple[str, tuple[AgentDefinition | _AdvancedAgentDefinition, ...]], ...]:
    """Discover explicitly projected SubAgents with Extension-owned scope."""

    return tuple(
        (
            f"extension {extension.name!r}",
            _discover_subagents(
                path,
                framework=framework,
                capability_scope=f"extension__{extension.name}",
                skill_sources=skill_sources,
                skill_scopes=skill_scopes,
            ),
        )
        for extension in extensions
        for path in extension.contribution_paths("subagents")
    )


def _extension_mcp_sources(
    extensions: Sequence[ExtensionDescriptor],
) -> tuple[tuple[ExtensionDescriptor, tuple[MCPClient, ...]], ...]:
    """Discover explicitly projected MCP clients with stable capability scope."""

    return tuple(
        (
            extension,
            _discover_mcp(
                path,
                capability_scope=f"extension__{extension.name}__mcp",
            ),
        )
        for extension in extensions
        for path in extension.contribution_paths("mcp")
    )


def _extension_skill_directories(
    extensions: Sequence[ExtensionDescriptor],
) -> tuple[tuple[Path, ...], ...]:
    """Discover explicitly projected Extension skill collections."""

    return tuple(
        _skill_directories(path)
        for extension in extensions
        for path in extension.contribution_paths("skills")
    )


def _validate_framework_evals(directory: Path, framework: str) -> None:
    """Validate the shared eval-set contract before either backend is lowered."""

    if _supports(framework, Capability.EVALS):
        _discover_evals(directory, framework)


def _agent_subagents_for_framework(
    discovered: tuple[AgentDefinition | _AdvancedAgentDefinition, ...],
    framework: str,
    graph_resource_context: bool,
) -> tuple[AgentDefinition | _AdvancedAgentDefinition, ...]:
    """Return filesystem subagents consumable by the selected framework shape."""

    # Frameworks whose root agent consumes subagents directly accept them
    # anywhere; the rest only accept subagents inside a graph resource context.
    if _supports(framework, Capability.ROOT_AGENT_SUBAGENTS):
        return discovered
    if discovered and not graph_resource_context:
        rendered = ", ".join(
            f"subagent {_subagent_name(value)!r}" for value in discovered
        )
        raise BundleConventionError(
            "LangGraph Agent definitions cannot consume discovered subagents: "
            f"{rendered}; use a Graph and reference each subagent explicitly"
        )
    # LangGraph requires explicit graph edges rather than implicit delegation.
    return ()


def _agent_sources(
    sources: Mapping[str, SkillSource] | None, agent_name: str,
    tools: tuple[Any, ...] | None = None,
) -> Mapping[str, SkillSource]:
    """Bind discovered tools to the root source and keep it out of child scopes."""

    if sources is None:
        return {}
    source = sources.get("learned")
    # Skip importing _learning_runtime (pruned when learning is disabled) if no learned source exists.
    if source is None:
        return sources
    from ._learning_runtime import LearnedSource
    from .agent_principal import required_permissions

    if not isinstance(source, LearnedSource):
        return sources
    if source.learning.agent != agent_name:
        return {key: item for key, item in sources.items() if key != "learned"}
    if tools is not None:
        # Bind before adding skill catalog tools so they never become workflow steps.
        source.learning._permissions = {
            name: required_permissions(tool) for tool in tools
            if re.fullmatch(r"[a-zA-Z_][a-zA-Z_0-9]{0,63}", name := _tool_name(tool))
        }
    return sources


def _attach_skill_tools(
    skill_directories: Sequence[Path],
    tools: tuple[Any, ...],
    *,
    agent_name: str,
    skill_sources: Mapping[str, SkillSource] | None,
    skill_scopes: dict[str, SkillScope] | None,
) -> tuple[Any, ...]:
    """Attach one shared progressive tool surface regardless of framework."""

    scope = _register_skill_scope(
        agent_name,
        skill_directories,
        skill_sources=_agent_sources(skill_sources, agent_name, tools),
        skill_scopes=skill_scopes,
    )
    if not scope.source_names:
        return tools
    conflicts = sorted({_tool_name(item) for item in tools} & _SKILL_TOOL_NAMES)
    if conflicts:
        raise BundleDuplicateError(
            "tools conflict with Harnest skill tools: "
            + ", ".join(repr(name) for name in conflicts)
        )
    return (*tools, *create_skill_tools(scope))


def _attach_view_tool(
    definition: AgentDefinition, tools: tuple[Any, ...]
) -> tuple[Any, ...]:
    """Let the model reopen stored files, only for agents that have some."""

    view_tool = view_tool_for(definition, tools)
    if view_tool is None:
        return tools
    if VIEW_STORED_FILE in {_tool_name(item) for item in tools}:
        raise BundleDuplicateError(
            f"tool {VIEW_STORED_FILE!r} conflicts with the tool that Harnest adds "
            'for Stored fields; rename it, or use Stored(show="always")'
        )
    return (*tools, view_tool)


def _register_skill_scope(
    agent_name: str,
    skill_directories: Sequence[Path],
    *,
    skill_sources: Mapping[str, SkillSource] | None,
    skill_scopes: dict[str, SkillScope] | None,
) -> SkillScope:
    """Build one scope through SkillSource and retain it for `context.skills`."""

    try:
        filesystem = (
            FilesystemSkillSource(skill_directories)
            if skill_directories
            else None
        )
        scope = scoped_skill_sources(skill_sources or {}, filesystem)
    except (TypeError, ValueError, SkillValidationError) as exc:
        raise BundleSkillError(str(exc)) from exc
    if skill_scopes is None:
        return scope
    existing = skill_scopes.get(agent_name)
    if existing is not None:
        if existing.routing_identity == scope.routing_identity:
            return existing
        raise BundleDuplicateError(f"duplicate skill scope for agent {agent_name!r}")
    skill_scopes[agent_name] = scope
    return scope


def _resolve_instruction(bundle_root: Path, explicit: str | None) -> str:
    path = bundle_root / "instructions.md"
    contents = _read_required_text(path, kind="agent instructions")
    return explicit if explicit is not None else contents


def _read_required_text(path: Path, *, kind: str) -> str:
    if path.is_symlink():
        raise BundleConventionError(f"{kind} cannot be a symlink: {path}")
    if not path.is_file():
        raise BundleConventionError(f"required {kind} file is missing: {path}")
    try:
        size = path.stat().st_size
        if size > _MAX_METADATA_FILE_BYTES:
            raise BundleConventionError(
                f"{kind} file exceeds {_MAX_METADATA_FILE_BYTES} bytes: {path}"
            )
        contents = path.read_text(encoding="utf-8").strip()
    except UnicodeDecodeError as exc:
        raise BundleConventionError(f"{kind} must be UTF-8 text: {path}") from exc
    except OSError as exc:
        raise BundleConventionError(f"unable to read {kind} at {path}: {exc}") from exc
    if not contents:
        raise BundleConventionError(f"{kind} must not be empty: {path}")
    return contents


def _discover_tools(
    directory: Path, *, compiled: bool = False
) -> tuple[Callable[..., Any], ...]:
    """Load strict filename-matched tools in deterministic filesystem order."""

    tools = []
    for path in _resource_files(directory, kind="tools", compiled=compiled):
        name = path.stem
        module, value = _load_export(path, name)
        if not callable(value) or not getattr(value, "__harnest_tool__", False):
            raise BundleExportError(
                f"tool module {path} must export @tool, @client_tool, or @client_input callable "
                f"{name!r}"
            )
        if getattr(value, "__name__", None) != name:
            raise BundleExportError(
                f"tool exported by {path} must be named {name!r}; "
                f"got {getattr(value, '__name__', None)!r}"
            )
        _reject_extra_exports(
            module,
            path,
            name,
            kind="tool",
            predicate=lambda item: callable(item)
            and getattr(item, "__harnest_tool__", False),
        )
        tools.append(value)
    return tuple(tools)


def _discover_tasks(directory: Path, application_name: str) -> tuple[CompiledTask, ...]:
    """Load strict task exports and assign artifact-stable native names."""

    tasks = []
    for path in _resource_files(directory, kind="tasks", compiled=True):
        export_name = path.stem
        module, value = _load_export(path, export_name)
        # Schedules are discovered only in cron/; accepting this here would
        # silently drop the schedule while registering an ordinary task.
        if cron_registration_for(value) is not None:
            raise BundleExportError(f"@cron function {export_name!r} must be defined under cron/")
        definition = task_registration_for(value)
        if definition is None:
            raise BundleExportError(
                f"task module {path} must export @task callable {export_name!r}"
            )
        if getattr(value, "__name__", None) != export_name:
            raise BundleExportError(
                f"task exported by {path} must be named {export_name!r}; "
                f"got {getattr(value, '__name__', None)!r}"
            )
        _reject_extra_exports(
            module,
            path,
            export_name,
            kind="task",
            predicate=lambda item: task_registration_for(item) is not None,
        )
        stable_name = f"harnest.{application_name}.tasks.{export_name}"
        tasks.append(
            CompiledTask(
                name=stable_name,
                source=f"tasks/{path.name}",
                definition=definition,
                authored=value,
            )
        )
    return tuple(tasks)


def _reject_durability_yaml(project: Path) -> None:
    """Report retired configuration before a Python-only compile can lose recovery."""
    from .server_config import _mapping, _read_yaml

    config = project / "config.yaml"
    if not (config.exists() or config.is_symlink()):
        return
    try:
        document = _mapping(_read_yaml(config, max_bytes=None), str(config))
        spec = _mapping(document.get("spec", {}), "spec")
    except ValueError as exc:
        raise BundleConventionError(f"invalid config.yaml: {exc}") from None
    if "durability" in spec:
        from ._durability_config import YAML_MIGRATION

        raise BundleConventionError(YAML_MIGRATION)


def _execution_storage(
    extensions: DiscoveredExtensions, root: Any
) -> tuple[Any, CheckpointAuthority | None, RunPolicy]:
    """Select run recovery from the entrypoint and storage from lifecycle only."""
    from ._durability_config import DEFAULT_POLICY, RunPolicy

    registry = extensions.storage_registry
    store = registry.durability
    if not isinstance(root, RunPolicy):
        return store, None, DEFAULT_POLICY
    if store is None and registry.checkpoints is None:
        from .durability import MemoryDurabilityStore

        store = MemoryDurabilityStore()
    return store, _checkpoint_provider(registry, store, root.seconds), root


def _shared_record_pool(store: Any, sessions: Any) -> bool:
    """Initialize shared pools once, including the tables used to find interrupted children."""
    from ._durability_delegate import DurabilityDelegate

    return (
        store is sessions
        and isinstance(store, DurabilityDelegate)
        and getattr(store, "_survives_restart", True)
    )


def _selected_store(
    store: Any, provider: Any, tasks: Sequence[CompiledTask], root: Any, *,
    children: bool = False, sessions: Any = None, learning: bool = False,
) -> Any:
    """Activate one store for declared work only. A store alone never opts in."""
    if provider is not None and store is not None:
        return store
    if _shared_record_pool(store, sessions):
        return store
    if not children and not _marked_work(tasks, root):
        # Learned skills need the configured store started, but do not replay runs.
        return store if learning else None
    from .durability import MemoryDurabilityStore, durability_tier

    if store is None:
        return MemoryDurabilityStore()
    if durability_tier(store) < 2:
        raise BundleConventionError("Marked recovery requires a tier 2 durability store")
    return store


def _marked_work(tasks: Sequence[CompiledTask], root: Any) -> bool:
    """Report whether any task or tool asks for its own recovery."""
    from ._scoped_durability import marked_tools

    return any(task.definition.durable for task in tasks) or bool(marked_tools(root))


def _checkpoint_provider(registry: Any, store: Any, retention: int) -> CheckpointAuthority | None:
    """Keep native ownership independent from portable storage and session factories."""
    from ._durability_records import DurableRecords
    from .checkpoint import FrameworkStorage, MemoryStore, RecordStore
    from .durability import durability_tier

    if isinstance(registry.checkpoints, FrameworkStorage):
        return registry.checkpoints
    if store is None:
        return None
    if durability_tier(store) < 2:
        warnings.warn("Tier 1 durability cannot recover runs. Checkpoints use memory.", stacklevel=2)
        return MemoryStore()
    records = DurableRecords(store, codec=registry.durability_codec)
    if isinstance(store, HarnestStore):
        # Advanced graphs already hold this exact saver. Keep its identity.
        store._checkpoint_gateway = records
        adapter = store
    else:
        adapter = RecordStore(records)
    adapter._retention = retention
    adapter._checkpoint_ttl = None
    return adapter


def _work_store(
    tasks: Sequence[CompiledTask], store: Any, codec: Any, retention: int = 604800,
) -> Any:
    """Route jobs by their declarations independently of run checkpointing."""

    if not tasks:
        return None
    from ._durability_records import DurableRecords

    marked = [t for t in tasks if t.definition.durable]
    if not marked:
        from ._local_work import LocalWork

        return LocalWork(tasks, retention)
    work = _leased_work(DurableRecords(store, codec=codec), marked, retention)
    if len(marked) == len(tasks):
        return work
    from ._mixed_work import MixedWork

    return MixedWork(work, tasks, retention)


def _leased_work(records: Any, marked: Sequence[CompiledTask], retention: int) -> Any:
    """Check provider capabilities only for jobs that will actually use them."""
    from ._record_work import RecordWork

    if records.tier < 2:
        raise BundleConventionError("Tasks and cron require a tier 2 durability store")
    if records.tier < 3 and any(task.definition.controls.required for task in marked):
        raise BundleConventionError("Task concurrency, rate limits and priority require a tier 3 durability store")
    return RecordWork(records, marked, retention)


def _discover_tasks_and_crons(
    bundle_root: Path, application_name: str
) -> tuple[tuple[CompiledTask, ...], tuple[CompiledCron, ...]]:
    """Bind explicit task imports, then register tasks authored by cron decorators."""

    tasks = _discover_tasks(bundle_root / "tasks", application_name)
    with _compiled_task_imports(bundle_root / "tasks", tasks):
        implicit, crons = _discover_crons(
            bundle_root / "cron", bundle_root, application_name, tasks
        )
    # Decorated cron functions have their own task namespace so a same-named
    # task in tasks/ remains a separate executable with independent policy.
    return _with_compiled_tasks(bundle_root, application_name, tasks + implicit, crons)


def _with_compiled_tasks(
    bundle_root: Path,
    application_name: str,
    tasks: tuple[CompiledTask, ...],
    crons: tuple[CompiledCron, ...],
) -> tuple[tuple[CompiledTask, ...], tuple[CompiledCron, ...]]:
    """Merge compiled tasks and cron jobs into the Python ones under the same names."""

    units = _compiled_units(bundle_root)
    if units is None:
        return tasks, crons
    from .compiled_units import CompiledUnitError

    try:
        compiled_tasks, compiled_crons = units.tasks_and_crons(application_name)
    except CompiledUnitError as exc:
        raise BundleExportError(str(exc)) from exc
    merged = tasks + compiled_tasks
    # Effects name tasks by file stem, so only tasks/ entries are deferrable;
    # cron-owned tasks stay private to their schedule, as with @cron.
    units.bind_tasks(
        {Path(item.source).stem: item.authored for item in merged if item.source.startswith("tasks/")}
    )
    # The engine requires schedules strictly ordered by source path.
    return merged, tuple(sorted(crons + compiled_crons, key=lambda item: item.source))


def _compiled_units(bundle_root: Path) -> CompiledUnits | None:
    """Build or reuse the agent's compiled units with compiler-style errors."""

    try:
        from .compiled_units import CompiledUnitError, load_compiled_units
    except ModuleNotFoundError:
        return None
    try:
        return load_compiled_units(bundle_root)
    except CompiledUnitError as exc:
        raise BundleConventionError(str(exc)) from exc


def _bind_unit_tools(bundle_root: Path, tools: Sequence[Any]) -> None:
    """Let compiled units call the root agent's tools, in any language, by name."""

    units = _compiled_units(bundle_root)
    if units is not None:
        units.bind_tools({_tool_name(item): item for item in tools})


def _local_tools(bundle_root: Path, is_root: bool) -> tuple[Callable[..., Any], ...]:
    """Keep the root's local callables before extensions and skill tools are added."""
    tools = _discover_tools(bundle_root / "tools", compiled=is_root)
    if not is_root:
        return tools
    with _optional_unit_compilation(bundle_root) as session:
        if session is None:
            return tools
        units = session.load()
        session.root_tools = tools + units.tools if units is not None else tools
        return session.root_tools


def _discover_crons(
    directory: Path,
    bundle_root: Path,
    application_name: str,
    tasks: Sequence[CompiledTask],
) -> tuple[tuple[CompiledTask, ...], tuple[CompiledCron, ...]]:
    """Register cron functions and any fixed schedules alongside explicit tasks."""

    crons = []
    implicit = []
    for path in _resource_files(directory, kind="cron", compiled=True):
        export_name = path.stem
        module, value = _load_export(path, export_name)
        definition = cron_registration_for(value)
        if not isinstance(value, Cron) and definition is None:
            raise BundleExportError(
                f"cron module {path} must export Cron or @cron callable {export_name!r}"
            )
        _reject_extra_exports(
            module,
            path,
            export_name,
            kind="cron",
            predicate=lambda item: isinstance(item, Cron) or cron_registration_for(item) is not None,
        )
        if definition is not None:
            target = _compile_cron_task(value, path, application_name)
            implicit.append(target)
            declaration = definition.declaration
        else:
            declaration = value
            target = _resolve_cron_task(value.task, tasks, bundle_root)
        # A dynamic-only target is executable but must not create a static job.
        if declaration is None:
            continue
        crons.append(
            CompiledCron(
                name=f"harnest.{application_name}.cron.{export_name}",
                source=f"cron/{path.name}",
                schedule=declaration.schedule,
                timezone=declaration.timezone,
                task=target,
                arguments=declaration.arguments,
            )
        )
    return tuple(implicit), tuple(crons)


def _compile_cron_task(
    value: Any, path: Path, application_name: str,
) -> CompiledTask:
    """Give filename-matched local cron functions stable queued-task identities."""

    definition = task_registration_for(value)
    if (
        definition is None
        or getattr(value, "__name__", None) != path.stem
        or _callable_source(definition.function) != path.resolve()
    ):
        # An imported alias must not silently register another file's work as
        # a new task or schedule under this file's identity.
        raise BundleExportError(
            f"cron module {path} must define @cron function {path.stem!r} locally"
        )
    return CompiledTask(
        name=f"harnest.{application_name}.tasks.cron.{path.stem}",
        source=f"cron/{path.name}", definition=definition, authored=value,
    )


def _resolve_cron_task(
    value: Any, tasks: Sequence[CompiledTask], bundle_root: Path
) -> CompiledTask:
    """Match identity first and source provenance second across Python imports."""

    exact = [item for item in tasks if item.authored is value]
    if len(exact) == 1:
        return exact[0]
    definition = task_registration_for(value)
    source = _callable_source(definition.function) if definition is not None else None
    matches = [
        item
        for item in tasks
        if source == (bundle_root / item.source).resolve()
        and getattr(value, "__name__", None) == Path(item.source).stem
    ]
    if len(matches) == 1:
        return matches[0]
    raise BundleExportError(
        "cron task must reference exactly one callable exported from the root tasks/ "
        "folder"
    )


def _callable_source(function: Any) -> Path | None:
    """Resolve task provenance without trusting an authored module name."""

    try:
        source = inspect.getsourcefile(function)
    except (TypeError, OSError):
        return None
    return None if source is None else Path(source).resolve()


@contextmanager
def _compiled_task_imports(
    directory: Path, tasks: Sequence[CompiledTask]
) -> Iterator[None]:
    """Expose a bounded ``tasks.<name>`` namespace while loading cron files."""

    if not tasks:
        yield
        return
    previous = {
        name: module
        for name, module in sys.modules.items()
        if name == "tasks" or name.startswith("tasks.")
    }
    package = ModuleType("tasks")
    package.__package__ = "tasks"
    package.__path__ = [str(directory)]
    package.__spec__ = ModuleSpec("tasks", loader=None, is_package=True)
    sys.modules["tasks"] = package
    for compiled in tasks:
        export_name = Path(compiled.source).stem
        module_name = f"tasks.{export_name}"
        module = ModuleType(module_name)
        module.__package__ = "tasks"
        module.__file__ = str((directory / f"{export_name}.py").resolve())
        setattr(module, export_name, compiled.authored)
        setattr(package, export_name, module)
        sys.modules[module_name] = module
    try:
        yield
    finally:
        # The namespace is compiler scaffolding, not a process-global user import.
        for name in tuple(sys.modules):
            if name == "tasks" or name.startswith("tasks."):
                sys.modules.pop(name, None)
        sys.modules.update(previous)


def _discover_subagents(
    directory: Path,
    *,
    framework: str = DEFAULT_FRAMEWORK,
    capability_scope: str = "",
    skill_sources: Mapping[str, SkillSource] | None = None,
    skill_scopes: dict[str, SkillScope] | None = None,
) -> tuple[AgentDefinition | _AdvancedAgentDefinition, ...]:
    """Discover managed and explicitly advanced filesystem subagents."""

    if directory.is_symlink():
        raise BundleConventionError(
            f"subagents directory cannot be a symlink: {directory}"
        )
    if not directory.exists():
        return ()
    if not directory.is_dir():
        raise BundleConventionError(f"subagents path must be a directory: {directory}")

    entries = [
        entry
        for path in directory.iterdir()
        if (entry := _subagent_entry(path)) is not None
    ]
    return _load_subagent_entries(
        entries,
        framework=framework,
        capability_scope=capability_scope,
        skill_sources=skill_sources,
        skill_scopes=skill_scopes,
    )


def _subagent_entry(path: Path) -> tuple[str, Path, bool] | None:
    """Classify a subagent entry and explain how to repair misplaced files."""
    if path.is_symlink():
        raise BundleConventionError(f"subagent resource cannot be a symlink: {path}")
    if _is_ignored(path):
        return None
    if path.is_file():
        if path.suffix != ".py":
            raise BundleConventionError(
                folder_entry_error(
                    f"unexpected file in subagents directory: {path}", path, kind="subagents"
                )
            )
        _validate_resource_name(path.stem, path)
        return path.stem, path, False
    if path.is_dir():
        return _nested_subagent_entry(path)
    raise BundleConventionError(f"unsupported subagent resource: {path}")


def _nested_subagent_entry(path: Path) -> tuple[str, Path, bool]:
    """Resolve flat versus folder-owned subagents without guessing ownership."""

    _validate_resource_name(path.name, path)
    nested_anchor = path / "agent.py"
    if nested_anchor.is_symlink():
        raise BundleConventionError(
            f"nested subagent agent.py cannot be a symlink: {nested_anchor}"
        )
    if not nested_anchor.is_file():
        raise BundleConventionError(
            authoring_guidance(
                f"nested subagent directory must contain agent.py: {path}",
                expected="each active subagent folder has its own agent.py entry file",
                fix=f"Create {nested_anchor} and define the subagent there. " + inactive_entry_hint(path),
            )
        )
    return path.name, nested_anchor, True


def _load_subagent_entries(
    entries: Sequence[tuple[str, Path, bool]],
    *,
    framework: str,
    capability_scope: str,
    skill_sources: Mapping[str, SkillSource] | None = None,
    skill_scopes: dict[str, SkillScope] | None = None,
) -> tuple[AgentDefinition | _AdvancedAgentDefinition, ...]:
    """Load, validate, and compose ordered filesystem subagent exports."""

    agents = []
    seen_exports: dict[str, Path] = {}
    for export_name, path, nested in sorted(entries, key=lambda item: item[0]):
        previous = seen_exports.get(export_name)
        if previous is not None:
            raise BundleDuplicateError(
                f"duplicate subagent export {export_name!r}: {previous} and {path}"
            )
        seen_exports[export_name] = path
        module, value = _load_export(path, export_name)
        if not isinstance(value, (AgentDefinition, _AdvancedAgentDefinition)):
            raise BundleExportError(
                f"subagent module {path} must export Agent or Agent.advanced "
                f"as {export_name!r}; "
                f"got {type(value).__name__}"
            )
        if _subagent_name(value) != export_name:
            raise BundleExportError(
                f"subagent exported by {path} must have name {export_name!r}; "
                f"got {_subagent_name(value)!r}"
            )
        from ._child_definitions import descendants

        nested_ids = descendants(value)
        _reject_extra_exports(
            module,
            path,
            export_name,
            kind="subagent",
            predicate=lambda item: isinstance(
                item, (AgentDefinition, _AdvancedAgentDefinition)
            ) and id(item) not in nested_ids,
        )
        if (
            isinstance(value, AgentDefinition)
            and not nested
            and value.instruction is None
        ):
            raise BundleExportError(
                f"flat subagent {path} must provide instruction explicitly; "
                "use a nested subagent folder to load instructions.md"
            )
        agents.append(
            _compose_subagent_entry(
                path,
                value,
                nested=nested,
                framework=framework,
                capability_scope=_agent_scope(capability_scope, export_name),
                export_name=export_name,
                skill_sources=skill_sources,
                skill_scopes=skill_scopes,
            )
        )
    return tuple(agents)


def _compose_subagent_entry(
    path: Path,
    value: AgentDefinition | _AdvancedAgentDefinition,
    *,
    nested: bool,
    framework: str,
    capability_scope: str,
    export_name: str,
    skill_sources: Mapping[str, SkillSource] | None,
    skill_scopes: dict[str, SkillScope] | None,
) -> AgentDefinition | _AdvancedAgentDefinition:
    """Compose a nested managed export or preserve one flat export."""

    if not nested:
        return _compose_explicit_subagent_skills(
            value,
            skill_sources=skill_sources,
            skill_scopes=skill_scopes,
        )
    # A nested folder promises Harnest-owned resource composition. Advanced
    # targets own native composition, so accepting that shape would silently
    # ignore sibling instructions and capabilities.
    if isinstance(value, _AdvancedAgentDefinition):
        raise BundleExportError(
            f"nested advanced subagent {path.parent} is not supported; "
            f"export Agent.advanced(...) from subagents/{export_name}.py"
        )
    return _compose_definition(
        path,
        value,
        is_root=False,
        framework=framework,
        capability_scope=capability_scope,
        skill_sources=skill_sources,
        skill_scopes=skill_scopes,
    )


def _compose_explicit_subagent_skills(
    value: AgentDefinition | _AdvancedAgentDefinition | Any,
    *,
    skill_sources: Mapping[str, SkillSource] | None,
    skill_scopes: dict[str, SkillScope] | None,
) -> AgentDefinition | _AdvancedAgentDefinition | Any:
    """Give code-owned subagents dynamic sources without claiming folder content."""

    if isinstance(value, _AdvancedAgentDefinition):
        _register_skill_scope(
            _subagent_name(value),
            (),
            skill_sources=_agent_sources(skill_sources, _subagent_name(value)),
            skill_scopes=skill_scopes,
        )
        return value
    if not isinstance(value, AgentDefinition):
        return value
    children = tuple(
        _compose_explicit_subagent_skills(
            child,
            skill_sources=skill_sources,
            skill_scopes=skill_scopes,
        )
        for child in value.subagents
    )
    tools = _attach_skill_tools(
        (),
        tuple(value.tools),
        agent_name=value.name,
        skill_sources=skill_sources,
        skill_scopes=skill_scopes,
    )
    return replace(
        value, tools=_attach_view_tool(value, tools), subagents=children,
        _sandbox_bindings=resolve_sandbox_assignments(value.name, value.sandboxes),
    )


def _discover_capability_plugins(directory: Path) -> tuple[PluginResources, ...]:
    try:
        return discover_plugins(directory)
    except PluginConventionError as exc:
        raise BundleConventionError(str(exc)) from exc


def _pack_extensions_directory(directory: Path) -> Path | None:
    """Resolve active pack-owned extensions unless loading an already-compiled artifact."""
    # Compiled artifacts already embed pack extensions inside source/extensions/.
    if directory.name == "source" and (directory.parent / "harnest-manifest.json").is_file():
        return None
    raw = os.environ.get("HARNEST_PACK_EXTENSIONS", "").strip()
    if not raw:
        return None
    return Path(raw)


def _copy_pack_extensions(source_directory: Path, destination_source: Path) -> None:
    """Embed active pack-owned extensions into compiled artifacts without touching authored repos."""
    pack_dir = _pack_extensions_directory(source_directory)
    if pack_dir is None or not pack_dir.exists():
        return
    extensions = discover_extensions(pack_dir)
    if not extensions:
        return
    target_root = destination_source / "extensions"
    target_root.mkdir(parents=True, exist_ok=True)
    for descriptor in extensions:
        target = target_root / descriptor.name
        if target.exists():
            raise BundleConventionError(
                f"agent extension {descriptor.name!r} conflicts with pack-owned extension"
            )
        shutil.copytree(descriptor.directory, target)


def _discover_extensions(
    directory: Path,
) -> tuple[ExtensionDescriptor, ...]:
    """Resolve canonical and pack-owned extension packages before importing application code."""

    try:
        return discover_merged_extensions(directory, _pack_extensions_directory(directory))
    except (ExtensionConventionError, ApplicationLayoutError) as exc:
        raise BundleConventionError(str(exc)) from exc


def _validate_extension_layouts(
    extensions: Sequence[ExtensionDescriptor],
) -> None:
    """Validate explicit contribution roots and their authority surfaces."""

    for extension in extensions:
        _validate_extension_entries(extension)
        _reject_undeclared_conventional_contributions(extension)
        for kind, capability in EXTENSION_CONTENT_CAPABILITIES.items():
            if extension.contribution_paths(kind):
                _require_extension_capability(
                    extension, capability, f"contributes.{kind}"
                )


def _validate_extension_project_set(
    root: Path, extensions: Sequence[ExtensionDescriptor]
) -> None:
    """Match direct compiler behavior to the CLI's shared dependency policy."""

    try:
        validate_extension_dependencies(root / "pyproject.toml", extensions)
    except ExtensionConventionError as exc:
        raise BundleConventionError(str(exc)) from exc


def _validate_extension_entries(extension: ExtensionDescriptor) -> None:
    """Reject roots that could masquerade as a second agent application."""

    allowed = set(_EXTENSION_ENTRIES)
    allowed.update(
        path.relative_to(extension.directory).parts[0]
        for kind in EXTENSION_CONTRIBUTION_KINDS
        for path in extension.contribution_paths(kind)
    )
    allowed_summary = ", ".join(sorted(allowed))
    for path in sorted(extension.directory.iterdir(), key=lambda item: item.name):
        if path.is_symlink():
            raise BundleConventionError(
                f"extension resource cannot be a symlink: {path}"
            )
        if _is_ignored(path):
            continue
        # List allowed root entries so typos like `libs` vs `lib` or undeclared contribution folders are actionable.
        if path.name not in allowed:
            raise BundleConventionError(
                f"unexpected extension resource: {path} "
                f"(allowed: {allowed_summary}; declare additional content folders under contributes: in extension.yaml)"
            )
        expected_file = path.name in {
            "README.md",
            "extension.yaml",
            "extension.py",
            "pyproject.toml",
        }
        if expected_file != path.is_file():
            expected = "file" if expected_file else "directory"
            raise BundleConventionError(
                f"extension resource must be a {expected}: {path}"
            )


def _reject_undeclared_conventional_contributions(
    extension: ExtensionDescriptor,
) -> None:
    """Turn legacy folder conventions into actionable manifest failures."""

    for kind in EXTENSION_CONTRIBUTION_KINDS:
        conventional = extension.directory / kind
        if not _has_public_entries(
            conventional, kind=f"extension {extension.name} {kind}"
        ):
            continue
        declared = extension.contribution_paths(kind)
        if any(path == conventional or conventional in path.parents for path in declared):
            continue
        raise BundleConventionError(
            f"extension {extension.name!r} must declare {kind!r} under "
            f"contributes.{kind}; Extension content is never inferred from folders"
        )


def _require_extension_capability(
    extension: ExtensionDescriptor, capability: str, source: str
) -> None:
    """Require manifest consent before compiling one privileged contribution."""

    if capability not in extension.capabilities:
        raise BundleConventionError(
            f"extension {extension.name!r} must declare capability "
            f"{capability!r} for {source}"
        )


def _validate_extension_capabilities(
    extensions: Sequence[ExtensionDescriptor], listeners: Sequence[Any]
) -> None:
    """Match every plugin listener to its manifest-declared authority."""

    by_name = {extension.name: extension for extension in extensions}
    for listener in listeners:
        extension = _listener_extension(listener, by_name)
        if extension is None:
            continue
        capability = _EXTENSION_PHASE_CAPABILITIES.get(listener.phase)
        if capability is None:
            raise BundleConventionError(
                f"extension listener {listener.identity} uses unsupported "
                f"phase {listener.phase!r}"
            )
        _require_extension_capability(extension, capability, listener.identity)
        if listener.context_name is not None:
            _require_extension_capability(
                extension, "context.resources", listener.identity
            )


def _listener_extension(
    listener: Any, by_name: Mapping[str, ExtensionDescriptor]
) -> ExtensionDescriptor | None:
    """Resolve compiler-owned listener provenance without trusting callbacks."""

    parts = Path(listener.relative_path).parts
    if len(parts) < 3 or parts[0] != "extensions":
        return None
    return by_name.get(parts[1])


def _discover_plugin_mcp(
    plugins: Sequence[PluginResources],
) -> tuple[tuple[PluginResources, tuple[MCPClient, ...]], ...]:
    """Use only standard portable MCP declarations from Agent Plugins."""

    return tuple((plugin, plugin.mcp_clients) for plugin in plugins)


def _discover_mcp(
    directory: Path, *, capability_scope: str = "mcp"
) -> tuple[MCPClient, ...]:
    clients = []
    for path in _resource_files(directory, kind="mcp"):
        name = path.stem
        module, factory = _load_export(path, "client")
        if not callable(factory):
            raise BundleExportError(
                f"MCP module {path} must export callable client(); "
                f"got {type(factory).__name__}"
            )
        value = _call_mcp_factory(path, factory)
        if not isinstance(value, MCPClient):
            raise BundleExportError(
                f"MCP client() factory in {path} must return MCPClient; "
                f"got {type(value).__name__}"
            )
        value = replace(
            value,
            identity=name,
            capability_id=f"{capability_scope}__{name}",
            approval=approval_policy(factory),
        )
        _reject_extra_exports(
            module,
            path,
            "client",
            kind="MCP client",
            predicate=lambda item: isinstance(item, MCPClient)
            or (
                callable(item)
                and getattr(item, "__module__", None) == module.__name__
            ),
        )
        clients.append(value)
    return tuple(clients)


def _call_mcp_factory(path: Path, factory: Callable[..., Any]) -> Any:
    try:
        signature = inspect.signature(factory)
    except Exception as exc:
        # Exotic callables can execute user code while exposing a signature;
        # redact that boundary for the same reason as factory invocation.
        raise BundleImportError(
            f"MCP client() factory in {path} signature failed with "
            f"{type(exc).__name__}"
        ) from None
    if signature.parameters:
        raise BundleExportError(
            f"MCP client() factory in {path} must accept no arguments and "
            "declare zero parameters"
        )
    try:
        return factory()
    except Exception as exc:
        # Factory exceptions may carry credentials or complete headers, so
        # diagnostics identify the failing boundary without echoing values.
        raise BundleImportError(
            f"MCP client() factory in {path} failed with {type(exc).__name__}"
        ) from None


def _mcp_scope(capability_scope: str) -> str:
    return f"{capability_scope}__mcp" if capability_scope else "mcp"


def _agent_scope(capability_scope: str, name: str) -> str:
    if capability_scope.startswith("agent__"):
        return f"{capability_scope}__{name}"
    return f"agent__{name}"


def _discover_sandboxes(directory: Path) -> Mapping[str, Sandbox]:
    """Discover filename-matched declarations without constructing or granting providers."""
    from .sandbox_assignments import validate_sandbox_name

    files = _resource_files(directory, kind="sandbox")
    declarations = {}
    for path in files:
        try:
            validate_sandbox_name(path.stem)
        except ValueError as error:
            raise BundleConventionError(f"invalid sandbox name at {path}: {error}") from None
        declarations[path.stem] = _load_sandbox_declaration(path)
    return declarations


def _load_sandbox_declaration(path: Path) -> Sandbox:
    """Validate one named declaration and explain how to repair a wrong export."""
    name = path.stem
    module, value = _load_export(path, name)
    if not isinstance(value, Sandbox):
        raise BundleExportError(
            authoring_guidance(
                f"sandbox module {path} must export Sandbox {name!r}; got {type(value).__name__}",
                expected=f"a variable named {name} whose value is a Harnest Sandbox declaration",
                fix=f"Import Sandbox from harnest.sandbox, then assign {name} = "
                f"Sandbox.provider(your_factory). Provider extensions may expose a "
                f"higher-level declaration helper. Add {name!r} to the sandboxes=[...] "
                "list of each agent allowed to use it.",
            )
        )
    _reject_extra_exports(
        module,
        path,
        name,
        kind="sandbox",
        predicate=lambda item: isinstance(item, Sandbox),
    )
    return value


def _bundle_skill_directories(
    bundle_root: Path, plugins: Sequence[PluginResources]
) -> tuple[Path, ...]:
    """Merge direct skills with directory-owned capability plugin skills."""

    resolved = [
        *_skill_directories(bundle_root / "skills"),
        *(path for plugin in plugins for path in plugin.skill_directories),
    ]
    return _merge_skill_directories(resolved)


def _merge_skill_directories(
    *groups: Sequence[Path],
) -> tuple[Path, ...]:
    resolved: list[Path] = []
    by_name: dict[str, Path] = {}
    for path in (path for group in groups for path in group):
        canonical = path.resolve()
        previous = by_name.get(path.name)
        if previous is not None and previous.resolve() != canonical:
            raise BundleDuplicateError(
                f"duplicate skill name {path.name!r}: {previous} and {path}"
            )
        if previous is not None:
            continue
        by_name[path.name] = path
        resolved.append(path)
    return tuple(resolved)


def _skill_directories(directory: Path) -> tuple[Path, ...]:
    """Discover skill folders and explain misplaced top-level files."""
    if directory.is_symlink():
        raise BundleConventionError(f"skills directory cannot be a symlink: {directory}")
    if not directory.exists():
        return ()
    if not directory.is_dir():
        raise BundleConventionError(f"skills path must be a directory: {directory}")

    skill_directories = []
    for path in sorted(directory.iterdir(), key=lambda item: item.name):
        if path.is_symlink():
            raise BundleConventionError(f"skill resource cannot be a symlink: {path}")
        if _is_ignored(path):
            continue
        if not path.is_dir():
            raise BundleConventionError(
                folder_entry_error(f"unexpected resource in skills directory: {path}", path, kind="skills")
            )
        skill_directories.append(path)
    return tuple(skill_directories)


def _discover_evals(root: Path, framework: str) -> EvalSuite:
    """Load evaluation files with actionable guidance for incomplete suites."""
    from ._eval_runner_config import BUILTIN_RUNNER, read_runners

    _reject_legacy_evals(root)
    tests = root / "tests"
    directory = tests / "evals"
    if tests.is_symlink() or directory.is_symlink():
        raise BundleConventionError(f"tests/evals cannot contain linked directories: {directory}")
    if tests.exists() and not tests.is_dir():
        raise BundleConventionError(f"tests path must be a directory: {tests}")
    # Runner selection belongs to the agent even when its datasets live under tests/.
    if any(runner.name == BUILTIN_RUNNER for runner in read_runners(root)):
        return _discover_eval_files(directory, framework)
    # A custom-only runner owns its dataset format and needs no evaluation engine.
    return EvalSuite(())


def _discover_eval_files(directory: Path, framework: str) -> EvalSuite:
    """Validate only the built-in runner’s flat EvalSet and criteria files."""
    if not directory.exists():
        return EvalSuite(())
    if not directory.is_dir():
        raise BundleConventionError(f"evals path must be a directory: {directory}")

    eval_paths, configs = _eval_inputs(directory)
    config_path = configs.get("test_config.json")
    scoped = tuple(path for path in configs.values() if path != config_path)
    if not eval_paths:
        if config_path is not None:
            raise BundleConventionError(
                authoring_guidance(
                    f"evals directory must contain at least one *.evalset.json: {directory}",
                    expected="test_config.json configures an existing evaluation set; it is not a set of test cases",
                    fix="Add an evaluation set such as quality.evalset.json. If evaluations are not ready, "
                    "rename test_config.json to _test_config.json to leave it out of discovery.",
                )
            )
        return EvalSuite(())
    _validate_eval_files(eval_paths, tuple(configs.values()), framework)
    return EvalSuite(tuple(eval_paths), config_path, scoped)


def _eval_inputs(directory: Path) -> tuple[list[Path], dict[str, Path]]:
    """Pair each sidecar with an active eval set so a typo cannot change scoring silently."""
    files = [(path, _eval_file_kind(path)) for path in sorted(directory.iterdir())]
    sets = [path for path, kind in files if kind == "eval"]
    configs = {path.name: path for path, kind in files if kind == "config"}
    allowed = {"test_config.json", *(path.name.removesuffix(".evalset.json") + ".test_config.json" for path in sets)}
    for orphan in sorted(configs.keys() - allowed):
        raise BundleConventionError(f"eval config {orphan} needs a matching *.evalset.json")
    return sets, configs


def _eval_file_kind(path: Path) -> str:
    """Classify evaluation inputs without mistaking notes or nested folders for cases."""
    if path.is_symlink():
        raise BundleConventionError(f"eval resource cannot be a symlink: {path}")
    if _is_ignored(path):
        return "ignored"
    if not path.is_file():
        raise BundleConventionError(
            folder_entry_error(
                f"unexpected resource in evals directory: {path}; evals must use a flat file layout",
                path, kind="tests/evals",
            )
        )
    if path.name == "test_config.json" or path.name.endswith(".test_config.json"):
        return "config"
    if path.name.endswith(".evalset.json"):
        return "eval"
    raise BundleConventionError(
        folder_entry_error(
            f"unexpected eval file {path}; expected *.evalset.json or test_config.json (shared or <set>.test_config.json)", path, kind="tests/evals"
        )
    )


def _eval_file_schemas(framework: str) -> tuple[type[Any], type[Any]]:
    """Return the eval-set and test-config models of the framework's evaluation engine."""

    return get_framework(framework).evaluator().file_schemas()


def _validate_eval_files(eval_paths: Sequence[Path], configs: Sequence[Path], framework: str) -> None:
    """Validate all shared and set-specific configurations during discovery."""
    try:
        EvalSet, EvalConfig = _eval_file_schemas(framework)
    except ImportError as exc:  # pragma: no cover - runtime dependency
        raise BundleImportError(
            "discovered evals require Google ADK 2.x evaluation support"
        ) from exc

    for path in eval_paths:
        _validate_eval_set(path, EvalSet)
    for path in configs:
        _validate_eval_config(path, EvalConfig)


def _validate_eval_set(path: Path, eval_set_class: type[Any]) -> None:
    payload = _read_json_payload(path, kind="eval set")
    try:
        eval_set = eval_set_class.model_validate_json(payload)
    except Exception as exc:
        raise BundleEvalError(
            f"invalid ADK eval set {path}: {type(exc).__name__}: {exc}"
        ) from exc
    expected_id = path.name[: -len(".evalset.json")]
    if eval_set.eval_set_id != expected_id:
        raise BundleEvalError(
            f"eval_set_id in {path} must match filename {expected_id!r}; "
            f"got {eval_set.eval_set_id!r}"
        )
    case_ids = [case.eval_id for case in eval_set.eval_cases]
    duplicates = sorted({name for name in case_ids if case_ids.count(name) > 1})
    if duplicates:
        raise BundleEvalError(f"duplicate eval_id values in {path}: {duplicates!r}")


def _validate_eval_config(path: Path, eval_config_class: type[Any]) -> None:
    payload = _read_json_payload(path, kind="eval config")
    try:
        eval_config_class.model_validate_json(payload)
    except Exception as exc:
        raise BundleEvalError(
            f"invalid ADK eval config {path}: {type(exc).__name__}: {exc}"
        ) from exc


def _read_json_payload(path: Path, *, kind: str) -> str:
    try:
        if path.stat().st_size > _MAX_METADATA_FILE_BYTES:
            raise BundleEvalError(
                f"{kind} exceeds {_MAX_METADATA_FILE_BYTES} bytes: {path}"
            )
        payload = path.read_text(encoding="utf-8")
        json.loads(payload, object_pairs_hook=_reject_duplicate_json_keys)
        return payload
    except UnicodeDecodeError as exc:
        raise BundleEvalError(f"{kind} must be UTF-8 JSON: {path}") from exc
    except BundleEvalError:
        raise
    except (OSError, ValueError) as exc:
        raise BundleEvalError(f"invalid {kind} JSON at {path}: {exc}") from exc


def _reject_duplicate_json_keys(pairs: list[tuple[str, Any]]) -> dict[str, Any]:
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError(f"duplicate JSON key {key!r}")
        result[key] = value
    return result


def _resource_files(
    directory: Path, *, kind: str, compiled: bool = False
) -> tuple[Path, ...]:
    """Validate feature files consistently without silently skipping authoring mistakes."""
    if directory.is_symlink():
        raise BundleConventionError(
            f"{kind} directory cannot be a symlink: {directory}"
        )
    if not directory.exists():
        return ()
    if not directory.is_dir():
        raise BundleConventionError(f"{kind} path must be a directory: {directory}")

    files = []
    for path in directory.iterdir():
        if path.is_symlink():
            raise BundleConventionError(f"{kind} resource cannot be a symlink: {path}")
        if _is_ignored(path) or _compiled_unit_file(path, kind=kind, allowed=compiled):
            continue
        if not path.is_file() or path.suffix != ".py":
            raise BundleConventionError(
                folder_entry_error(f"unexpected resource in {kind} directory: {path}", path, kind=kind)
            )
        _validate_resource_name(path.stem, path)
        files.append(path)
    return tuple(sorted(files, key=lambda item: item.name))


def _compiled_unit_file(path: Path, *, kind: str, allowed: bool) -> bool:
    """Leave compiled unit files to compiled-unit discovery, at the root only."""

    if not path.is_file() or path.suffix not in _compiled_suffixes():
        return False
    if not allowed:
        raise BundleConventionError(
            f"{kind} file {path} is a compiled unit; compiled units are supported only "
            "in the root agent's tools/, tasks/, and cron/ folders"
        )
    return True


def _is_ignored(path: Path) -> bool:
    return (
        path.name in _IGNORED_FILE_NAMES
        or path.name.startswith(".")
        or path.name.startswith("_")
    )


def _validate_resource_name(name: str, path: Path) -> None:
    """Explain the Python naming rule used to connect files to their declarations."""
    if not name.isidentifier():
        raise BundleConventionError(
            authoring_guidance(
                f"resource name must be a valid Python identifier: {path}",
                expected="a name Python can use for a function or variable, without spaces or hyphens and not starting with a digit",
                fix="Use a name such as search_customer.py (or search_customer for a folder), "
                "and update the matching function or variable name inside. " + inactive_entry_hint(path),
            )
        )


def _load_export(path: Path, export_name: str) -> tuple[ModuleType, Any]:
    """Explain a missing export as a missing named Python function or variable."""
    module = _load_module(path)
    if not hasattr(module, export_name):
        raise BundleExportError(
            authoring_guidance(
                f"resource module {path} must export {export_name!r}",
                expected=f"this file defines a top-level function or variable named {export_name!r}; "
                "this is what 'export' means here",
                fix=f"Name the intended declaration {export_name!r}, not just the file. "
                "For example, tools/search.py defines a tool named search; "
                "MCP files define client(), and sandbox/research.py defines research. "
                "Put reusable helper code in lib/ instead of a feature folder.",
            )
        )
    return module, getattr(module, export_name)


def _reject_extra_exports(
    module: ModuleType,
    path: Path,
    expected_name: str,
    *,
    kind: str,
    predicate: Callable[[Any], bool],
) -> None:
    """Reject competing declarations and explain how to split or hide helpers."""
    extras = sorted(
        name
        for name, value in vars(module).items()
        if not name.startswith("_") and name != expected_name and predicate(value)
    )
    if extras:
        rendered = ", ".join(repr(name) for name in extras)
        raise BundleExportError(
            authoring_guidance(
                f"resource module {path} exports additional {kind} resources: {rendered}; use one public resource per file",
                expected=f"only the intended {kind} declaration named {expected_name!r} is discovered from this file",
                fix="Move additional active declarations to their own supported files or folders. "
                "If an additional name is only an imported helper or alias, give that Python name an _ prefix "
                "(for example, _helper). Each sandbox file defines one Sandbox; agents explicitly assign the names they may use.",
            )
        )


def _load_module(path: Path) -> ModuleType:
    """Load an authored or extension-contributed module, preserving package context for extension files."""
    extension_module_name = _resolve_extension_submodule(path)
    digest = hashlib.sha256(str(path).encode("utf-8")).hexdigest()[:16]
    # Use the active extension's package path when available so relative imports (e.g. 'from ..lib import ...') work.
    module_name = extension_module_name or f"_harnest_bundle_{digest}_{path.stem}"
    spec = importlib.util.spec_from_file_location(module_name, path)
    if spec is None or spec.loader is None:
        raise BundleImportError(f"unable to create an import spec for resource: {path}")

    module = importlib.util.module_from_spec(spec)
    sys.modules[module_name] = module
    try:
        spec.loader.exec_module(module)
    except Exception as exc:
        sys.modules.pop(module_name, None)
        # Provide targeted lib/ guidance when a relative-import mistake occurs inside an extension resource.
        if extension_module_name is not None and isinstance(exc, ModuleNotFoundError):
            failure = _format_extension_import_failure(exc, in_entrypoint=False)
            raise BundleImportError(
                f"failed to import resource {path}: {failure}"
            ) from exc
        raise BundleImportError(
            f"failed to import resource {path}: {type(exc).__name__}: {exc}"
        ) from exc
    return module


def _tool_name(value: Any) -> str:
    """Resolve one stable public tool identity or fail before composition."""

    name = getattr(value, "__name__", None)
    if not isinstance(name, str) or not name:
        name = getattr(value, "name", None)
    if not isinstance(name, str) or not name:
        raise BundleDuplicateError(
            f"tool {value!r} has no stable __name__ or name; use a named tool"
        )
    return name


def _subagent_name(value: Any) -> str:
    """Return the stable name used to detect and report subagent conflicts."""

    name = getattr(value, "name", None)
    # Agent.advanced permits an omitted root-facing override, but filesystem
    # subagents still need the native target's name to match their export.
    if (not isinstance(name, str) or not name) and isinstance(
        value, _AdvancedAgentDefinition
    ):
        name = getattr(value.target, "name", None)
    if not isinstance(name, str) or not name:
        raise BundleDuplicateError(
            f"subagent {value!r} has no stable name"
        )
    return name


def _merge_named_sources(
    kind: str,
    *sources: tuple[str, Sequence[_T]],
    identity: Callable[[_T], str],
) -> tuple[_T, ...]:
    merged = []
    seen: dict[str, str] = {}
    for source, values in sources:
        for value in values:
            name = identity(value)
            previous = seen.get(name)
            if previous is not None:
                raise BundleDuplicateError(
                    f"duplicate {kind} {name!r}: {previous} and {source} resources"
                )
            seen[name] = source
            merged.append(value)
    return tuple(merged)


def _merge_mcp_sources(
    *sources: tuple[str, Sequence[MCPClient]],
) -> tuple[MCPClient, ...]:
    merged = []
    origins: dict[tuple[Any, ...], str] = {}
    for source, values in sources:
        for client in values:
            configuration = _mcp_connection_configuration(client)
            previous = origins.get(configuration)
            if previous is not None:
                raise BundleDuplicateError(
                    "duplicate MCP client configuration: "
                    f"{previous} and {source} resources"
                )
            merged.append(client)
            origins[configuration] = source
    return tuple(merged)

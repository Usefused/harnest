"""Typed storage capabilities assembled from distributed lifecycle factories."""

from __future__ import annotations

from dataclasses import dataclass, field
import re
from types import MappingProxyType
from typing import TYPE_CHECKING, Any, Mapping, Protocol, runtime_checkable

if TYPE_CHECKING:
    from ._local_work import LocalWork
    from ._mixed_work import MixedWork
    from ._record_work import RecordWork
    from .assets import AssetStore
    from .checkpoint import CheckpointAuthority, FrameworkStorage
    from .durability import DurabilityCodec, DurabilityStore
    from .memory import MemoryStore
    from .session import SessionStore


_STORAGE_NAME = re.compile(r"^[A-Za-z][A-Za-z0-9._~-]{0,63}$")


@runtime_checkable
class CustomStorage(Protocol):
    """Lifecycle-owned application storage exposed by a stable authored name."""

    async def start(self) -> None:
        """Open the underlying storage resource."""

    async def close(self) -> None:
        """Release the underlying storage resource."""


@dataclass(frozen=True, slots=True)
class StorageRegistry:
    """One normalized storage boundary consumed by compiler and runtime adapters."""

    sessions: SessionStore | FrameworkStorage | None = None
    checkpoints: CheckpointAuthority | None = None
    assets: Mapping[str, AssetStore] = field(default_factory=dict, repr=False)
    custom: Mapping[str, CustomStorage] = field(default_factory=dict, repr=False)
    tasks: RecordWork | LocalWork | MixedWork | None = None
    cron: RecordWork | LocalWork | MixedWork | None = None
    memory: MemoryStore | None = None
    durability: DurabilityStore | None = None
    durability_codec: DurabilityCodec | None = field(default=None, repr=False)

    def __post_init__(self) -> None:
        """Validate contracts and prevent mutation after compilation."""

        _validate_session_storage(self.sessions)
        _validate_checkpoint_storage(self.checkpoints)
        _validate_work_storage(self.tasks, self.cron)
        _validate_memory_storage(self.memory)
        _validate_durability_storage(self.durability_codec, self.durability)
        assets = _validated_assets_mapping(self.assets)
        custom = _validated_mapping(self.custom, CustomStorage, "custom")
        object.__setattr__(self, "assets", MappingProxyType(assets))
        object.__setattr__(self, "custom", MappingProxyType(custom))

    @property
    def default_assets(self) -> AssetStore | None:
        """Return the explicitly named default without choosing by insertion order."""

        return self.assets.get("default")

    def owned_resources(self) -> tuple[Any, ...]:
        """Return each lifecycle-owned object once in deterministic role order."""

        return _unique_by_identity(
            self.sessions,
            self.checkpoints,
            self.tasks,
            self.cron,
            self.memory,
            self.durability,
            _owned_codec(self.durability_codec),
            *self.assets.values(),
            *self.custom.values(),
        )


def _validate_session_storage(value: Any) -> None:
    """Validate an optional session store without eagerly importing checkpoint modules."""

    if value is None:
        return
    from .checkpoint import is_session_authority

    if not is_session_authority(value):
        raise TypeError("sessions must implement SessionStore or own native sessions")


def _validate_checkpoint_storage(value: Any) -> None:
    """Validate an optional checkpoint store lazily when configured."""

    if value is None:
        return
    from .checkpoint import CheckpointAuthority

    _validate_optional(value, CheckpointAuthority, "checkpoints")


def _validate_work_storage(tasks: Any, cron: Any) -> None:
    """Validate optional task and cron stores and enforce shared ownership."""

    # Defer work-store protocol imports until a task or cron backend is configured.
    if tasks is not None or cron is not None:
        from ._local_work import LocalWork
        from ._mixed_work import MixedWork
        from ._record_work import RecordWork

        allowed = (RecordWork, LocalWork, MixedWork)
        _validate_optional(tasks, allowed, "tasks")
        _validate_optional(cron, allowed, "cron")
    if cron is not None and cron is not tasks:
        raise ValueError("task and cron storage must share one provider instance")


def _validate_memory_storage(value: Any) -> None:
    """Validate an optional memory store lazily when configured."""

    if value is None:
        return
    from .memory import MemoryStore

    _validate_optional(value, MemoryStore, "memory")


def _validate_durability_storage(codec: Any, durability: Any) -> None:
    """Validate optional durability codec and store without eager durability imports."""

    if codec is None and durability is None:
        return
    from .durability import DurabilityCodec, DurabilityStore

    _validate_optional(codec, DurabilityCodec, "durability_codec")
    _validate_optional(durability, DurabilityStore, "durability")


def _validated_assets_mapping(values: Mapping[str, Any]) -> dict[str, Any]:
    """Validate named asset stores while skipping AssetStore import when empty."""

    if not isinstance(values, Mapping):
        raise TypeError("assets must be a mapping")
    # Empty asset mappings avoid loading asset policy and media modules on startup.
    if not values:
        return {}
    from .assets import AssetStore

    return _validated_mapping(values, AssetStore, "assets")


def _validated_mapping(
    values: Mapping[str, Any], expected: type[Any], field_name: str
) -> dict[str, Any]:
    """Validate named storage values without coupling names to one backend type."""

    if not isinstance(values, Mapping):
        raise TypeError(f"{field_name} must be a mapping")
    normalized = dict(values)
    for name, value in normalized.items():
        if not isinstance(name, str) or not _STORAGE_NAME.fullmatch(name):
            raise ValueError(f"{field_name} names must be valid storage identifiers")
        if not isinstance(value, expected):
            raise TypeError(f"{field_name}[{name!r}] must implement {expected.__name__}")
    return normalized


def _validate_optional(value: Any, expected: Any, field_name: str) -> None:
    """Validate an optional capability while keeping construction side-effect free."""

    if value is not None and not isinstance(value, expected):
        names = (
            " or ".join(item.__name__ for item in expected)
            if isinstance(expected, tuple)
            else expected.__name__
        )
        raise TypeError(f"{field_name} must implement {names}")


def _owned_codec(codec: Any) -> Any:
    """Start and close a codec only when it owns resources (for example a KMS client)."""

    return codec if isinstance(codec, CustomStorage) else None


def _unique_by_identity(*values: Any) -> tuple[Any, ...]:
    """Deduplicate aliases because one pool can safely fulfil several roles."""

    result: list[Any] = []
    for value in values:
        if value is not None and all(value is not item for item in result):
            result.append(value)
    return tuple(result)


__all__ = ["CustomStorage", "StorageRegistry"]

"""Read ``spec.durability`` from config.yaml and build the store it selects at startup."""

from __future__ import annotations

from collections.abc import Callable, Mapping
import os
from pathlib import Path
import re
from typing import Any, Literal

from pydantic import BaseModel, ConfigDict, Field, model_validator
from typing_extensions import Self

from ._durability_types import Page, Record
from .server_config import _mapping, _read_yaml


_REFERENCE = re.compile(r"^\$\{([A-Za-z_][A-Za-z0-9_]*)\}$")
_FIELDS_BY_STORE = {
    "memory": frozenset(),
    "sqlite": frozenset({"path", "synchronous"}),
    "postgres": frozenset({"url"}),
    "redis": frozenset({"url", "prefix"}),
}
_REQUIRED_BY_STORE = {"postgres": frozenset({"url"}), "redis": frozenset({"url"})}


class ExecutionPolicy(BaseModel):
    """Resolve journal switches and the post-completion retention window."""

    model_config = ConfigDict(extra="forbid", strict=True, hide_input_in_errors=True)
    tools: bool = True
    models: bool = False
    retention: str = Field(default="7d", pattern=r"^[1-9][0-9]{0,7}[smhd]$")

    @property
    def seconds(self) -> int:
        """Use the same wall-clock deadline for all records of a finished execution."""

        return (
            int(self.retention[:-1]) * {"s": 1, "m": 60, "h": 3600, "d": 86400}[self.retention[-1]]
        )


class RecoverySpec(BaseModel):
    """Bound crash retries independently of the selected storage backend."""

    model_config = ConfigDict(extra="forbid", strict=True, hide_input_in_errors=True)
    max_attempts: int = Field(default=3, alias="maxAttempts", ge=0)
    lease_seconds: int = Field(default=30, alias="leaseSeconds", gt=0)


class RuntimePolicy(ExecutionPolicy):
    """Combine independently validated recovery and recording options at compilation."""

    max_attempts: int = 3
    lease_seconds: int = 30


class DurabilitySpec(ExecutionPolicy):
    """Validated ``spec.durability`` section; each store accepts only its own settings."""

    model_config = ConfigDict(extra="forbid", strict=True, hide_input_in_errors=True)
    recovery: RecoverySpec = Field(default_factory=RecoverySpec)
    store: Literal["memory", "sqlite", "postgres", "redis"]
    path: str | None = Field(default=None, min_length=1)
    url: str | None = Field(default=None, min_length=1)
    prefix: str | None = Field(default=None, min_length=1)
    synchronous: Literal["FULL", "NORMAL"] | None = None

    @model_validator(mode="after")
    def validate_store_settings(self) -> Self:
        """Reject settings another store would use, and require connection URLs."""

        given = {
            name
            for name in ("path", "url", "prefix", "synchronous")
            if getattr(self, name) is not None
        }
        unexpected = sorted(given - _FIELDS_BY_STORE[self.store])
        if unexpected:
            raise ValueError(
                f"spec.durability store {self.store!r} does not accept: {', '.join(unexpected)}"
            )
        missing = sorted(_REQUIRED_BY_STORE.get(self.store, frozenset()) - given)
        if missing:
            raise ValueError(f"spec.durability store {self.store!r} requires: {', '.join(missing)}")
        return self


def read_durability_spec(project: Path) -> DurabilitySpec | None:
    """Return the project's durability section, or None when config.yaml has none."""

    config = project / "config.yaml"
    if not (config.exists() or config.is_symlink()):
        return None
    document = _mapping(_read_yaml(config, max_bytes=None), str(config))
    spec = _mapping(document.get("spec", {}), "spec")
    if "durability" not in spec:
        return None
    return DurabilitySpec.model_validate(spec["durability"])


from ._claim_controls import ControlledClaims


class ConfiguredDurabilityStore(ControlledClaims):
    """Build the configured store only when the agent starts.

    Compiling never needs production settings: ``${NAME}`` references and the
    default SQLite location are resolved in ``start``, in the serving process.
    """

    def __init__(
        self,
        spec: DurabilitySpec,
        *,
        agent_name: str,
        environ: Mapping[str, str] | None = None,
    ) -> None:
        """Keep the validated spec; nothing is resolved or opened yet."""

        self._spec = spec
        self._agent_name = agent_name
        self._environ = environ
        self._store: Any = None

    @property
    def spec(self) -> DurabilitySpec:
        """Return the configuration this store was built from."""

        return self._spec

    async def start(self) -> None:
        """Resolve settings, create the selected store and start it."""

        if self._store is None:
            self._store = build_store(
                self._spec,
                agent_name=self._agent_name,
                environ=os.environ if self._environ is None else self._environ,
            )
        await self._store.start()

    async def close(self) -> None:
        """Close the selected store, if it was started."""

        store, self._store = self._store, None
        if store is not None:
            await store.close()

    async def get_record(self, kind: str, key: str) -> Record | None:
        """Delegate to the selected store."""

        return await self._started().get_record(kind, key)

    async def _read_records(self, kind: str, keys: list[str]) -> list[Record | None]:
        """Preserve the built-in provider's batched query path."""

        store = self._started()
        read = getattr(store, "_read_records", None)
        if read is not None:
            return await read(kind, keys)
        return [await store.get_record(kind, key) for key in keys]

    async def put_record(self, kind: str, key: str, value: Any, **options: Any) -> Record | None:
        """Delegate to the selected store."""

        return await self._started().put_record(kind, key, value, **options)

    async def delete_record(
        self, kind: str, key: str, *, expected_version: int | None = None
    ) -> bool:
        """Delegate to the selected store."""

        return await self._started().delete_record(kind, key, expected_version=expected_version)

    async def list_records(
        self, kind: str, prefix: str, *, limit: int, cursor: str | None = None
    ) -> Page:
        """Delegate to the selected store."""

        return await self._started().list_records(kind, prefix, limit=limit, cursor=cursor)

    async def claim_due_records(
        self, kind: str, *, now: float, lease_seconds: float, limit: int
    ) -> tuple[Record, ...]:
        """Delegate to the selected store."""

        return await self._started().claim_due_records(
            kind, now=now, lease_seconds=lease_seconds, limit=limit
        )

    async def renew_record_lease(
        self, kind: str, key: str, *, lease_token: str, now: float, lease_seconds: float
    ) -> Record | None:
        """Delegate to the selected store."""

        return await self._started().renew_record_lease(
            kind, key, lease_token=lease_token, now=now, lease_seconds=lease_seconds
        )

    async def purge_expired_records(self, *, now: float, limit: int) -> int:
        """Delegate to the selected store."""

        return await self._started().purge_expired_records(now=now, limit=limit)

    def _started(self) -> Any:
        """Reject use before start."""

        if self._store is None:
            raise RuntimeError("the configured durability store is not started")
        return self._store


def build_store(spec: DurabilitySpec, *, agent_name: str, environ: Mapping[str, str]) -> Any:
    """Create the selected built-in store from resolved settings."""

    builders: dict[str, Callable[[], Any]] = {
        "memory": lambda: _memory(),
        "sqlite": lambda: _sqlite(spec, agent_name, environ),
        "postgres": lambda: _postgres(spec, environ),
        "redis": lambda: _redis(spec, environ),
    }
    return builders[spec.store]()


def default_sqlite_path(agent_name: str, environ: Mapping[str, str]) -> Path:
    """Place per-agent databases under the Harnest data directory, outside the artifact.

    ``HARNEST_DATA_DIR`` wins; otherwise ``$XDG_DATA_HOME/harnest`` or
    ``~/.local/share/harnest``. Artifacts are rebuilt on every compile, so a
    database inside one would be lost.
    """

    configured = environ.get("HARNEST_DATA_DIR")
    if configured:
        base = Path(configured)
    else:
        base = Path(environ.get("XDG_DATA_HOME") or Path.home() / ".local" / "share") / "harnest"
    return base.expanduser().absolute() / "durability" / f"{agent_name}.db"


def resolve_reference(value: str, environ: Mapping[str, str], *, field: str) -> str:
    """Resolve an exact ``${NAME}`` reference; errors name the variable, never its value."""

    match = _REFERENCE.fullmatch(value)
    if match is None:
        if "${" in value:
            raise ValueError(f"spec.durability.{field} supports only an exact ${{NAME}} reference")
        return value
    resolved = environ.get(match.group(1))
    if not resolved:
        raise ValueError(
            f"spec.durability.{field} references unset environment variable {match.group(1)}"
        )
    return resolved


def _memory() -> Any:
    """In-process store; records are lost when the process exits."""

    from .durability_store_memory import MemoryDurabilityStore

    return MemoryDurabilityStore()


def _sqlite(spec: DurabilitySpec, agent_name: str, environ: Mapping[str, str]) -> Any:
    """SQLite file at an absolute path, creating its directory privately."""

    from .durability_store_sqlite import SQLiteDurabilityStore

    if spec.path is None:
        path = default_sqlite_path(agent_name, environ)
    else:
        path = Path(resolve_reference(spec.path, environ, field="path")).expanduser()
    if not path.is_absolute():
        raise ValueError(
            "spec.durability.path must be absolute (or omitted): agents run from a rebuilt copy, "
            "so relative paths would move between compiles"
        )
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    return SQLiteDurabilityStore(path, synchronous=spec.synchronous or "FULL")


def _postgres(spec: DurabilitySpec, environ: Mapping[str, str]) -> Any:
    """PostgreSQL store from a resolved connection URL."""

    from .durability_store_postgres import PostgresDurabilityStore

    return PostgresDurabilityStore(resolve_reference(spec.url or "", environ, field="url"))


def _redis(spec: DurabilitySpec, environ: Mapping[str, str]) -> Any:
    """Redis store from a resolved URL and optional key prefix."""

    from .durability_store_redis import RedisDurabilityStore

    url = resolve_reference(spec.url or "", environ, field="url")
    prefix = resolve_reference(spec.prefix, environ, field="prefix") if spec.prefix else "harnest"
    return RedisDurabilityStore(url, prefix=prefix)


__all__ = [
    "ConfiguredDurabilityStore",
    "DurabilitySpec",
    "build_store",
    "default_sqlite_path",
    "read_durability_spec",
    "resolve_reference",
]

"""Invocation-scoped application data kept outside framework session state."""

from __future__ import annotations

from collections.abc import Iterator, Mapping
from contextlib import asynccontextmanager, contextmanager, nullcontext
from contextvars import ContextVar
from dataclasses import dataclass, field
from types import MappingProxyType
from typing import Any, AsyncIterator

from ._json import json_value
from . import context
from .context import ContextUnavailableError
from .logging import get_logger
from .session import SessionLease
from .session import SessionStore
from .session import _PRIVATE_SESSION_APPLICATION_KEYS


_AUDIT = get_logger("session.audit")
_MISSING = object()


class SessionDataError(RuntimeError):
    """Raised when application session data violates its scoped contract."""


@dataclass(slots=True)
class _SessionLifetime:
    """Revoke facades copied into child tasks when the invocation completes."""

    active: bool = True


@dataclass(frozen=True, slots=True)
class _SessionBinding:
    lease: SessionLease = field(repr=False)
    store: SessionStore | None = field(repr=False, compare=False)
    framework: str
    invocation_id: str | None
    trigger: str
    lifetime: _SessionLifetime = field(repr=False, compare=False)


@dataclass(frozen=True, slots=True)
class SessionContext:
    """Provide JSON-safe access to the current session's application-data lane."""

    _binding: _SessionBinding = field(repr=False)
    _path: tuple[str, ...] = field(default=(), repr=False)

    async def get(self, key: str, default: Any = None) -> Any:
        """Return a detached value without exposing mutable store-owned state."""

        _require_key(key)
        _require_public_key(key)
        container = self._container(create=False)
        if container is None or key not in container:
            return json_value(default)
        return json_value(container[key])

    async def set(self, key: str, value: Any) -> None:
        """Persist one value without projecting it into framework model state."""

        _require_key(key)
        _require_public_key(key)
        normalized = json_value(value)
        document = self._document()
        self._container(document=document, create=True)[key] = normalized
        await self._commit(document, "set")

    async def update(self, values: Mapping[str, Any]) -> None:
        """Persist a bounded mapping in one lease-owned write."""

        normalized = _application_mapping(values)
        _require_public_keys(normalized)
        if not normalized:
            return
        document = self._document()
        self._container(document=document, create=True).update(normalized)
        await self._commit(document, "update")

    async def delete(self, key: str) -> bool:
        """Delete one value and report whether the current namespace contained it."""

        _require_key(key)
        _require_public_key(key)
        document = self._document()
        container = self._container(document=document, create=False)
        if container is None or key not in container:
            return False
        container.pop(key)
        await self._commit(document, "delete")
        return True

    def namespace(self, name: str) -> "SessionContext":
        """Return a nested view so teams and plugins can avoid key collisions."""

        _require_key(name)
        _require_public_key(name)
        self._require_active()
        return SessionContext(self._binding, (*self._path, name))

    async def get_server(self, key: str, default: Any = None) -> Any:
        """Read one detached value from the client-hidden server_state lane."""

        _require_key(key)
        container = self._server_container(create=False)
        # Return a detached copy of default when the key or namespace is absent.
        if container is None or key not in container:
            return json_value(default)
        return json_value(container[key])

    async def set_server(self, key: str, value: Any) -> None:
        """Persist one trusted server_state key without exposing it to clients."""

        _require_key(key)
        normalized = json_value(value)
        document = self._server_document()
        container = self._server_container(document=document, create=True)
        assert container is not None
        container[key] = normalized
        await self._commit_server(document, "set")

    async def delete_server(self, key: str) -> bool:
        """Remove one key from server_state and report whether it existed."""

        _require_key(key)
        document = self._server_document()
        container = self._server_container(document=document, create=False)
        # Avoid an unnecessary lease write when the target key does not exist.
        if container is None or key not in container:
            return False
        container.pop(key)
        await self._commit_server(document, "delete")
        return True

    async def server_snapshot(self) -> Mapping[str, Any]:
        """Return a read-only detached snapshot of the active server_state scope."""

        container = self._server_container(create=False)
        # Return an empty read-only mapping when the namespace has no server_state entries.
        if container is None:
            return MappingProxyType({})
        return MappingProxyType(json_value(container))

    def _document(self) -> dict[str, Any]:
        """Copy the latest leased document before applying an isolated mutation."""

        self._require_active()
        value = json_value(self._binding.lease.record.application_data)
        if not isinstance(value, dict):  # pragma: no cover - stores own this invariant
            raise SessionDataError("session application data must be an object")
        return value

    def _server_document(self) -> dict[str, Any]:
        """Copy the latest leased server_state mapping before an isolated mutation."""

        self._require_active()
        value = json_value(dict(self._binding.lease.record.server_state))
        if not isinstance(value, dict):  # pragma: no cover - stores own this invariant
            raise SessionDataError("session server state must be an object")
        return value

    def _container(
        self,
        *,
        document: dict[str, Any] | None = None,
        create: bool,
    ) -> dict[str, Any] | None:
        """Resolve a namespace while rejecting scalar/container collisions."""

        current = self._document() if document is None else document
        return _resolve_namespace(current, self._path, create=create)

    def _server_container(
        self,
        *,
        document: dict[str, Any] | None = None,
        create: bool,
    ) -> dict[str, Any] | None:
        """Resolve a namespace inside server_state while rejecting scalar collisions."""

        current = self._server_document() if document is None else document
        return _resolve_namespace(current, self._path, create=create)

    async def _commit(self, document: Mapping[str, Any], operation: str) -> None:
        """Audit the same trace after commit or when its attempted write fails."""

        self._require_active()
        try:
            await self._binding.lease.replace_application_data(document)
        except Exception:
            self._audit("application_data", operation, "failed")
            raise
        self._audit("application_data", operation, "committed")

    async def _commit_server(self, document: Mapping[str, Any], operation: str) -> None:
        """Commit trusted server_state through the held lease and emit payload-free audit."""

        self._require_active()
        replacer = getattr(self._binding.lease, "replace_server_state", None)
        # Fail closed if a custom SessionLease does not support server_state writes.
        if not callable(replacer):
            raise SessionDataError(
                "session store lease does not support server_state mutations"
            )
        try:
            await replacer(document)
        except Exception:
            self._audit("server_state", operation, "failed")
            raise
        self._audit("server_state", operation, "committed")

    def _audit(self, lane: str, operation: str, outcome: str) -> None:
        """Emit only low-cardinality mutation facts; OTEL carries correlation."""

        event = f"session.{lane}.{operation}"
        _AUDIT.info(
            event,
            operation=event,
            trigger=self._binding.trigger,
            outcome=outcome,
            framework=self._binding.framework,
        )

    def _require_active(self) -> None:
        if not self._binding.lifetime.active:
            raise ContextUnavailableError(
                "session context is available only during a managed invocation"
            )


_ACTIVE_SESSION: ContextVar[_SessionBinding | None] = ContextVar(
    "harnest_session_context", default=None
)


class _SessionAccess:
    """Resolve the application-data facade bound to the active invocation."""

    def current(self) -> SessionContext:
        """Return a scope-checked facade without revealing the underlying lease."""

        active = context.current()
        binding = _ACTIVE_SESSION.get()
        if binding is None:
            raise ContextUnavailableError(
                "session context is unavailable at this lifecycle stage"
            )
        record = binding.lease.record
        same_scope = (record.user_id, record.id) == (
            active.user_id,
            active.session_id,
        )
        same_invocation = binding.invocation_id in {None, active.invocation_id}
        if not same_scope or not same_invocation:
            raise ContextUnavailableError(
                "session context does not belong to the active invocation"
            )
        return SessionContext(binding)

    async def get(self, key: str, default: Any = None) -> Any:
        return await self.current().get(key, default)

    async def set(self, key: str, value: Any) -> None:
        await self.current().set(key, value)

    async def update(self, values: Mapping[str, Any]) -> None:
        await self.current().update(values)

    async def delete(self, key: str) -> bool:
        return await self.current().delete(key)

    def namespace(self, name: str) -> SessionContext:
        """Return a namespaced view over the active invocation's session data."""
        return self.current().namespace(name)

    async def get_server(self, key: str, default: Any = None) -> Any:
        """Read one trusted key from the active invocation's server_state."""
        return await self.current().get_server(key, default)

    async def set_server(self, key: str, value: Any) -> None:
        """Persist one trusted key in the active invocation's server_state."""
        await self.current().set_server(key, value)

    async def delete_server(self, key: str) -> bool:
        """Delete one trusted key from the active invocation's server_state."""
        return await self.current().delete_server(key)

    async def server_snapshot(self) -> Mapping[str, Any]:
        """Return a read-only detached snapshot of the active invocation's server_state."""
        return await self.current().server_snapshot()


session = _SessionAccess()


def current_session_lease(
    *,
    store: SessionStore | None = None,
    user_id: str,
    session_id: str,
    invocation_id: str | None,
) -> SessionLease | None:
    """Return the matching active lease without exposing it to agent code."""

    binding = _ACTIVE_SESSION.get()
    if binding is None or not binding.lifetime.active:
        return None
    if store is not None and binding.store is not store:
        return None
    record = binding.lease.record
    same_scope = (record.user_id, record.id) == (user_id, session_id)
    same_invocation = binding.invocation_id in {None, invocation_id}
    return binding.lease if same_scope and same_invocation else None


def nested_session_context(
    *, user_id: str, session_id: str, invocation_id: str
) -> Any:
    """Reuse a task's held lease for a nested turn in its own session."""

    binding = _ACTIVE_SESSION.get()
    if binding is None or not binding.lifetime.active:
        return nullcontext()
    record = binding.lease.record
    if (record.user_id, record.id) != (user_id, session_id):
        return nullcontext()
    # A task already holds this exclusive lease. Give the nested invocation its
    # own binding so framework hooks can reuse it without a second acquisition.
    return activate_session_context(
        binding.lease, store=binding.store, framework=binding.framework,
        invocation_id=invocation_id, trigger=binding.trigger,
    )


@asynccontextmanager
async def invocation_session_context(
    store: SessionStore | None,
    *,
    framework: str,
    user_id: str,
    session_id: str,
    invocation_id: str,
    trigger: str = "agent",
) -> AsyncIterator[SessionLease | None]:
    """Acquire or reuse the invocation lease across every lifecycle stage."""

    if store is None:
        yield None
        return
    active = current_session_lease(
        store=store,
        user_id=user_id,
        session_id=session_id,
        invocation_id=invocation_id,
    )
    if active is not None:
        # Framework adapters call this helper inside the outer agent lifecycle.
        # Reusing authority avoids deadlocking non-reentrant distributed leases.
        yield active
        return
    async with store.acquire(session_id=session_id, user_id=user_id) as lease:
        with activate_session_context(
            lease,
            store=store,
            framework=framework,
            invocation_id=invocation_id,
            trigger=trigger,
        ):
            yield lease


@contextmanager
def activate_session_context(
    lease: SessionLease,
    *,
    store: SessionStore | None = None,
    framework: str,
    invocation_id: str | None,
    trigger: str = "agent",
) -> Iterator[None]:
    """Bind one already-held lease so session access cannot reacquire and deadlock."""

    if trigger not in {"agent", "user"}:
        raise ValueError("session mutation trigger must be 'agent' or 'user'")
    lifetime = _SessionLifetime()
    binding = _SessionBinding(
        lease=lease,
        store=store,
        framework=framework,
        invocation_id=invocation_id,
        trigger=trigger,
        lifetime=lifetime,
    )
    token = _ACTIVE_SESSION.set(binding)
    try:
        yield
    finally:
        # Context variables are copied into child tasks; shared revocation closes
        # the capability even when a copied binding outlives its invocation.
        lifetime.active = False
        _ACTIVE_SESSION.reset(token)


def _resolve_namespace(
    document: dict[str, Any],
    path: tuple[str, ...],
    *,
    create: bool,
) -> dict[str, Any] | None:
    """Walk one nested namespace path inside a session lane while rejecting scalar collisions."""

    current = document
    for part in path:
        value = current.get(part, _MISSING)
        # Create missing intermediate objects only during mutating writes.
        if value is _MISSING and create:
            value = {}
            current[part] = value
        # Return None on read/delete when an intermediate namespace has never been populated.
        if value is _MISSING:
            return None
        # Reject scalar values where a namespace object is expected.
        if not isinstance(value, dict):
            raise SessionDataError(
                "session namespace conflicts with an existing non-object value"
            )
        current = value
    return current


def _application_mapping(values: Mapping[str, Any]) -> dict[str, Any]:
    if not isinstance(values, Mapping):
        raise TypeError("session update values must be a mapping")
    for key in values:
        _require_key(key)
    normalized = json_value(values)
    if not isinstance(normalized, dict):  # pragma: no cover - mapping normalized above
        raise TypeError("session update values must normalize to an object")
    return normalized


def _require_key(value: Any) -> None:
    if not isinstance(value, str) or not value.strip():
        raise ValueError("session data keys and namespaces must be non-empty strings")


def _require_public_key(value: str) -> None:
    """Keep runtime-owned application records outside authored session access."""

    if value in _PRIVATE_SESSION_APPLICATION_KEYS:
        raise SessionDataError("session data key is reserved by Harnest")


def _require_public_keys(values: Mapping[str, Any]) -> None:
    """Reject bulk writes that could replace a runtime-owned record."""

    for key in values:
        _require_public_key(key)


__all__ = [
    "SessionContext",
    "SessionDataError",
    "activate_session_context",
    "current_session_lease",
    "invocation_session_context",
    "session",
]


def _selection_state(native: Mapping[str, Any]) -> Mapping[str, Any]:
    """Read leased public state when native agent schemas omit custom session fields."""
    try:
        bound = session.current()
    except ContextUnavailableError:
        stored = {}
    else:
        stored = bound._binding.lease.record.state
    # Managed graphs nest public state; history and private checkpoint channels
    # must not become accidental input to a developer's state projection.
    public = stored.get("_harnest_state", stored)
    value = {**public, **native.get("_harnest_state", native)}
    return {key: item for key, item in value.items()
            if key != "messages" and not key.startswith("_harnest")}

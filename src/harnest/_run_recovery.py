"""Private request snapshots and invocation-local checkpoint recovery context."""

from __future__ import annotations

from contextlib import contextmanager
from contextvars import ContextVar
from collections.abc import Iterator, Mapping
from typing import Any

from ._json import json_value
from .checkpoint import RunScope
from .continuation import PrincipalGrantSnapshot
from .runtime_contract import InvocationRequest

_RECOVERY: ContextVar[tuple[str, str] | None] = ContextVar("harnest_recovery", default=None)


def snapshot(request: InvocationRequest) -> dict[str, Any] | None:
    """Persist only JSON input and reconstructable grants, never opaque authority."""

    principal = PrincipalGrantSnapshot.capture(request.agent_principal)
    try:
        return json_value(
            {
                "input": request.input,
                "metadata": request.metadata,
                "state_delta": request.state_delta,
                "transport": request.transport,
                "principal": None if principal is None else principal.private_dict(),
            }
        )
    except (TypeError, ValueError):
        # A non-serializable invocation can still run, but cannot be replayed.
        return None


def restore(scope: RunScope, data: Mapping[str, Any]) -> InvocationRequest:
    """Reject incomplete snapshots instead of silently restoring unrestricted access."""

    principal = data["principal"]
    return InvocationRequest(
        user_id=scope.user_id,
        session_id=scope.session_id,
        invocation_id=scope.run_id,
        input=data["input"],
        metadata=data["metadata"],
        state_delta=data["state_delta"],
        transport=data["transport"],
        agent_principal=None
        if principal is None
        else PrincipalGrantSnapshot.from_mapping(principal).restore(),
    )


@contextmanager
def recovering(run_id: str, native_id: str) -> Iterator[None]:
    """Route this invocation through normal lifecycle hooks with checkpoint input."""

    token = _RECOVERY.set((run_id, native_id))
    try:
        yield
    finally:
        _RECOVERY.reset(token)


def recovery_id(request: InvocationRequest) -> str | None:
    """Keep nested invocations from inheriting the parent's native resume ID."""

    active = _RECOVERY.get()
    return active[1] if active and active[0] == request.invocation_id else None

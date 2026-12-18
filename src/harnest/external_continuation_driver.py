"""Runtime-driver attachment for application-owned external continuations."""

from __future__ import annotations

from typing import Any, AsyncIterator, Mapping, Sequence

from ._exception_notes import add_exception_note
from .external_continuation import ExternalContinuationRuntime
from .runtime_contract import (
    AgentInfo,
    InvocationRequest,
    InvocationResult,
    RuntimeDriver,
    RuntimeEvent,
    SessionMessage,
    SessionRecord,
)
from .session import (
    _forward_create_session,
    _forward_list_sessions,
    _forward_update_session,
)


class ExternalContinuationRuntimeDriver(RuntimeDriver):
    """Expose one continuation runtime without leaking it into backend adapters."""

    def __init__(
        self, driver: RuntimeDriver, continuations: ExternalContinuationRuntime
    ) -> None:
        if not isinstance(continuations, ExternalContinuationRuntime):
            raise TypeError("continuations must be ExternalContinuationRuntime")
        self._driver = driver
        self.external_continuations = continuations

    @property
    def info(self) -> AgentInfo:
        return self._driver.info

    async def start(self) -> None:
        """Start the existing pipeline; continuation state uses its live store."""

        starter = getattr(self._driver, "start", None)
        if callable(starter):
            await starter()

    async def create_session(
        self,
        *,
        session_id: str,
        user_id: str,
        state: Mapping[str, Any],
        ttl_seconds: float | None = None,
        hidden: bool = False,
        server_state: Mapping[str, Any] | None = None,
    ) -> SessionRecord:
        """Forward session creation and optional policy fields through continuation ownership."""

        return await _forward_create_session(
            self._driver,
            session_id=session_id,
            user_id=user_id,
            state=state,
            ttl_seconds=ttl_seconds,
            hidden=hidden,
            server_state=server_state,
        )

    async def create_session_with_plugins(
        self,
        *,
        session_id: str,
        user_id: str,
        state: Mapping[str, Any],
        plugins: Sequence[Mapping[str, Any]],
        ttl_seconds: float | None = None,
        hidden: bool = False,
        server_state: Mapping[str, Any] | None = None,
    ) -> SessionRecord:
        """Forward session capabilities through continuation ownership."""

        from .dynamic_agent_plugins import forward_session_plugins

        return await forward_session_plugins(
            self._driver,
            session_id=session_id,
            user_id=user_id,
            state=state,
            plugins=plugins,
            ttl_seconds=ttl_seconds,
            hidden=hidden,
            server_state=server_state,
        )

    async def get_session(
        self, *, session_id: str, user_id: str
    ) -> SessionRecord | None:
        return await self._driver.get_session(session_id=session_id, user_id=user_id)

    async def list_sessions(
        self,
        *,
        user_id: str,
        after: str | None = None,
        limit: int | None = None,
        include_hidden: bool = False,
    ) -> Sequence[SessionRecord]:
        """Preserve the bounded session page contract of the wrapped pipeline."""

        return await _forward_list_sessions(
            self._driver,
            user_id=user_id,
            after=after,
            limit=limit,
            include_hidden=include_hidden,
        )

    async def get_session_messages(
        self, *, session_id: str, user_id: str
    ) -> Sequence[SessionMessage] | None:
        return await self._driver.get_session_messages(
            session_id=session_id, user_id=user_id
        )

    async def update_session(
        self,
        *,
        session_id: str,
        user_id: str,
        state_delta: Mapping[str, Any],
        server_state_delta: Mapping[str, Any] | None = None,
        ttl_seconds: float | None = None,
        hidden: bool | None = None,
    ) -> SessionRecord | None:
        """Forward session state and policy updates through continuation ownership."""

        return await _forward_update_session(
            self._driver,
            session_id=session_id,
            user_id=user_id,
            state_delta=state_delta,
            server_state_delta=server_state_delta,
            ttl_seconds=ttl_seconds,
            hidden=hidden,
        )

    async def delete_session(self, *, session_id: str, user_id: str) -> bool:
        return await self._driver.delete_session(
            session_id=session_id, user_id=user_id
        )

    async def invoke(self, request: InvocationRequest) -> InvocationResult:
        return await self._driver.invoke(request)

    async def stream(
        self, request: InvocationRequest
    ) -> AsyncIterator[RuntimeEvent]:
        async for event in self._driver.stream(request):
            yield event

    async def close(self) -> None:
        """Cancel local waiters before storage and plugin authority disappear."""

        failure: BaseException | None = None
        try:
            await self.external_continuations.close()
        except BaseException as error:
            failure = error
        try:
            await self._driver.close()
        except BaseException as error:
            if failure is None:
                failure = error
            else:
                add_exception_note(
                    failure,
                    "runtime cleanup also failed with " f"{type(error).__name__}"
                )
        if failure is not None:
            raise failure


__all__ = ["ExternalContinuationRuntimeDriver"]

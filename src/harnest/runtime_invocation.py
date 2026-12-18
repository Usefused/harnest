"""Shared invocation coordination for every framework-neutral transport."""

from __future__ import annotations

import asyncio
from collections.abc import AsyncIterator, Awaitable, Callable, Mapping, Sequence
from datetime import datetime
import sys
from typing import TYPE_CHECKING, Any
import uuid

from pydantic import ValidationError
from starlette.exceptions import HTTPException

from .agent_principal import (
    AgentRuntimePrincipal,
    validate_agent_principal_runtime,
)
from .runtime_continuation import (
    completed_payload,
    external_in_progress_payload,
    json_client_requires_action,
    json_requires_action,
    next_run_boundary,
    start_approval_run,
)
from .runtime_contract import (
    InvocationRequest,
    InvocationResult,
    NoCustomerFacingOutputError,
    RuntimeDriver,
    SessionMessage,
    require_customer_facing_output,
)
from .response_status import (
    InMemoryResponseStatusStore,
    ResponseStatusCapacityError,
)
from .server_config import format_byte_size
from .http_agent_principal import AgentPrincipalDenied, BuiltinPrincipalPolicy

if TYPE_CHECKING:
    from .agent.approval import ApprovalRun, InMemoryApprovalStore
    from .assets import AssetScope, AssetStore
    from .checkpoint import RunRecord
    from .client_tool import InMemoryClientToolStore
    from .external_continuation import PendingExternalContinuation


def _is_external_continuation_failure(error: BaseException) -> bool:
    """Check for ExternalContinuationFailed without importing durability modules when absent."""

    module = sys.modules.get("harnest.external_continuation")
    if module is None:
        return False
    cls = getattr(module, "ExternalContinuationFailed", None)
    return isinstance(cls, type) and isinstance(error, cls)


async def resolved_transport_input(
    value: Any,
    input_schema: Any,
    store: AssetStore,
    scope: AssetScope,
    stores: Mapping[str, AssetStore] | None = None,
) -> Any:
    """Run structural Pydantic validation before trusted metadata resolution."""

    if input_schema is None:
        return value
    # Defer multimodal content validation until an input schema is actually present.
    from .content_validation import ContentValidationError, resolve_model_content

    try:
        model = (
            value
            if isinstance(value, input_schema)
            else input_schema.model_validate(value)
        )
        resolved = await resolve_model_content(
            model, store=store, stores=stores, scope=scope
        )
        return resolved.model_dump(mode="json", by_alias=True)
    except (ValidationError, ContentValidationError, ValueError, TypeError) as exc:
        raise HTTPException(status_code=400, detail="Invalid content input") from exc


# A run can change between the reads of one poll, but not several times in a row.
_POLL_READS = 3


class _RunChanged(Exception):
    """A run changed while it was being read, so its boundary must be read again."""


def _cancelled_json(response_id: str, session_id: str) -> dict[str, Any]:
    """Build the receipt of a response that its user stopped."""

    return {
        "id": response_id, "sessionId": session_id, "status": "cancelled",
        "outputText": "", "output": [], "metadata": {},
    }


class InvocationCoordinator:
    """Own common session, input, limit, and JSON invocation policy."""

    __slots__ = (
        "driver",
        "_approvals",
        "_client_tools",
        "_assets",
        "_asset_stores",
        "semaphore",
        "request_timeout",
        "max_request_bytes",
        "response_statuses",
        "external_continuations",
        "response_events",
        "principal_policy",
    )

    def __init__(
        self,
        driver: RuntimeDriver,
        approvals: InMemoryApprovalStore | None,
        client_tools: InMemoryClientToolStore | None,
        assets: AssetStore | None,
        asset_stores: Mapping[str, AssetStore] | None,
        semaphore: asyncio.Semaphore,
        request_timeout: float,
        max_request_bytes: int,
        response_statuses: InMemoryResponseStatusStore | None = None,
        external_continuations: Any | None = None,
        response_events: Any | None = None,
        principal_policy: BuiltinPrincipalPolicy | None = None,
    ) -> None:
        """Bind shared transport dependencies while deferring unused stores."""

        self.driver = driver
        self._approvals = approvals
        self._client_tools = client_tools
        self._assets = assets
        self._asset_stores: dict[str, AssetStore] = dict(asset_stores or {})
        # Keep the configured default store synchronized without creating one eagerly.
        if assets is not None:
            self._asset_stores.setdefault("default", assets)
        self.semaphore = semaphore
        self.request_timeout = request_timeout
        self.max_request_bytes = max_request_bytes
        self.response_statuses = (
            InMemoryResponseStatusStore()
            if response_statuses is None
            else response_statuses
        )
        self.external_continuations = external_continuations
        self.response_events = response_events
        self.principal_policy = (
            BuiltinPrincipalPolicy()
            if principal_policy is None
            else principal_policy
        )

    @property
    def has_assets(self) -> bool:
        """Report whether any authored or lazy asset store has been initialized."""

        return self._assets is not None or bool(self._asset_stores)

    @property
    def assets(self) -> AssetStore:
        """Return the shared default asset store, initializing it lazily on first use."""

        return self.ensure_assets()

    @property
    def asset_stores(self) -> Mapping[str, AssetStore]:
        """Return all named asset stores, initializing the default store lazily."""

        return self.ensure_asset_stores()

    def ensure_assets(self) -> AssetStore:
        """Create and cache a process-local MemoryAssetStore only on first asset access."""

        if self._assets is None:
            from .assets import MemoryAssetStore

            default = self._asset_stores.get("default")
            self._assets = default if default is not None else MemoryAssetStore()
            self._asset_stores.setdefault("default", self._assets)
        return self._assets

    def ensure_asset_stores(self) -> Mapping[str, AssetStore]:
        """Ensure the default asset store exists before returning the store map."""

        self.ensure_assets()
        return self._asset_stores

    @property
    def approvals(self) -> InMemoryApprovalStore:
        """Return the shared approval store, initializing it lazily on first access."""

        return self.ensure_approvals()

    @approvals.setter
    def approvals(self, value: InMemoryApprovalStore | None) -> None:
        """Replace or clear the cached approval store."""

        self._approvals = value

    @property
    def client_tools(self) -> InMemoryClientToolStore:
        """Return the shared client-tool store, initializing it lazily on first access."""

        return self.ensure_client_tools()

    @client_tools.setter
    def client_tools(self, value: InMemoryClientToolStore | None) -> None:
        """Replace or clear the cached client-tool store."""

        self._client_tools = value

    async def builtin_agent_principal(
        self, connection: Any
    ) -> AgentRuntimePrincipal | None:
        """Resolve a built-in route's principal before any session is touched."""

        try:
            principal = await self.principal_policy.resolve(connection)
        except AgentPrincipalDenied as exc:
            raise HTTPException(status_code=403, detail=str(exc)) from exc
        validate_agent_principal_runtime(principal, self.driver.info)
        return principal

    async def resolve_session(self, *, user_id: str, session_id: str | None) -> Any:
        """Create an implicit session or authorize one explicit session."""

        if session_id is not None and (
            not isinstance(session_id, str) or not session_id.strip()
        ):
            raise HTTPException(status_code=400, detail="sessionId must be non-empty")
        if session_id is None:
            return await self.driver.create_session(
                session_id=uuid.uuid4().hex,
                user_id=user_id,
                state={},
            )
        session = await self.driver.get_session(
            session_id=session_id,
            user_id=user_id,
        )
        if session is None:
            # Ownership failures intentionally share the not-found response so
            # callers cannot probe another principal's session identifiers.
            raise HTTPException(status_code=404, detail="Session not found")
        return session

    async def resolve_input(
        self,
        value: Any,
        *,
        user_id: str,
        session_id: str,
        require_non_empty_text: bool,
    ) -> Any:
        """Enforce transport limits and resolve content within session scope."""

        self.validate_input(
            value,
            require_non_empty_text=require_non_empty_text,
        )
        return await self._resolve_content(
            value,
            user_id=user_id,
            session_id=session_id,
        )

    async def _resolve_content(
        self,
        value: Any,
        *,
        user_id: str,
        session_id: str,
    ) -> Any:
        """Resolve trusted content metadata only after session authorization."""

        if self.driver.info.input_schema is None:
            return value
        from .assets import AssetScope

        return await resolved_transport_input(
            value,
            self.driver.info.input_schema,
            self.assets,
            AssetScope(user_id=user_id, session_id=session_id),
            stores=self.asset_stores,
        )

    def validate_input(self, value: Any, *, require_non_empty_text: bool) -> None:
        """Reject invalid plain input and oversized text before session mutation."""

        if self.driver.info.input_schema is None and require_non_empty_text and (
            not isinstance(value, str) or not value.strip()
        ):
            raise HTTPException(status_code=400, detail="Input must be non-empty")
        if isinstance(value, str) and len(value.encode("utf-8")) > self.max_request_bytes:
            raise HTTPException(
                status_code=413,
                detail=f"Input exceeds {format_byte_size(self.max_request_bytes)}",
            )

    def create_request(
        self,
        value: Any,
        *,
        user_id: str,
        session_id: str,
        metadata: Mapping[str, Any],
        transport: str,
        invocation_id: str | None = None,
        agent_principal: AgentRuntimePrincipal | None = None,
    ) -> InvocationRequest:
        """Build one portable request after transport-owned authorization."""

        return InvocationRequest(
            input=value,
            user_id=user_id,
            session_id=session_id,
            invocation_id=invocation_id or f"resp_{uuid.uuid4().hex}",
            metadata=dict(metadata),
            state_delta={},
            agent_principal=agent_principal,
            transport=transport,
        )

    async def prepare_request(
        self,
        value: Any,
        *,
        user_id: str,
        session_id: str | None,
        metadata: Mapping[str, Any],
        transport: str,
        require_non_empty_text: bool = True,
        validate_before_session: bool = True,
        agent_principal: AgentRuntimePrincipal | None = None,
    ) -> InvocationRequest:
        """Resolve a caller-owned session and normalized input into one request."""

        # Principal support must be known before implicit session creation or
        # content resolution can mutate storage or acquire downstream resources.
        validate_agent_principal_runtime(agent_principal, self.driver.info)
        if validate_before_session:
            # `/responses` historically rejects its envelope and text limit
            # before implicit session creation. Custom routes were introduced
            # with the inverse order, so their observable behavior stays intact.
            self.validate_input(
                value,
                require_non_empty_text=require_non_empty_text,
            )
        session = await self.resolve_session(user_id=user_id, session_id=session_id)
        if validate_before_session:
            resolved = await self._resolve_content(
                value,
                user_id=user_id,
                session_id=session.id,
            )
        else:
            resolved = await self.resolve_input(
                value,
                user_id=user_id,
                session_id=session.id,
                require_non_empty_text=require_non_empty_text,
            )
        return self.create_request(
            resolved,
            user_id=user_id,
            session_id=session.id,
            metadata=metadata,
            transport=transport,
            agent_principal=agent_principal,
        )

    def stream_response(
        self,
        request: InvocationRequest,
        *,
        encoder: Callable[[str, Mapping[str, Any]], str] | None = None,
        continuation: tuple[ApprovalRun, Callable[[], Awaitable[None]]] | None = None,
    ) -> AsyncIterator[str]:
        """Reserve new work or stream an existing continuation through one runner."""

        from .runtime_sse import sse

        # Reserve before returning the iterator so capacity errors remain HTTP
        # errors rather than failures after streaming headers have been sent.
        if continuation is None:
            self.begin_response(request)
        if continuation is None and self.response_events is not None:
            from .runtime_durable_actions import owner
            from .runtime_event_log import recorded_stream

            # A client that can reconnect must find its run still going. Other protocols
            # have no way to reconnect, and stop a run by closing the connection.
            runs = owner(self) if encoder is None else None
            kept = None if runs is None else runs.keep_stream(request)
            # Only first streams are logged: a resumed continuation restarts
            # its sequence numbers for the same response.
            stream = recorded_stream(
                lambda capture: self._stream(request, encoder=capture, continuation=None),
                self.response_events.recorder(request),
                encoder or sse,
                kept,
            )
            return stream if kept is None else kept.read(stream)
        return self._stream(request, encoder=encoder, continuation=continuation)

    def ensure_approvals(self) -> InMemoryApprovalStore:
        """Create and cache the in-memory approval store lazily on first use."""

        if self._approvals is None:
            from .agent.approval import InMemoryApprovalStore

            self._approvals = InMemoryApprovalStore()
        return self._approvals

    def ensure_client_tools(self) -> InMemoryClientToolStore:
        """Create and cache the in-memory client-tool store lazily on first use."""

        if self._client_tools is None:
            from .client_tool import InMemoryClientToolStore

            self._client_tools = InMemoryClientToolStore(
                asset_stores=self.asset_stores
            )
        return self._client_tools

    def _stream(
        self,
        request: InvocationRequest,
        *,
        encoder: Callable[[str, Mapping[str, Any]], str] | None,
        continuation: tuple[ApprovalRun, Callable[[], Awaitable[None]]] | None,
    ) -> AsyncIterator[str]:
        """Open the transport stream for one request."""

        from .runtime_sse import stream_response

        return stream_response(
            store=self.ensure_approvals(),
            client_tools=self.ensure_client_tools(),
            driver=self.driver,
            request=request,
            semaphore=self.semaphore,
            request_timeout=self.request_timeout,
            response_id=request.invocation_id,
            session_id=request.session_id,
            metadata=request.metadata,
            response_statuses=self.response_statuses,
            external_continuations=self.external_continuations,
            encoder=encoder,
            continuation=continuation,
        )

    async def invoke_json(self, request: InvocationRequest) -> dict[str, Any]:
        """Run one JSON invocation through shared continuation state."""

        self.begin_response(request)
        approvals = self.ensure_approvals()
        run = start_approval_run(
            approvals,
            self.ensure_client_tools(),
            self.driver,
            request,
            stream=False,
            response_statuses=self.response_statuses,
            external_continuations=self.external_continuations,
        )
        try:
            async with self.semaphore:
                # Activation happens inside the concurrency boundary so queued
                # work cannot consume driver or downstream capacity early.
                # HTTP can follow a live tool after publishing a polling receipt.
                run._allow_local_pending = True
                run.activation.set()
                kind, value = await next_run_boundary(
                    run,
                    timeout=self.request_timeout,
                )
                response = self._boundary_response(kind, value, request=request)
                if response is not None:
                    receipt = await self.record_response(response, request=request)
                    if kind == "external_continuation":
                        from ._scoped_durability import LocalPending

                        if isinstance(value, LocalPending):
                            value.follow(run, self.response_statuses)
                    return receipt
                result = value
                require_customer_facing_output(result.text, result.result)
        except asyncio.TimeoutError as exc:
            approvals.cancel_run(run)
            await self.record_failed_response(request)
            raise HTTPException(status_code=504, detail="Response timed out") from exc
        except asyncio.CancelledError:
            approvals.cancel_run(run)
            await self.record_cancelled_response(request)
            raise
        except NoCustomerFacingOutputError as exc:
            await self.record_failed_response(request)
            raise HTTPException(status_code=502, detail=str(exc)) from exc
        except Exception:
            approvals.cancel_run(run)
            await self.record_failed_response(request)
            raise
        return await self.record_response(
            self._completed_json(result, request=request), request=request
        )

    def begin_response(
        self, request: InvocationRequest, *, request_id: str | None = None
    ) -> dict[str, Any]:
        """Reserve a scoped polling receipt before exposing a response id."""

        try:
            return self.response_statuses.begin(
                response_id=request.invocation_id,
                user_id=request.user_id,
                session_id=request.session_id,
                metadata=request.metadata,
                transport=request.transport,
                request_id=request_id,
            )
        except ResponseStatusCapacityError as exc:
            raise HTTPException(
                status_code=503, detail="Response status capacity is exhausted"
            ) from exc

    async def record_response(
        self,
        payload: Mapping[str, Any],
        *,
        request: InvocationRequest | None = None,
        response_id: str | None = None,
        user_id: str | None = None,
        session_id: str | None = None,
    ) -> dict[str, Any]:
        """Publish one wire-safe status under the exact invocation owner scope."""

        if request is not None:
            response_id = request.invocation_id
            user_id = request.user_id
            session_id = request.session_id
        if response_id is None or user_id is None or session_id is None:
            raise ValueError("response owner scope is required")
        return await self.response_statuses.publish(
            response_id=response_id,
            user_id=user_id,
            session_id=session_id,
            payload=payload,
        )

    async def record_failed_response(self, request: InvocationRequest) -> dict[str, Any]:
        """Retain a payload-free failure receipt after a transport error."""

        return await self.record_response(
            self._failed_json(
                RuntimeError("invocation failed"),
                request.invocation_id,
                request.session_id,
            ),
            request=request,
        )

    async def record_cancelled_response(self, request: InvocationRequest) -> dict[str, Any]:
        """Release a cancelled invocation's active receipt as terminal state."""

        return await self.record_response(
            {
                "id": request.invocation_id,
                "sessionId": request.session_id,
                "status": "cancelled",
                "outputText": "",
                "output": [],
                "metadata": dict(request.metadata),
            },
            request=request,
        )

    async def poll_json(
        self, *, response_id: str, user_id: str, session_id: str
    ) -> dict[str, Any]:
        """Read one principal/session-scoped response across every wait type."""

        from .runtime_durable_actions import stopped_elsewhere

        for _read in range(_POLL_READS):
            try:
                response = await self._poll_once(
                    response_id=response_id, user_id=user_id, session_id=session_id
                )
            except _RunChanged:
                continue
            if response.get("status") == "failed" and await stopped_elsewhere(
                self, user_id, session_id, response_id
            ):
                # This server's next write was refused before it noticed the cancellation.
                return _cancelled_json(response_id, session_id)
            return response
        raise HTTPException(status_code=404, detail="Response not found")

    async def _poll_once(
        self, *, response_id: str, user_id: str, session_id: str
    ) -> dict[str, Any]:
        """Read the run's current boundary from its separate sources."""

        from .runtime_durable_actions import pending
        local = self._local_response(response_id, user_id, session_id)
        if local is None or local.get("status") in {"requires_action","in_progress"}:
            action=await pending(self,user_id,session_id,response_id)
            if action is not None:
                return action
            if local and str(local.get("requiredAction",{}).get("id","")).startswith("dur_"):
                local=None
        if local is not None and not _polls_external_continuation(local):
            return local
        if self.external_continuations is None:
            if local is not None:
                return local
            raise HTTPException(status_code=404, detail="Response not found")
        return await self._poll_external_response(
            response_id=response_id,
            user_id=user_id,
            session_id=session_id,
            local=local,
        )

    async def _poll_external_response(
        self,
        *,
        response_id: str,
        user_id: str,
        session_id: str,
        local: Mapping[str, Any] | None,
    ) -> dict[str, Any]:
        """Resolve and record one external continuation boundary."""

        try:
            kind, value = await self.external_continuations.response_boundary(
                response_id=response_id,
                user_id=user_id,
                session_id=session_id,
            )
        except KeyError as exc:
            if local is not None:
                return local
            from .runtime_durable_actions import has_boundary

            # The run left its wait after the first read, so look again instead of
            # reporting a response that exists as missing.
            if await has_boundary(self, user_id, session_id, response_id):
                raise _RunChanged from exc
            raise HTTPException(status_code=404, detail="Response not found") from exc
        if kind == "final":
            return await self.record_response(
                value,
                response_id=response_id,
                user_id=user_id,
                session_id=session_id,
            )
        if kind == "durable_terminal":
            payload = await self._durable_terminal_json(
                value,
                response_id=response_id,
                user_id=user_id,
                session_id=session_id,
            )
            return await self.record_response(
                payload,
                response_id=response_id,
                user_id=user_id,
                session_id=session_id,
            )
        if kind == "external_continuation":
            return await self.record_response(
                self._external_in_progress(
                    value, response_id=response_id, session_id=session_id
                ),
                response_id=response_id,
                user_id=user_id,
                session_id=session_id,
            )
        if kind == "error":
            payload = self._failed_json(value, response_id, session_id)
            self._retain_final(payload, response_id, user_id, session_id)
            return await self.record_response(
                payload,
                response_id=response_id,
                user_id=user_id,
                session_id=session_id,
            )
        boundary = self._boundary_response(
            kind,
            value,
            request=InvocationRequest(
                input="",
                user_id=user_id,
                session_id=session_id,
                invocation_id=response_id,
                metadata={},
                state_delta={},
            ),
        )
        if boundary is not None:
            return await self.record_response(
                boundary,
                response_id=response_id,
                user_id=user_id,
                session_id=session_id,
            )
        require_customer_facing_output(value.text, value.result)
        payload = self._completed_json(
            value,
            request=InvocationRequest(
                input="",
                user_id=user_id,
                session_id=session_id,
                invocation_id=response_id,
                metadata={},
                state_delta={},
            ),
        )
        self._retain_final(payload, response_id, user_id, session_id)
        return await self.record_response(
            payload,
            response_id=response_id,
            user_id=user_id,
            session_id=session_id,
        )

    def _local_response(
        self, response_id: str, user_id: str, session_id: str
    ) -> dict[str, Any] | None:
        """Read local status while preserving indistinguishable ownership misses."""

        try:
            return self.response_statuses.get(
                response_id=response_id,
                user_id=user_id,
                session_id=session_id,
            )
        except KeyError:
            return None

    async def _durable_terminal_json(
        self,
        run: RunRecord,
        *,
        response_id: str,
        user_id: str,
        session_id: str,
    ) -> dict[str, Any]:
        """Rebuild a terminal response when another replica owned execution."""

        if run.status == "cancelled":
            payload = _cancelled_json(response_id, session_id)
            self._retain_final_if_present(payload, response_id, user_id, session_id)
            return payload
        try:
            durable = await self.external_continuations.completed_run_result(run)
        except (TypeError, ValueError) as error:
            # Corrupt or future-schema payloads fail closed without exposing
            # stored provider metadata in the transport error.
            payload = self._failed_json(error, response_id, session_id)
            self._retain_final_if_present(
                payload, response_id, user_id, session_id
            )
            return payload
        if durable is not None:
            payload = durable.completed_payload(response_id, session_id)
            self._retain_final_if_present(
                payload, response_id, user_id, session_id
            )
            return payload
        result = (
            await self._reconstruct_result(run, user_id=user_id)
            if run.status == "completed"
            else None
        )
        if result is None:
            payload = self._failed_json(
                RuntimeError("durable response unavailable"),
                response_id,
                session_id,
            )
        else:
            try:
                require_customer_facing_output(result.text, result.result)
            except NoCustomerFacingOutputError as error:
                payload = self._failed_json(error, response_id, session_id)
            else:
                payload = self._completed_json(
                    result,
                    request=self.create_request(
                        "",
                        user_id=user_id,
                        session_id=session_id,
                        metadata={},
                        transport="continuation_poll",
                        invocation_id=response_id,
                    ),
                )
        self._retain_final_if_present(payload, response_id, user_id, session_id)
        return payload

    async def _reconstruct_result(
        self, run: RunRecord, *, user_id: str
    ) -> InvocationResult | None:
        """Read one stable final assistant message from the committed session."""

        messages = await self.driver.get_session_messages(
            session_id=run.session_id,
            user_id=user_id,
        )
        session = await self.driver.get_session(
            session_id=run.session_id,
            user_id=user_id,
        )
        if messages is None or session is None:
            return None
        # A later turn makes "last assistant" ambiguous. Failing closed avoids
        # returning another invocation's output under this response identifier.
        if _timestamp_after(session.updated_at, run.updated_at):
            return None
        return _result_from_final_message(messages, run.session_id)

    @staticmethod
    def _boundary_response(
        kind: str,
        value: Any,
        *,
        request: InvocationRequest,
    ) -> dict[str, Any] | None:
        """Return a suspension payload or propagate a terminal run boundary."""

        if kind == "approval":
            return json_requires_action(
                value,
                response_id=request.invocation_id,
                session_id=request.session_id,
            )
        if kind == "client_tool":
            return json_client_requires_action(
                value,
                response_id=request.invocation_id,
                session_id=request.session_id,
            )
        if kind == "external_continuation":
            return InvocationCoordinator._external_in_progress(
                value,
                response_id=request.invocation_id,
                session_id=request.session_id,
            )
        if kind == "error":
            raise value
        if kind != "result":
            raise RuntimeError("unexpected approval run notification")
        return None

    @staticmethod
    def _external_in_progress(
        pending: PendingExternalContinuation,
        *,
        response_id: str,
        session_id: str,
    ) -> dict[str, Any]:
        """Render an opaque wait without exposing provider or external job ids."""

        payload = external_in_progress_payload(
            pending,
            response_id=response_id,
            session_id=session_id,
            sequence=0,
        )
        payload.pop("type")
        payload.pop("sequence")
        payload["id"] = payload.pop("responseId")
        return payload

    @staticmethod
    def _failed_json(
        error: BaseException, response_id: str, session_id: str
    ) -> dict[str, Any]:
        """Detach provider and framework error details from status polling."""

        code = (
            "external_continuation_failed"
            if _is_external_continuation_failure(error)
            else "invocation_failed"
        )
        return {
            "id": response_id,
            "sessionId": session_id,
            "status": "failed",
            "error": {"code": code},
            "outputText": "",
            "output": [],
            "metadata": {},
        }

    def _retain_final(
        self,
        payload: dict[str, Any],
        response_id: str,
        user_id: str,
        session_id: str,
    ) -> None:
        """Delegate bounded response ownership to the continuation runtime."""

        self.external_continuations.retain_final(
            response_id=response_id,
            user_id=user_id,
            session_id=session_id,
            payload=payload,
        )

    def _retain_final_if_present(
        self,
        payload: dict[str, Any],
        response_id: str,
        user_id: str,
        session_id: str,
    ) -> None:
        """Cache when this replica owns local state; durable reads need none."""

        try:
            self._retain_final(payload, response_id, user_id, session_id)
        except KeyError:
            # Callback-only replicas reconstruct from tenant-scoped durable
            # state and intentionally have no process-local response tombstone.
            return

    @staticmethod
    def _completed_json(
        result: InvocationResult,
        *,
        request: InvocationRequest,
    ) -> dict[str, Any]:
        """Adapt one successful result to the established JSON response shape."""

        completed = completed_payload(
            response_id=request.invocation_id,
            session_id=result.session_id,
            sequence=0,
            events=result.events,
            text=result.text,
            metadata=result.metadata,
            result=result.result,
        )
        completed.pop("type")
        completed.pop("sequence")
        completed["id"] = completed.pop("responseId")
        return completed


def _timestamp_after(left: str | None, right: str | None) -> bool:
    """Treat missing or malformed ordering evidence as unsafe reconstruction."""

    if left is None or right is None:
        return True
    try:
        return datetime.fromisoformat(left) > datetime.fromisoformat(right)
    except (TypeError, ValueError):
        return True


def _polls_external_continuation(payload: Mapping[str, Any]) -> bool:
    """Refresh an external wait while returning every other local state directly."""

    pending = payload.get("pendingAction")
    return bool(
        payload.get("status") == "in_progress"
        and isinstance(pending, Mapping)
        and pending.get("type") == "external_continuation"
    )


def _result_from_final_message(
    messages: Sequence[SessionMessage], session_id: str
) -> InvocationResult | None:
    """Project only the final assistant item so an older turn cannot leak."""

    if not messages or not isinstance(messages[-1], SessionMessage):
        return None
    message = messages[-1]
    if message.role != "assistant":
        return None
    text, result = _portable_message_output(message.content)
    if not text and result is None:
        return None
    events = (
        ({"type": "message", "role": "assistant", "text": text},)
        if text
        else ({"type": "graph_output", "output": result},)
    )
    return InvocationResult(
        text=text,
        events=events,
        result=result,
        session_id=session_id,
        metadata={},
    )


def _portable_message_output(content: Any) -> tuple[str, Any]:
    """Preserve structured portable content while extracting visible text."""

    if isinstance(content, str):
        return content, None
    if isinstance(content, list):
        text = "".join(
            str(block.get("text", ""))
            for block in content
            if isinstance(block, Mapping)
            and block.get("type") in {"text", "output_text"}
        )
        structured = any(
            not isinstance(block, Mapping)
            or block.get("type") not in {"text", "output_text"}
            for block in content
        )
        return text, content if structured else None
    return "", content

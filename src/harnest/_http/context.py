"""Shared typed request context and wire helpers for modular HTTP routes."""

from __future__ import annotations

import asyncio
from dataclasses import dataclass
import json
from typing import TYPE_CHECKING, Any, Mapping

from fastapi import HTTPException
from pydantic import BaseModel, ValidationError
from starlette.requests import Request

from ..agent_principal import AgentRuntimePrincipal
from ..runtime_auth import (
    ANONYMOUS_USER_ID,
    _active_authenticated_principal,
    principal_for,
)
from ..runtime_contract import InvocationRequest, RuntimeDriver
from ..runtime_invocation import InvocationCoordinator
from ..server_config import format_byte_size

if TYPE_CHECKING:
    from ..agent.approval import InMemoryApprovalStore
    from ..assets import AssetScope, AssetStore
    from ..client_tool import InMemoryClientToolStore
    from .registry import ModuleRegistry


MAX_REQUEST_BYTES = 1024 * 1024
MAX_LIVE_FRAMES = 1024
MAX_SESSION_PAGE_SIZE = 100
MAX_TRANSCRIPT_PAGE_SIZE = 100
NEUTRAL_USER_ID = ANONYMOUS_USER_ID


async def read_request_body(request: Request, max_request_bytes: int) -> bytes:
    """Read a request incrementally and stop before an oversized body lands."""

    chunks: list[bytes] = []
    size = 0
    async for chunk in request.stream():
        size += len(chunk)
        # Abort before buffering the full payload when the configured limit is exceeded.
        if size > max_request_bytes:
            raise HTTPException(
                status_code=413,
                detail=(
                    "Request body exceeds "
                    f"{format_byte_size(max_request_bytes)}"
                ),
            )
        chunks.append(chunk)
    return b"".join(chunks)


@dataclass(frozen=True, slots=True)
class PlaygroundMountConfig:
    """Carry optional Playground services only when the development UI is enabled."""

    trace_store: Any | None = None
    eval_service: Any | None = None
    openapi_enabled: bool = True
    mcp_service: Any | None = None
    studio_service: Any | None = None
    connectors_service: Any | None = None
    work_driver: Any | None = None


@dataclass(frozen=True, slots=True)
class HttpContext:
    """Immutable shared state and wire helpers passed to mounted HTTP route modules."""

    coordinator: InvocationCoordinator
    driver: RuntimeDriver
    raw_driver: RuntimeDriver
    response_request_model: type[BaseModel]
    semaphore: asyncio.Semaphore
    request_timeout: float
    max_request_bytes: int
    external_continuations: Any | None
    response_events: Any | None
    feedback: Any | None
    online: Any | None
    a2a_task_store: Any | None
    http_routes: tuple[Any, ...]
    principal_policy: Any
    agent_principal_required: bool
    live_enabled: bool
    agui_enabled: bool
    a2a_enabled: bool
    assets_enabled: bool
    continuations_enabled: bool
    durability_enabled: bool
    playground_enabled: bool
    registry: ModuleRegistry
    playground_config: PlaygroundMountConfig | None = None

    @property
    def has_assets(self) -> bool:
        """Report whether any authored or HTTP-owned asset store is active."""

        return self.coordinator.has_assets

    @property
    def assets(self) -> AssetStore:
        """Return the coordinator's lazily created default asset store."""

        return self.coordinator.ensure_assets()

    @property
    def asset_stores(self) -> Mapping[str, AssetStore]:
        """Return the coordinator's named asset stores, initializing default lazily."""

        return self.coordinator.ensure_asset_stores()

    @property
    def approvals(self) -> InMemoryApprovalStore:
        """Return the coordinator's lazily created approval store."""

        return self.coordinator.ensure_approvals()

    @property
    def client_tools(self) -> InMemoryClientToolStore:
        """Return the coordinator's lazily created client-tool store."""

        return self.coordinator.ensure_client_tools()

    async def read_json(self, request: Request) -> dict[str, Any]:
        """Read one bounded request body as a strict JSON object."""

        content_type = request.headers.get("content-type", "").partition(";")[0]
        # Reject non-JSON media types early so CSRF form posts cannot reach mutating routes.
        if content_type.strip().lower() != "application/json":
            raise HTTPException(
                status_code=415, detail="Content-Type must be application/json"
            )
        body = await read_request_body(request, self.max_request_bytes)
        try:
            value = json.loads(body)
        except (UnicodeDecodeError, ValueError) as exc:
            raise HTTPException(status_code=400, detail="Invalid UTF-8 JSON") from exc
        if not isinstance(value, dict):
            raise HTTPException(status_code=400, detail="Expected a JSON object")
        return value

    def parse_response(self, payload: Mapping[str, Any]) -> BaseModel:
        """Validate the public envelope without changing established HTTP errors."""

        try:
            parsed = self.response_request_model.model_validate(payload)
        except ValidationError as exc:
            raise HTTPException(
                status_code=400, detail="Invalid response request"
            ) from exc
        return parsed

    async def asset_scope(self, session_id: str, request: Request) -> AssetScope:
        """Authorize an asset route through the same session ownership boundary."""

        user_id = principal_for(request).user_id
        session = await self.driver.get_session(session_id=session_id, user_id=user_id)
        # Hide missing and cross-user sessions behind the same 404 to prevent probing.
        if session is None:
            raise HTTPException(status_code=404, detail="Asset not found")
        from ..assets import AssetScope

        return AssetScope(user_id=user_id, session_id=session_id)

    def streaming_invocation(
        self,
        text: str,
        session_id: str,
        response_id: str,
        metadata: Mapping[str, Any],
        user_id: str,
        transport: str | None = None,
        *,
        agent_principal: AgentRuntimePrincipal | None = None,
    ) -> InvocationRequest:
        """Adapt streaming transport call sites to the shared invocation factory."""

        return self.coordinator.create_request(
            text,
            user_id=user_id,
            session_id=session_id,
            invocation_id=response_id,
            metadata=metadata,
            transport=transport or "response",
            agent_principal=agent_principal,
        )

    async def invoke_from_http_route(
        self,
        connection: Any,
        input_value: Any,
        session_id: str | None,
        metadata: Mapping[str, Any],
        agent_principal: AgentRuntimePrincipal | None,
    ) -> Mapping[str, Any]:
        """Invoke custom routes through the same policy path as ``/responses``."""

        if self.agent_principal_required and agent_principal is None:
            # Fail before session creation so one forgotten route binding cannot
            # silently restore the root agent's unrestricted capability surface.
            raise HTTPException(
                status_code=500,
                detail="Agent Runtime Principal is required for custom routes",
            )

        principal = principal_for(connection)
        active_principal = _active_authenticated_principal()
        if principal.user_id != ANONYMOUS_USER_ID and active_principal is not principal:
            # Request.state outlives authentication's revocable ContextVar. Do
            # not let detached tasks retain authority by holding the Request.
            raise HTTPException(
                status_code=401, detail="Authentication context is no longer active"
            )
        user_id = principal.user_id
        run = await self.coordinator.prepare_request(
            input_value,
            user_id=user_id,
            session_id=session_id,
            metadata=metadata,
            transport="custom_http",
            validate_before_session=False,
            agent_principal=agent_principal,
        )
        return await self.coordinator.invoke_json(run)

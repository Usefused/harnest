"""Compatibility facade delegating framework-neutral HTTP serving to ``harnest._http``."""

from __future__ import annotations

from ._http.app import create_neutral_app, create_neutral_router
from ._http.context import (
    MAX_LIVE_FRAMES,
    MAX_REQUEST_BYTES,
    MAX_SESSION_PAGE_SIZE,
    MAX_TRANSCRIPT_PAGE_SIZE,
    NEUTRAL_USER_ID,
    read_request_body as _read_request_body,
)
from .runtime_contract import (
    AgentInfo,
    InvocationRequest,
    InvocationResult,
    NoCustomerFacingOutputError,
    ResponseRequest,
    RuntimeDriver,
    RuntimeEvent,
    SessionConflictError,
    SessionMessage,
    SessionRecord,
    require_customer_facing_output,
)

__all__ = [
    "AgentInfo",
    "InvocationRequest",
    "InvocationResult",
    "MAX_LIVE_FRAMES",
    "MAX_REQUEST_BYTES",
    "MAX_SESSION_PAGE_SIZE",
    "MAX_TRANSCRIPT_PAGE_SIZE",
    "NEUTRAL_USER_ID",
    "NoCustomerFacingOutputError",
    "ResponseRequest",
    "RuntimeDriver",
    "RuntimeEvent",
    "SessionConflictError",
    "SessionMessage",
    "SessionRecord",
    "_read_request_body",
    "create_neutral_app",
    "create_neutral_router",
    "require_customer_facing_output",
]

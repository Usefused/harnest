"""Modular framework-neutral HTTP runtime kernel and pluggable route modules."""

from __future__ import annotations

from .app import NeutralAppBuilder, create_neutral_app, create_neutral_router
from .context import (
    MAX_LIVE_FRAMES,
    MAX_REQUEST_BYTES,
    MAX_SESSION_PAGE_SIZE,
    MAX_TRANSCRIPT_PAGE_SIZE,
    NEUTRAL_USER_ID,
    HttpContext,
    PlaygroundMountConfig,
    read_request_body,
)
from .registry import ModuleRegistry, RouteModule

__all__ = [
    "HttpContext",
    "MAX_LIVE_FRAMES",
    "MAX_REQUEST_BYTES",
    "MAX_SESSION_PAGE_SIZE",
    "MAX_TRANSCRIPT_PAGE_SIZE",
    "ModuleRegistry",
    "NEUTRAL_USER_ID",
    "NeutralAppBuilder",
    "PlaygroundMountConfig",
    "RouteModule",
    "create_neutral_app",
    "create_neutral_router",
    "read_request_body",
]

"""Shared ASGI middleware installation for neutral and framework-native servers."""

from __future__ import annotations

from collections.abc import Sequence
from typing import Any

from ..runtime_auth import Authenticator, install_authentication
from ..runtime_openapi import configure_openapi
from ..server_limits import install_request_size_limit
from ..server_transports import install_live_policy


def install_http_middleware(
    app: Any,
    *,
    max_request_bytes: int,
    live_enabled: bool,
    lifecycle_extensions: Sequence[Any],
    authenticator: Authenticator | None,
    openapi_enabled: bool,
) -> None:
    """Install Harnest's shared ASGI middleware stack in consistent security order."""

    # Defer importing http_lifecycle when no lifecycle hooks are registered.
    if lifecycle_extensions:
        from ..http_lifecycle import install_http_lifecycle

        install_http_lifecycle(app, lifecycle_extensions)
    # Authentication runs outside HTTP lifecycle hooks so interceptors observe
    # only the verified principal; request limits and live transport denials
    # wrap outermost so oversized bodies and disabled WebSockets fail fast.
    install_authentication(app, authenticator)
    install_request_size_limit(app, max_request_bytes)
    install_live_policy(app, live_enabled)
    configure_openapi(app, enabled=openapi_enabled)


__all__ = [
    "install_authentication",
    "install_http_middleware",
    "install_live_policy",
    "install_request_size_limit",
]

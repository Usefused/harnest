"""Public authentication contracts for application hooks and HTTP routes."""

from .runtime_auth import (
    ANONYMOUS_USER_ID, AnonymousAuthenticator, AuthenticationError,
    Authenticator, AuthPrincipal, ConnectionContext, active_principal,
    install_authentication, principal_for,
)

__all__ = [
    "ANONYMOUS_USER_ID", "AnonymousAuthenticator", "AuthenticationError",
    "Authenticator", "AuthPrincipal", "ConnectionContext", "active_principal",
    "install_authentication", "principal_for",
]

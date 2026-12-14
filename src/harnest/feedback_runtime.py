"""Resolve authored feedback policy and bind each answer to its original owner."""

from __future__ import annotations

import asyncio
from contextvars import ContextVar
from hashlib import sha256
import json
from pathlib import Path
import re
import secrets
import time
from typing import Any, Mapping, Sequence

from starlette.datastructures import MutableHeaders
from starlette.requests import HTTPConnection
from starlette.types import ASGIApp, Message, Receive, Scope, Send

from .feedback import Feedback, FeedbackKey, FeedbackStore, SQLiteFeedbackStore
from .feedback_hooks import FeedbackHooks
from .logging import get_logger
from .runtime_auth import ANONYMOUS_USER_ID, AnonymousAuthenticator, Authenticator

_AUDIT = get_logger("feedback.audit")
_BROWSER: ContextVar[str | None] = ContextVar("feedback_browser", default=None)


class _LocalBrowser:
    """Distinguish anonymous loopback browsers without changing agent identity."""

    def __init__(self, app: ASGIApp, *, cookie: str, lifetime: int) -> None:
        self.app = app
        self.cookie = cookie
        self.lifetime = lifetime

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        """Bind the initial browser to the turn, including live socket turns."""
        if scope["type"] not in {"http", "websocket"}:
            await self.app(scope, receive, send)
            return
        connection = HTTPConnection(scope)
        browser = connection.cookies.get(self.cookie, "")
        if not re.fullmatch("[0-9a-f]{64}", browser):
            browser = secrets.token_hex(32)

        async def respond(message: Message) -> None:
            """Refresh the cookie whenever a new feedback window can begin."""
            if message["type"] == "http.response.start" and scope["path"] in {
                "/agent",
                "/responses",
            }:
                headers = MutableHeaders(scope=message)
                headers.append(
                    "set-cookie",
                    f"{self.cookie}={browser}; Path=/; HttpOnly; SameSite=Strict; Max-Age={self.lifetime}",
                )
                headers["cache-control"] = "no-store"
            await send(message)

        token = _BROWSER.set(browser)
        try:
            await self.app(scope, receive, respond)
        finally:
            _BROWSER.reset(token)


class FeedbackRuntime:
    """Keep private owner keys and storage handles out of public form data."""

    def __init__(
        self,
        agent: str,
        policy: Feedback,
        store: FeedbackStore,
        listeners: Sequence[Any] = (),
    ) -> None:
        self.agent = agent
        self.policy = policy
        self.store = store
        self.hooks = FeedbackHooks(agent, store, listeners)

    def owner(self, user_id: str, session_id: str) -> str | None:
        """Use authenticated identity or a local cookie, never shared anonymity."""
        browser = _BROWSER.get() if user_id == ANONYMOUS_USER_ID else ""
        if browser is None:
            return None
        encoded = json.dumps([user_id, session_id, browser]).encode()
        return sha256(encoded).hexdigest()

    @staticmethod
    def browser_audience() -> str | None:
        """Scope unauthenticated local review to the initiating browser."""
        browser = _BROWSER.get()
        return sha256(browser.encode()).hexdigest() if browser else None

    def key(
        self, response_id: str, user_id: str, session_id: str
    ) -> FeedbackKey | None:
        """Capture both ownership and review scope before a suspended turn resumes."""
        owner = self.owner(user_id, session_id)
        if owner is None:
            return None
        return FeedbackKey(
            self.agent, response_id, owner, self.browser_audience() or ""
        )

    async def complete(self, key: FeedbackKey) -> None:
        """Bound durable registration so storage faults cannot fail an answer."""
        expires = int(time.time()) + self.policy.retention_days * 86400
        try:
            inserted = await asyncio.wait_for(
                self.store.register(key, expires), timeout=0.5
            )
        except Exception:
            _AUDIT.warning(
                "feedback.register",
                operation="register",
                trigger="runtime",
                outcome="failed",
            )
            return
        if inserted:
            _AUDIT.info(
                "feedback.register",
                operation="register",
                trigger="runtime",
                outcome="committed",
            )


def _resolve_store(
    policy: Feedback, stores: Mapping[str, Any], local: Path | None
) -> FeedbackStore:
    """Only the loopback CLI may implicitly allocate a private local database."""
    if policy.store is not None:
        store = stores.get(policy.store)
        if not isinstance(store, FeedbackStore):
            raise ValueError("feedback requires a registered FeedbackStore")
        return store
    if local is None:
        raise ValueError("deployed feedback requires a named feedback store")
    project = sha256(str(local.resolve()).encode()).hexdigest()
    return SQLiteFeedbackStore(
        Path.home() / ".harnest" / "feedback" / f"{project}.sqlite3"
    )


def configure_feedback(
    app: Any,
    agent: str,
    listeners: Sequence[Any],
    stores: Mapping[str, Any],
    authenticator: Authenticator | None,
    playground: bool,
) -> FeedbackRuntime | None:
    """Resolve one policy on server construction for either runtime host."""
    from .playground_authoring import configured_eval_workspace

    local = configured_eval_workspace()
    factory = next(
        (item.callback for item in listeners if item.phase == "feedback_configure"),
        None,
    )
    if factory is None and not (local and playground):
        return None
    policy = factory() if factory else Feedback()
    if not isinstance(policy, Feedback):
        raise TypeError("@lifecycle.feedback.configure must return Feedback")
    if not policy.enabled:
        return None
    _configure_owner(app, authenticator, local, policy.retention_days)
    runtime = FeedbackRuntime(
        agent, policy, _resolve_store(policy, stores, local), listeners
    )
    app.state.feedback_hooks = runtime.hooks
    return runtime


def _configure_owner(
    app: Any, authenticator: Authenticator | None, local: Path | None, days: int
) -> None:
    """Require a verified principal outside the local CLI."""
    if authenticator is None or isinstance(authenticator, AnonymousAuthenticator):
        if local is None:
            raise ValueError("deployed feedback requires authentication")
        name = sha256(str(local).encode()).hexdigest()[:16]
        app.add_middleware(
            _LocalBrowser, cookie=f"harnest_feedback_{name}", lifetime=days * 86400
        )

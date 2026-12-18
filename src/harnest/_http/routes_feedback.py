"""Optional user feedback and reviewer inbox HTTP route module."""

from __future__ import annotations

from typing import Any, Mapping

from .context import HttpContext


class FeedbackRoutes:
    """Mount feedback submission and reviewer inbox routes when feedback is configured."""

    name = "feedback"

    def is_enabled(self, ctx: HttpContext) -> bool:
        """Mount feedback routes only when a FeedbackRuntime is configured."""

        return ctx.feedback is not None

    def endpoints(self, ctx: HttpContext) -> Mapping[str, str]:
        """Advertise feedback and optional inbox endpoints on /agent."""

        if ctx.feedback is None:
            return {}
        from ..feedback_types import FeedbackInbox

        advertised = {"feedback": "/responses/{responseId}/feedback"}
        if isinstance(ctx.feedback.store, FeedbackInbox):
            advertised["feedbackInbox"] = "/feedback/inbox"
        return advertised

    def metadata(self, ctx: HttpContext) -> Mapping[str, Any]:
        """Expose public feedback Playground toggle metadata without leaking stores."""

        if ctx.feedback is None:
            return {}
        return {"feedback": {"playground": ctx.feedback.policy.playground}}

    def mount(self, router: Any, ctx: HttpContext) -> None:
        """Lazily import feedback_http and mount its owner-scoped routes."""

        from ..feedback_http import mount_feedback

        mount_feedback(router, ctx.feedback, ctx.read_json)

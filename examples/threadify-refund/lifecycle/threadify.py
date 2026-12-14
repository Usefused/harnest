"""Correlate refund sessions using the installed Threadify extension."""

from harnest import lifecycle
from harnest.extensions.threadify import ThreadifyTelemetry, threadify

business = ThreadifyTelemetry(
    service_name="refund-agent",
)


threadify.telemetry = business


@lifecycle.telemetry_exporter
def telemetry():
    """Export only session-linked business spans to Threadify."""
    return business.telemetry_exporter()


@lifecycle.session.created
async def session_created(info, session):
    """Create or recover the thread after session persistence succeeds."""
    await business.session_created(info, session)


@lifecycle.agent.before
async def invocation(active, request):
    """Link existing sessions and all supported invocation transports."""
    return await business.before_invocation(active, request)

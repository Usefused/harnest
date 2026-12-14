"""Copy into an agent's lifecycle/ directory to opt into Threadify."""

from harnest import lifecycle
from harnest.extensions.threadify import BusinessFilter, ThreadifyTelemetry, threadify

business = ThreadifyTelemetry(
    service_name="support-agent",
    business_tools=("lookup_order", "issue_refund"),
    filter=BusinessFilter(attributes=("order.id", "ticket.category")),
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


@lifecycle.http.scope
def request_scope(active, request):
    """Keep request correlation active until streaming finishes."""
    return business.request_scope(active, request)


@lifecycle.http.after
def response(active, head):
    """Record handled HTTP failures without response data."""
    return business.after_http(active, head)


@lifecycle.tool.after
def tool_completed(active, result):
    """Export selected business-tool outcomes without result payloads."""
    return business.tool_completed(active, result)


@lifecycle.tool.on_error
def tool_failed(active, error):
    """Export selected business-tool failures without exception text."""
    business.tool_failed(active, error)

"""Tools of the original agent."""

from harnest.sdk import tool


@tool
def lookup_order(ctx, order: str) -> dict:
    """Find an order."""
    return {"order": order, "status": "shipped", "session": ctx.session_id, "user": ctx.principal}


@tool(approval="Refund order {order}?")
def refund_order(order: str) -> str:
    """Return the money for an order."""
    return f"refunded {order}"

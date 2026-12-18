"""Give money back, but only after a person agrees."""

from harnest.agent import tool
from harnest.agent.approval import require_human_approval
from harnest.lib import shop


@tool
@require_human_approval(message="Refund order {order_id}?")
async def refund(order_id: str) -> str:
    """Refund an order in full."""
    await shop.call("refund", order_id)
    return f"{order_id} is refunded"

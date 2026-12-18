"""An ordinary tool: the durable agent records its result without any steps."""

from harnest.agent import tool
from harnest.lib import shop


@tool
async def reserve(order_id: str) -> str:
    """Reserve the stock for an order."""
    await shop.call("reserve", order_id)
    return f"{order_id} is reserved"

"""Wait days for a courier without holding the request open."""

from datetime import timedelta

from harnest import durable
from harnest.lib import shop


@durable.tool
async def deliver(order_id: str) -> str:
    """Send an order and wait until the courier delivers it."""
    await durable.step("book", shop.call, "book", order_id)
    try:
        answer = await durable.wait_for_signal("delivered", timeout=timedelta(days=3))
    except TimeoutError:
        return f"{order_id} got lost"
    await durable.step("notify", shop.call, "notify", order_id)
    return f"{order_id} was signed by {answer['signed_by']}"

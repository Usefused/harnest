"""Take a payment in two recorded steps."""

from harnest import context, durable
from harnest.lib import shop


@durable.tool
async def pay(order_id: str) -> str:
    """Charge the customer for an order and send the receipt."""
    await durable.step(
        "charge", shop.call, "charge", order_id, idempotency_key=f"{context.idempotency_key}:charge"
    )
    await durable.step("receipt", shop.call, "receipt", order_id)
    return f"{order_id} is paid"

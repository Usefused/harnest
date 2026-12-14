from harnest.agent import tool


@tool
def lookup_order(order_id: str) -> dict[str, object]:
    """Return an order's status and total in pence."""

    orders = {"A1": 2_500, "B2": 25_000}
    if order_id not in orders:
        return {"error": f"No order {order_id}."}
    return {"order_id": order_id, "status": "delivered", "total_pence": orders[order_id]}

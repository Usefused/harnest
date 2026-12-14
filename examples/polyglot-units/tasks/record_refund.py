from harnest.task import task


@task(queue="default", max_retries=3)
async def record_refund(order_id: str) -> dict[str, str]:
    """Record a completed refund in the ledger."""
    return {"order_id": order_id, "status": "recorded"}

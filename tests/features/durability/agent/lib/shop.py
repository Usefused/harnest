"""The shop's own services. They run outside the agent, so they survive its crashes."""

import os

import httpx


async def call(service: str, order_id: str, idempotency_key: str | None = None) -> str:
    """Ask one shop service to act on an order."""
    async with httpx.AsyncClient(timeout=60) as client:
        answer = await client.post(
            f"{os.environ['SHOP_URL']}/shop/{service}",
            json={"order": order_id, "idempotency_key": idempotency_key},
        )
        answer.raise_for_status()
        return answer.json()["reference"]

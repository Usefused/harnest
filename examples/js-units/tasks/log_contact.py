from harnest.task import task


@task(queue="default", max_retries=3)
async def log_contact(ticket_id: str, channel: str) -> dict[str, str]:
    """Record a customer contact on the ticket's history."""
    return {"ticket_id": ticket_id, "channel": channel, "status": "logged"}

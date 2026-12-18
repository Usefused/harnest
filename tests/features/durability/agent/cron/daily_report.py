"""Build the morning report once, on whichever server is up."""

from harnest import durable
from harnest.lib import shop


@durable.cron("0 9 * * *", max_retries=3)
async def daily_report() -> str:
    """Build the report that the shop reads in the morning."""
    return await durable.step("report", shop.call, "report", "all")

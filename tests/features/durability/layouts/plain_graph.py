"""A plain graph around the durable order desk. Only the desk survives a crash."""

from harnest.graph import START, Edge, Event, Graph
from harnest.lib import shop


async def intake(request: str) -> str:
    """Write the request into the shop's log before anyone works on it."""
    await shop.call("intake", request)
    return request


def summary(answer: str) -> Event:
    """Tell the customer what the desk did."""
    return Event(message=f"Summary: {answer}")


root_agent = Graph(
    name="shop",
    nodes={"intake": intake, "orders": "orders", "summary": summary},
    edges=(Edge(START, "intake"), Edge("intake", "orders"), Edge("orders", "summary")),
)

from harnest.agent import tool


@tool
def lookup_ticket(ticket_id: str) -> dict[str, object]:
    """Return a support ticket's customer, subject, and status."""

    tickets = {
        "T-100": {"customer": "Ada", "subject": "Late delivery", "status": "open"},
        "T-200": {"customer": "Grace", "subject": "Damaged item", "status": "open"},
    }
    if ticket_id not in tickets:
        return {"error": f"No ticket {ticket_id}."}
    return {"ticket_id": ticket_id, **tickets[ticket_id]}

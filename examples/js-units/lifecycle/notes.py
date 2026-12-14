from harnest import lifecycle


class TicketNotes:
    """Resolution notes per ticket, kept in memory for local runs."""

    def __init__(self) -> None:
        self._notes: dict[str, list[str]] = {}

    async def start(self) -> None:
        return None

    async def close(self) -> None:
        return None

    async def add(self, ticket_id: str, note: str) -> list[str]:
        """Record a note and return every note on the ticket."""

        self._notes.setdefault(ticket_id, []).append(note)
        return list(self._notes[ticket_id])


@lifecycle.storage.custom("ticket_notes")
def ticket_notes() -> TicketNotes:
    """Expose the notes to Python and TypeScript units as ticket_notes."""

    return TicketNotes()

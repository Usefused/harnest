"""Ticket shapes shared by the Python and TypeScript units."""

from typing import Literal

from pydantic import BaseModel, Field


class Ticket(BaseModel):
    """A support ticket as lookup_ticket returns it."""

    ticket_id: str
    customer: str
    subject: str
    status: Literal["open", "closed"]


class Resolution(BaseModel):
    """How a ticket was resolved."""

    summary: str = Field(min_length=1, description="What fixed the problem")
    refund_pence: int | None = Field(default=None, ge=0, description="Any refund given, in pence")

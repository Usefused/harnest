"""Typed feedback forms, votes and the storage contract for completed answers."""

from __future__ import annotations

from dataclasses import dataclass
from typing import Literal, Protocol, runtime_checkable

from pydantic import BaseModel, ConfigDict, Field, model_validator
from pydantic.dataclasses import dataclass as validated
from typing_extensions import Self

_STRICT = ConfigDict(strict=True, extra="forbid", hide_input_in_errors=True)


@validated(frozen=True, config=_STRICT)
class Reason:
    """Stable client-facing code and fallback label for a rating choice."""

    code: str = Field(pattern=r"^[a-z][a-z0-9_-]{0,63}$")
    label: str = Field(pattern=r"\S", max_length=200)


@validated(frozen=True, config=_STRICT, kw_only=True)
class Feedback:
    """Agent-owned collection policy returned by @lifecycle.feedback.configure."""

    enabled: bool = True
    playground: bool = True
    store: str | None = Field(default=None, pattern=r"^[A-Za-z][A-Za-z0-9._~-]{0,63}$")
    retention_days: int = Field(default=30, ge=1, le=36500)
    prompt: str = Field(default="Was this helpful?", pattern=r"\S", max_length=500)
    positive_label: str = Field(default="Helpful", pattern=r"\S", max_length=200)
    negative_label: str = Field(default="Not helpful", pattern=r"\S", max_length=200)
    positive_reasons: tuple[Reason, ...] = (
        Reason("helpful", "Helpful"),
        Reason("resolved", "Resolved my issue"),
    )
    negative_reasons: tuple[Reason, ...] = (
        Reason("incorrect_answer", "Incorrect answer"),
        Reason("incomplete", "Incomplete answer"),
        Reason("wrong_tool", "Wrong tool"),
        Reason("too_slow", "Too slow"),
    )
    require_reason_on_positive: bool = False
    require_reason_on_negative: bool = False
    allow_comments: bool = False
    allow_corrections: bool = False
    max_comment_length: int = Field(default=2000, ge=1, le=2000)
    max_correction_length: int = Field(default=2000, ge=1, le=2000)

    @model_validator(mode="after")
    def _check_choices(self) -> Self:
        """Reject forms where a client cannot choose one unambiguous reason."""
        for reasons, required in (
            (self.positive_reasons, self.require_reason_on_positive),
            (self.negative_reasons, self.require_reason_on_negative),
        ):
            if required and not reasons:
                raise ValueError("a required feedback reason needs at least one choice")
            if len({reason.code for reason in reasons}) != len(reasons):
                raise ValueError("feedback reason codes must be unique per rating")
        return self


class Vote(BaseModel):
    """One complete replacement vote, with no client-supplied ownership fields."""

    model_config = ConfigDict(
        strict=True, extra="forbid", hide_input_in_errors=True, frozen=True
    )
    rating: Literal["positive", "negative"]
    reason: str | None = Field(default=None, max_length=64)
    comment: str | None = Field(default=None, max_length=2000, pattern=r"\S")
    correction: str | None = Field(default=None, max_length=2000, pattern=r"\S")


@dataclass(frozen=True, slots=True)
class FeedbackKey:
    """A response scoped to the agent and a digest of its user and session."""

    agent: str
    response_id: str
    owner: str
    audience: str = ""


@dataclass(frozen=True, slots=True)
class FeedbackState:
    """Current vote and revision, expiring at an absolute Unix timestamp."""

    vote: Vote | None
    revision: int
    expires_at: int


class StaleFeedback(Exception):
    """The supplied revision no longer matches the stored vote."""


@runtime_checkable
class FeedbackStore(Protocol):
    """Atomic storage for a named @lifecycle.storage.custom provider."""

    async def start(self) -> None:
        """Open the store."""
        ...

    async def close(self) -> None:
        """Release the store."""
        ...

    async def register(self, key: FeedbackKey, expires_at: int) -> bool:
        """Insert a never-before-seen answer. Return whether inserted."""
        ...

    async def read(self, key: FeedbackKey) -> FeedbackState:
        """Return the scoped unexpired state or raise KeyError."""
        ...

    async def read_many(
        self, agent: str, owner: str, response_ids: tuple[str, ...]
    ) -> dict[str, FeedbackState]:
        """Fetch an owned transcript page in one query, omitting missing rows."""
        ...

    async def replace(
        self, key: FeedbackKey, vote: Vote | None, revision: int | None
    ) -> FeedbackState:
        """Atomically mutate on a matching revision or raise StaleFeedback.

        Raise KeyError on missing or expired references. An identical vote
        preserves the revision. Withdrawal increments it and erases the vote.
        """
        ...


@dataclass(frozen=True, slots=True)
class FeedbackQuery:
    """Agent-scoped inbox filters with a stable newest-first page boundary."""

    agent: str
    audience: str
    rating: Literal["positive", "negative"] | None = None
    reason: str | None = None
    reviewed: bool | None = None
    since: int | None = None
    until: int | None = None
    before: tuple[int, str] | None = None
    limit: int = 25


@dataclass(frozen=True, slots=True)
class FeedbackItem:
    """A reviewable vote with its last change in Unix milliseconds."""

    response_id: str
    revision: int
    updated_at: int
    reviewed: bool
    vote: Vote


@dataclass(frozen=True, slots=True)
class FeedbackPage:
    """Filtered inbox with totals across the selected response cohort."""

    items: tuple[FeedbackItem, ...]
    more: bool
    eligible: int
    positive: int
    negative: int
    pending: int


@runtime_checkable
class FeedbackInbox(Protocol):
    """Optional cross-response review capability for feedback providers."""

    async def inbox(self, query: FeedbackQuery) -> FeedbackPage:
        """Filter and paginate in the datastore, excluding withdrawn votes."""
        ...

    async def review(
        self, agent: str, audience: str, response_id: str, revision: int, reviewed: bool
    ) -> None:
        """Review exactly the visible revision, raising StaleFeedback on change."""
        ...


class FeedbackRejected(Exception):
    """Signal an application veto from a before hook without exposing its message."""


@dataclass(frozen=True, slots=True)
class FeedbackContext:
    """Minimal callback context, independent of the original HTTP request."""

    agent: str
    response_id: str
    event_id: str | None = None
    attempt: int = 1


@dataclass(frozen=True, slots=True)
class FeedbackEvent:
    """Committed vote change with stable codes and no user-supplied text."""

    kind: Literal["created", "updated", "withdrawn"]
    revision: int
    rating: Literal["positive", "negative"] | None
    reason: str | None


@dataclass(frozen=True, slots=True)
class FeedbackFailure:
    """Sanitized feedback processing failure passed to error observers."""

    phase: Literal["before", "store", "after"]
    error_type: str


@dataclass(frozen=True, slots=True)
class FeedbackDelivery:
    """One leased notification for one stable listener identity."""

    context: FeedbackContext
    event: FeedbackEvent
    listener: str
    lease: str


@runtime_checkable
class FeedbackOutbox(Protocol):
    """Optional durable delivery capability required for feedback.after hooks."""

    async def replace_and_enqueue(
        self,
        key: FeedbackKey,
        vote: Vote | None,
        revision: int | None,
        listeners: tuple[str, ...],
    ) -> FeedbackState:
        """Commit the change and one notification per listener atomically."""
        ...

    async def claim(
        self, agent: str, listeners: tuple[str, ...]
    ) -> FeedbackDelivery | None:
        """Lease the next due event, respecting per-listener revision order."""
        ...

    async def finish(self, delivery: FeedbackDelivery, success: bool) -> bool:
        """Acknowledge or schedule retry only while the lease is current."""
        ...

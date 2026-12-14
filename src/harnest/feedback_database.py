"""Shared transactional vote, reviewer inbox and delivery semantics for SQL stores."""

from __future__ import annotations

from abc import ABC, abstractmethod
from collections.abc import Sequence
from contextlib import AbstractAsyncContextManager
import time
from typing import Any
from uuid import uuid4

from ._sql_transactions import Query
from .feedback_types import (
    FeedbackContext,
    FeedbackDelivery,
    FeedbackEvent,
    FeedbackItem,
    FeedbackKey,
    FeedbackPage,
    FeedbackQuery,
    FeedbackState,
    StaleFeedback,
    Vote,
)
from .logging import get_logger

_AUDIT = get_logger("feedback.audit")
_MAX_ATTEMPTS = 5
_SCHEMA = """
CREATE TABLE IF NOT EXISTS harnest_feedback (
    agent TEXT NOT NULL, response TEXT NOT NULL, owner TEXT NOT NULL,
    expires BIGINT NOT NULL, revision BIGINT NOT NULL DEFAULT 0, vote TEXT,
    audience TEXT NOT NULL, created BIGINT NOT NULL, updated BIGINT NOT NULL DEFAULT 0,
    reviewed INTEGER NOT NULL DEFAULT 0, rating TEXT, reason TEXT,
    PRIMARY KEY (agent, response)
);
CREATE INDEX IF NOT EXISTS harnest_feedback_expiry ON harnest_feedback(expires);
CREATE INDEX IF NOT EXISTS harnest_feedback_inbox ON harnest_feedback(agent,audience,updated DESC,response DESC) WHERE vote IS NOT NULL;
CREATE INDEX IF NOT EXISTS harnest_feedback_cohort ON harnest_feedback(agent,audience,created);
CREATE TABLE IF NOT EXISTS harnest_feedback_outbox (
    id TEXT PRIMARY KEY, agent TEXT NOT NULL, response TEXT NOT NULL,
    listener TEXT NOT NULL, revision BIGINT NOT NULL, kind TEXT NOT NULL,
    rating TEXT, reason TEXT, due BIGINT NOT NULL, attempts INTEGER NOT NULL DEFAULT 0,
    lease TEXT, failed INTEGER NOT NULL DEFAULT 0,
    FOREIGN KEY (agent,response) REFERENCES harnest_feedback(agent,response) ON DELETE CASCADE,
    UNIQUE(agent,response,listener,revision)
);
CREATE INDEX IF NOT EXISTS harnest_feedback_due ON harnest_feedback_outbox(agent,failed,due);
"""


def _markers(count: int) -> str:
    """Generate placeholders without interpolating identifiers from clients."""
    return ",".join("?" for _ in range(count))


def _state(row: Sequence[Any]) -> FeedbackState:
    """Decode the single canonical vote format used by both backends."""
    return FeedbackState(
        Vote.model_validate_json(row[0]) if row[0] else None, row[1], row[2]
    )


def _cohort(query: FeedbackQuery) -> tuple[str, list[Any]]:
    """Keep response count and vote totals scoped to the same creation interval."""
    where = "agent=? AND audience=? AND expires>?"
    args: list[Any] = [query.agent, query.audience, int(time.time())]
    for operator, bound in ((">=", query.since), ("<", query.until)):
        if bound is not None:
            where += f" AND created{operator}?"
            args.append(bound)
    return where, args


def _page_sql(
    query: FeedbackQuery, where: str, args: list[Any]
) -> tuple[str, list[Any]]:
    """Use a deterministic keyset and one extra row instead of counting every match."""
    where += " AND vote IS NOT NULL"
    for column, value in (
        ("rating", query.rating),
        ("reason", query.reason),
        ("reviewed", query.reviewed),
    ):
        if value is not None:
            where += f" AND {column}=?"
            args.append(int(value) if column == "reviewed" else value)
    if query.before is not None:
        where += " AND (updated,response)<(?,?)"
        args.extend(query.before)
    args.append(query.limit + 1)
    return (
        "SELECT response,revision,updated,reviewed,vote FROM harnest_feedback WHERE "
        + where
        + " ORDER BY updated DESC,response DESC LIMIT ?",
        args,
    )


async def _enqueue(
    db: Query,
    key: FeedbackKey,
    old: FeedbackState,
    vote: Vote | None,
    listeners: tuple[str, ...],
) -> None:
    """Queue only non-text facts inside the vote transaction, in one batch."""
    if not listeners:
        return
    kind = "withdrawn" if vote is None else ("updated" if old.vote else "created")
    args: list[Any] = []
    for listener in listeners:
        args.extend(
            (
                uuid4().hex,
                key.agent,
                key.response_id,
                listener,
                old.revision + 1,
                kind,
                vote.rating if vote else None,
                vote.reason if vote else None,
                int(time.time()),
            )
        )
    await db(
        "INSERT INTO harnest_feedback_outbox(id,agent,response,listener,revision,kind,rating,reason,due) VALUES "
        + ",".join("(?,?,?,?,?,?,?,?,?)" for _ in listeners),
        *args,
    )


class FeedbackDatabase(ABC):
    """Share the domain contract while each provider owns its connection lifecycle."""

    _row_lock = ""
    _claim_lock = ""

    @abstractmethod
    def _transaction(self, *, write: bool) -> AbstractAsyncContextManager[Query]:
        """Acquire a connection that commits only after the body succeeds."""
        ...

    async def register(self, key: FeedbackKey, expires_at: int) -> bool:
        """Prune expired answers and preserve initial ownership across retries."""
        now = int(time.time())
        async with self._transaction(write=True) as db:
            removed = await db(
                "DELETE FROM harnest_feedback WHERE (agent,response) IN "
                "(SELECT agent,response FROM harnest_feedback WHERE expires<=? "
                "ORDER BY expires LIMIT 100) RETURNING 1",
                now,
            )
            inserted = await db(
                "INSERT INTO harnest_feedback(agent,response,owner,expires,audience,created) "
                "VALUES(?,?,?,?,?,?) ON CONFLICT(agent,response) DO NOTHING RETURNING 1",
                key.agent,
                key.response_id,
                key.owner,
                expires_at,
                key.audience,
                now,
            )
        if removed:
            _AUDIT.info(
                "feedback.prune",
                operation="prune",
                trigger="runtime",
                outcome="committed",
            )
        return bool(inserted)

    async def _current(self, db: Query, key: FeedbackKey, lock: bool) -> FeedbackState:
        """Lock before checking revision to serialize concurrent editors."""
        rows = await db(
            "SELECT vote,revision,expires FROM harnest_feedback "
            "WHERE agent=? AND response=? AND owner=? AND expires>?"
            + (self._row_lock if lock else ""),
            key.agent,
            key.response_id,
            key.owner,
            int(time.time()),
        )
        if not rows:
            raise KeyError("response not found")
        return _state(rows[0])

    async def read(self, key: FeedbackKey) -> FeedbackState:
        """Read exactly one owner-scoped unexpired response."""
        async with self._transaction(write=False) as db:
            return await self._current(db, key, False)

    async def read_many(
        self, agent: str, owner: str, response_ids: tuple[str, ...]
    ) -> dict[str, FeedbackState]:
        """Load one bounded transcript page without revealing ownership misses."""
        if not response_ids:
            return {}
        async with self._transaction(write=False) as db:
            rows = await db(
                "SELECT response,vote,revision,expires FROM harnest_feedback "
                f"WHERE agent=? AND owner=? AND expires>? AND response IN ({_markers(len(response_ids))})",
                agent,
                owner,
                int(time.time()),
                *response_ids,
            )
        return {row[0]: _state(row[1:]) for row in rows}

    async def replace(
        self, key: FeedbackKey, vote: Vote | None, revision: int | None
    ) -> FeedbackState:
        """Save without scheduling notifications when no listeners are configured."""
        return await self.replace_and_enqueue(key, vote, revision, ())

    async def replace_and_enqueue(
        self,
        key: FeedbackKey,
        vote: Vote | None,
        revision: int | None,
        listeners: tuple[str, ...],
    ) -> FeedbackState:
        """Reopen changed votes for review and commit their notifications together."""
        async with self._transaction(write=True) as db:
            old = await self._current(db, key, True)
            if revision is not None and revision != old.revision:
                raise StaleFeedback
            if vote == old.vote:
                return old
            await db(
                "UPDATE harnest_feedback SET vote=?,revision=revision+1,updated=?,reviewed=0,rating=?,reason=? "
                "WHERE agent=? AND response=? AND owner=?",
                vote.model_dump_json() if vote else None,
                int(time.time() * 1000),
                vote.rating if vote else None,
                vote.reason if vote else None,
                key.agent,
                key.response_id,
                key.owner,
            )
            await _enqueue(db, key, old, vote, listeners)
            return FeedbackState(vote, old.revision + 1, old.expires_at)

    async def inbox(self, query: FeedbackQuery) -> FeedbackPage:
        """Read scoped cohort totals and a filtered page in two set-based queries."""
        if not 1 <= query.limit <= 100:
            raise ValueError("feedback limit must be between 1 and 100")
        where, args = _cohort(query)
        async with self._transaction(write=False) as db:
            totals = await db(
                "SELECT COUNT(*),COUNT(CASE WHEN rating='positive' THEN 1 END),"
                "COUNT(CASE WHEN rating='negative' THEN 1 END),"
                "COUNT(CASE WHEN vote IS NOT NULL AND reviewed=0 THEN 1 END) "
                "FROM harnest_feedback WHERE " + where,
                *args,
            )
            sql, params = _page_sql(query, where, args)
            rows = await db(sql, *params)
        items = tuple(
            FeedbackItem(r[0], r[1], r[2], bool(r[3]), Vote.model_validate_json(r[4]))
            for r in rows[: query.limit]
        )
        return FeedbackPage(items, len(rows) > query.limit, *totals[0])

    async def review(
        self, agent: str, audience: str, response_id: str, revision: int, reviewed: bool
    ) -> None:
        """Compare the vote version before changing reviewer state."""
        async with self._transaction(write=True) as db:
            rows = await db(
                "SELECT revision FROM harnest_feedback WHERE agent=? AND audience=? AND response=? "
                "AND expires>? AND vote IS NOT NULL" + self._row_lock,
                agent,
                audience,
                response_id,
                int(time.time()),
            )
            if not rows:
                raise KeyError("vote not found")
            if rows[0][0] != revision:
                raise StaleFeedback
            await db(
                "UPDATE harnest_feedback SET reviewed=? WHERE agent=? AND response=?",
                int(reviewed),
                agent,
                response_id,
            )

    async def claim(
        self, agent: str, listeners: tuple[str, ...]
    ) -> FeedbackDelivery | None:
        """Lease one ready event without overtaking earlier changes for this listener."""
        if not listeners:
            return None
        now = int(time.time())
        lease = uuid4().hex
        async with self._transaction(write=True) as db:
            rows = await db(
                "SELECT e.id,e.response,e.listener,e.kind,e.revision,e.rating,e.reason,e.attempts "
                "FROM harnest_feedback_outbox e JOIN harnest_feedback f ON f.agent=e.agent AND f.response=e.response "
                f"WHERE e.agent=? AND e.listener IN ({_markers(len(listeners))}) AND e.failed=0 AND e.due<=? AND f.expires>? "
                "AND NOT EXISTS (SELECT 1 FROM harnest_feedback_outbox prior WHERE prior.agent=e.agent "
                "AND prior.response=e.response AND prior.listener=e.listener AND prior.revision<e.revision AND prior.failed=0) "
                "ORDER BY e.due,e.id LIMIT 1" + self._claim_lock,
                agent,
                *listeners,
                now,
                now,
            )
            if not rows:
                return None
            event_id, response, listener, kind, revision, rating, reason, attempts = (
                rows[0]
            )
            await db(
                "UPDATE harnest_feedback_outbox SET lease=?,due=?,attempts=attempts+1 WHERE id=?",
                lease,
                now + 30,
                event_id,
            )
        return FeedbackDelivery(
            FeedbackContext(agent, response, event_id, attempts + 1),
            FeedbackEvent(kind, revision, rating, reason),
            listener,
            lease,
        )

    async def finish(self, delivery: FeedbackDelivery, success: bool) -> bool:
        """Fence acknowledgements after a crash and bound exponential retries."""
        ctx = delivery.context
        async with self._transaction(write=True) as db:
            if success:
                rows = await db(
                    "DELETE FROM harnest_feedback_outbox WHERE id=? AND lease=? RETURNING 1",
                    ctx.event_id,
                    delivery.lease,
                )
            else:
                rows = await db(
                    "UPDATE harnest_feedback_outbox SET lease=NULL,due=?,failed=? WHERE id=? AND lease=? RETURNING 1",
                    int(time.time()) + 2 ** min(ctx.attempt, 5),
                    int(ctx.attempt >= _MAX_ATTEMPTS),
                    ctx.event_id,
                    delivery.lease,
                )
        return bool(rows)

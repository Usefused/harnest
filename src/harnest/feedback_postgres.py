"""PostgreSQL pool, schema and row locks for multi-replica feedback."""

from __future__ import annotations

from ._sql_transactions import PostgresTransactions
from .feedback_database import FeedbackDatabase, _SCHEMA


class PostgresFeedbackStore(PostgresTransactions, FeedbackDatabase):
    """Share votes, reviewer state and durable events between runtime replicas."""

    _row_lock = " FOR UPDATE"
    _claim_lock = " FOR UPDATE OF e SKIP LOCKED"

    _schema = _SCHEMA
    _schema_lock = 489867841435466310
    _checks = (
        "SELECT agent,response,owner,expires,revision,vote,audience,created,updated,reviewed,rating,reason FROM harnest_feedback LIMIT 0",
        "SELECT id,agent,response,listener,revision,kind,rating,reason,due,attempts,lease,failed FROM harnest_feedback_outbox LIMIT 0",
    )

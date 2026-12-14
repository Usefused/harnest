"""SQLite persistence and upgrade path for single-host feedback."""

from __future__ import annotations

import sqlite3

from ._sql_transactions import SQLiteTransactions
from .feedback_database import FeedbackDatabase, _SCHEMA


def _migrate(db: sqlite3.Connection) -> None:
    """Upgrade the original vote table atomically without granting anonymous review."""
    if not db.execute(
        "SELECT 1 FROM sqlite_master WHERE type='table' AND name='feedback'"
    ).fetchone():
        return
    db.execute(
        "INSERT INTO harnest_feedback(agent,response,owner,expires,revision,vote,audience,created,rating,reason) "
        "SELECT agent,response,owner,expires,revision,vote,'',0,json_extract(vote,'$.rating'),"
        "json_extract(vote,'$.reason') FROM feedback"
    )
    db.execute("DROP TABLE feedback")


class SQLiteFeedbackStore(SQLiteTransactions, FeedbackDatabase):
    """Persist feedback and leased hook events in a private local database."""

    _schema = _SCHEMA
    _migrate = staticmethod(_migrate)

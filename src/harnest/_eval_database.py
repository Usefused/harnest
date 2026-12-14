"""Shared SQLite and PostgreSQL storage for captures, online scores and judge budgets."""

from __future__ import annotations

from abc import ABC, abstractmethod
from collections.abc import Mapping
from contextlib import AbstractAsyncContextManager
from datetime import datetime
import json
from pathlib import Path
import re
import time
from typing import Any

from ._eval_online_types import EvaluationPage, EvaluationResult, bounded, _code
from ._sql_transactions import PostgresTransactions, Query, SQLiteTransactions
from .eval_capture import CaptureRecord, _utc
from .logging import get_logger

_AUDIT = get_logger("eval.online.audit")
_SCHEMA = """
CREATE TABLE IF NOT EXISTS harnest_captures (
    space TEXT NOT NULL, id TEXT NOT NULL, conversation TEXT, captured BIGINT NOT NULL,
    expires BIGINT NOT NULL, payload TEXT NOT NULL, PRIMARY KEY(space,id)
);
CREATE INDEX IF NOT EXISTS harnest_capture_recent ON harnest_captures(space,captured DESC,id DESC);
CREATE INDEX IF NOT EXISTS harnest_capture_chat ON harnest_captures(space,conversation,captured,id);
CREATE INDEX IF NOT EXISTS harnest_capture_expiry ON harnest_captures(space,expires);
CREATE TABLE IF NOT EXISTS harnest_online (
    space TEXT NOT NULL, agent TEXT NOT NULL, response TEXT NOT NULL,
    completed BIGINT NOT NULL, revision TEXT NOT NULL, reason TEXT NOT NULL, mode TEXT NOT NULL,
    selected INTEGER NOT NULL, scored INTEGER NOT NULL, errors INTEGER NOT NULL,
    expires BIGINT NOT NULL, payload TEXT NOT NULL, PRIMARY KEY(space,agent,response)
);
CREATE INDEX IF NOT EXISTS harnest_online_recent ON harnest_online(space,agent,completed DESC,response DESC);
CREATE INDEX IF NOT EXISTS harnest_online_revision ON harnest_online(space,agent,revision,completed DESC,response DESC);
CREATE INDEX IF NOT EXISTS harnest_online_mode ON harnest_online(space,agent,mode,completed DESC,response DESC);
CREATE INDEX IF NOT EXISTS harnest_online_expiry ON harnest_online(space,expires);
CREATE TABLE IF NOT EXISTS harnest_judge_budget (
    space TEXT NOT NULL, agent TEXT NOT NULL, day BIGINT NOT NULL, used INTEGER NOT NULL,
    PRIMARY KEY(space,agent,day)
);
"""


def _page_boundary(cursor: str) -> tuple[int, str]:
    """Validate a keyset marker before binding it as SQL parameters."""
    if not re.fullmatch(r"[0-9]{1,18}:[A-Za-z0-9_.~-]{1,256}", cursor):
        raise ValueError("invalid online evaluation cursor")
    timestamp, identity = cursor.split(":", 1)
    return int(timestamp), identity


class _EvaluationDatabase(ABC):
    """Keep every operation within one explicitly named deployment namespace."""

    @abstractmethod
    def _transaction(self, *, write: bool) -> AbstractAsyncContextManager[Query]:
        """Obtain an atomic set of parameterized SQL operations."""
        ...

    def _configure(self, namespace: str, retention_days: int) -> None:
        """Require a deployment scope even for a shared database."""
        _code(namespace)
        bounded(retention_days, 1, 36500)
        self._space = namespace
        self._ttl = retention_days * 86400

    async def append(self, record: CaptureRecord) -> None:
        """Persist the public serialization so omitted content cannot reach SQL."""
        captured = _utc(datetime.fromisoformat(record.captured_at)).timestamp()
        payload = json.dumps(record.to_json(), allow_nan=False)
        async with self._transaction(write=True) as db:
            await db(
                "DELETE FROM harnest_captures WHERE space=? AND id IN "
                "(SELECT id FROM harnest_captures WHERE space=? AND expires<=? ORDER BY expires LIMIT 100)",
                self._space,
                self._space,
                int(time.time()),
            )
            await db(
                "INSERT INTO harnest_captures(space,id,conversation,captured,expires,payload) "
                "VALUES(?,?,?,?,?,?) ON CONFLICT(space,id) DO NOTHING",
                self._space,
                record.id,
                record.conversation_id,
                int(captured * 1_000_000),
                int(captured) + self._ttl,
                payload,
            )

    async def list(
        self, *, since: datetime | None = None, limit: int = 100
    ) -> list[CaptureRecord]:
        """Return recent captures newest first, with an inclusive UTC lower bound."""
        bounded(limit, 1, 1000)
        floor = int(_utc(since).timestamp() * 1_000_000) if since else 0
        async with self._transaction(write=False) as db:
            rows = await db(
                "SELECT payload FROM harnest_captures WHERE space=? AND expires>? AND captured>=? "
                "ORDER BY captured DESC,id DESC LIMIT ?",
                self._space,
                int(time.time()),
                floor,
                limit,
            )
        return [CaptureRecord.from_json(json.loads(row[0])) for row in rows]

    async def conversation(
        self,
        conversation_id: str,
        *,
        after: CaptureRecord | None = None,
        limit: int = 100,
    ) -> list[CaptureRecord]:
        """Page forward through retained turns using the last record as a boundary."""
        bounded(limit, 1, 1000)
        if not conversation_id:
            raise ValueError("a conversation reference is required")
        timestamp = (
            int(_utc(datetime.fromisoformat(after.captured_at)).timestamp() * 1_000_000)
            if after
            else 0
        )
        async with self._transaction(write=False) as db:
            rows = await db(
                "SELECT payload FROM harnest_captures WHERE space=? AND conversation=? AND expires>? "
                "AND (captured,id)>(?,?) ORDER BY captured,id LIMIT ?",
                self._space,
                conversation_id,
                int(time.time()),
                timestamp,
                after.id if after else "",
                limit,
            )
        return [CaptureRecord.from_json(json.loads(row[0])) for row in rows]

    async def reserve_call(self, agent: str, day: int, limit: int) -> bool:
        """Consume a UTC-day budget slot atomically even across replicas."""
        if limit <= 0:
            return False
        async with self._transaction(write=True) as db:
            await db(
                "DELETE FROM harnest_judge_budget WHERE space=? AND agent=? AND day<?",
                self._space,
                agent,
                day - 1,
            )
            rows = await db(
                "INSERT INTO harnest_judge_budget(space,agent,day,used) VALUES(?,?,?,1) "
                "ON CONFLICT(space,agent,day) DO UPDATE SET used=harnest_judge_budget.used+1 "
                "WHERE harnest_judge_budget.used<? RETURNING used",
                self._space,
                agent,
                day,
                limit,
            )
        if rows:
            _AUDIT.info(
                "eval.budget", operation="reserve", trigger="judge", outcome="committed"
            )
        return bool(rows)

    async def save_evaluation(self, result: EvaluationResult) -> bool:
        """Commit a pending assignment or scored outcome once per response."""
        scored = any(item.score is not None for item in result.scores)
        errors = result.reason in {"policy_error", "projection_error"} or any(
            item.status in {"error", "timeout"} for item in result.scores
        )
        async with self._transaction(write=True) as db:
            await db(
                "DELETE FROM harnest_online WHERE space=? AND (agent,response) IN "
                "(SELECT agent,response FROM harnest_online WHERE space=? AND expires<=? ORDER BY expires LIMIT 100)",
                self._space,
                self._space,
                int(time.time()),
            )
            rows = await db(
                "INSERT INTO harnest_online(space,agent,response,completed,revision,reason,mode,"
                "selected,scored,errors,expires,payload) VALUES(?,?,?,?,?,?,?,?,?,?,?,?) "
                "ON CONFLICT(space,agent,response) DO NOTHING RETURNING 1",
                self._space,
                result.agent,
                result.response_id,
                result.completed_at,
                result.revision,
                result.reason,
                result.mode,
                int(result.selected),
                int(scored),
                int(errors),
                result.completed_at // 1000 + self._ttl,
                result.model_dump_json(),
            )
        return bool(rows)

    async def evaluations(
        self,
        agent: str,
        *,
        revision: str | None = None,
        reason: str | None = None,
        mode: str | None = None,
        cursor: str | None = None,
        limit: int = 25,
    ) -> EvaluationPage:
        """Compute totals and fetch one page from a single consistent snapshot."""
        bounded(limit, 1, 100)
        where = "space=? AND agent=? AND expires>?"
        values: list[Any] = [self._space, agent, int(time.time())]
        for key, value in (("revision", revision), ("reason", reason), ("mode", mode)):
            if value is not None:
                where += f" AND {key}=?"
                values.append(value)
        async with self._transaction(write=False) as db:
            totals = await db(
                "SELECT COUNT(*),COALESCE(SUM(selected),0),COALESCE(SUM(scored),0),"
                "COALESCE(SUM(errors),0),COUNT(CASE WHEN mode='defer' THEN 1 END) "
                "FROM harnest_online WHERE " + where,
                *values,
            )
            if cursor is not None:
                where += " AND (completed,response)<(?,?)"
                values.extend(_page_boundary(cursor))
            rows = await db(
                "SELECT payload FROM harnest_online WHERE "
                + where
                + " ORDER BY completed DESC,response DESC LIMIT ?",
                *values,
                limit + 1,
            )
        items = tuple(EvaluationResult.model_validate_json(r[0]) for r in rows[:limit])
        boundary = (
            f"{items[-1].completed_at}:{items[-1].response_id}"
            if len(rows) > limit
            else None
        )
        eligible, selected, scored, errors, pending = totals[0]
        return EvaluationPage(
            items=items,
            eligible=eligible,
            selected=selected,
            scored=scored,
            errors=errors,
            pending=pending,
            next_cursor=boundary,
        )


class SQLiteEvalStore(SQLiteTransactions, _EvaluationDatabase):
    """Keep captures and evaluation results on one persistent host."""

    _schema = _SCHEMA

    def __init__(
        self, path: str | Path, *, namespace: str, retention_days: int = 30
    ) -> None:
        """Configure a project-specific file without opening it at discovery time."""
        super().__init__(path)
        self._configure(namespace, retention_days)


class PostgresEvalStore(PostgresTransactions, _EvaluationDatabase):
    """Share captures, scores and judge budgets across application replicas."""

    _schema = _SCHEMA
    _schema_lock = 489867841435466311
    _checks = (
        "SELECT space,id,conversation,captured,expires,payload FROM harnest_captures LIMIT 0",
        "SELECT space,agent,response,completed,revision,reason,mode,selected,scored,errors,expires,payload FROM harnest_online LIMIT 0",
        "SELECT space,agent,day,used FROM harnest_judge_budget LIMIT 0",
    )

    def __init__(
        self,
        dsn: str,
        *,
        namespace: str,
        retention_days: int = 30,
        pool_options: Mapping[str, Any] | None = None,
        setup_schema: bool = True,
    ) -> None:
        """Configure a lazy pool and optional startup provisioning."""
        super().__init__(dsn, pool_options=pool_options, setup_schema=setup_schema)
        self._configure(namespace, retention_days)

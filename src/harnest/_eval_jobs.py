"""Lease deferred evaluations and commit their metric outcomes in the owning SQL store."""

from __future__ import annotations

from abc import ABC, abstractmethod
from collections.abc import AsyncIterator, Sequence
from contextlib import AbstractAsyncContextManager, asynccontextmanager
from dataclasses import dataclass, field, replace
import time
from typing import Any

from ._eval_online_types import EvaluationResult, Score, bounded
from ._sql_transactions import Query
from .logging import get_logger

_AUDIT = get_logger("eval.jobs.audit")
_OWNED = (
    "space=? AND agent=? AND response=? AND mode='defer' AND lease_token=? "
    "AND available_at>? AND expires>?"
)


@dataclass(frozen=True, slots=True)
class EvaluationLease:
    """Exclusive work on one pending result until expires_at, in UTC epoch milliseconds."""

    result: EvaluationResult = field(repr=False)
    token: str = field(repr=False)
    attempt: int
    expires_at: int


def _where(**filters: str | None) -> tuple[str, list[Any]]:
    """Build equality predicates from named internal columns, binding all user input."""
    values = [(key, value) for key, value in filters.items() if value is not None]
    return "".join(f" AND {key}=?" for key, _ in values), [value for _, value in values]


def _completed_result(
    pending: EvaluationResult, scores: Sequence[Score]
) -> EvaluationResult:
    """Apply every assigned metric once and take identity and thresholds from storage."""
    assignment = pending.assignment
    if assignment is None or len(assignment.metrics) != len(scores):
        raise ValueError("complete every assigned metric exactly once")
    by_metric = {(score.metric, score.version): score for score in scores}
    completed = []
    for target in assignment.metrics:
        score = by_metric.pop((target.metric, target.version), None)
        if score is None or (score.status == "scored") != (score.score is not None):
            raise ValueError(
                "expected one valid outcome for each assigned metric and version"
            )
        completed.append(
            Score(**target.model_dump(), status=score.status, score=score.score)
        )
    # A deferred assignment carries private evidence. Resolving it removes the
    # assignment and never copies retained evidence into a public score.
    return pending.model_copy(
        update={"mode": "rule", "assignment": None, "scores": tuple(completed)}
    )


def _flags(result: EvaluationResult) -> tuple[int, int]:
    """Use the same SQL summary predicates for live and deferred scores."""
    scored = any(item.score is not None for item in result.scores)
    errors = result.reason in {"policy_error", "projection_error"} or any(
        item.status in {"error", "timeout"} for item in result.scores
    )
    return int(scored), int(errors)


def _owner(space: str, lease: EvaluationLease, now: int) -> tuple[Any, ...]:
    """Fence expired, superseded or foreign leases using only committed ownership."""
    return (
        space,
        lease.result.agent,
        lease.result.record_id,
        lease.token,
        now,
        now // 1000,
    )


@dataclass(slots=True)
class _Write:
    """Track whether a successful transaction changed durable state."""

    query: Query
    changed: bool = False


class _EvaluationJobs(ABC):
    """Use the same transaction boundary as online results for claims and completion."""

    _space: str
    _claim_lock = ""
    _fresh_token = "lower(hex(randomblob(16)))"

    @abstractmethod
    def _transaction(self, *, write: bool) -> AbstractAsyncContextManager[Query]:
        """Acquire the owning store's transaction."""
        ...

    @asynccontextmanager
    async def _job_write(self, operation: str) -> AsyncIterator[_Write]:
        """Emit one privacy-safe audit signal after commit or on rollback."""
        try:
            async with self._transaction(write=True) as query:
                write = _Write(query)
                yield write
        except BaseException:
            _AUDIT.warning(
                "eval.job", operation=operation, trigger="evaluator", outcome="failed"
            )
            raise
        if write.changed:
            _AUDIT.info(
                "eval.job",
                operation=operation,
                trigger="evaluator",
                outcome="committed",
            )

    async def claim_evaluations(
        self,
        agent: str,
        *,
        configuration: str | None = None,
        policy_version: str | None = None,
        limit: int = 25,
        lease_seconds: int = 60,
    ) -> tuple[EvaluationLease, ...]:
        """Atomically lease a bounded batch of due assignments, reclaiming expired leases."""
        bounded(limit, 1, 100)
        bounded(lease_seconds, 1, 86400)
        extra, filters = _where(
            configuration=configuration, policy_version=policy_version
        )
        # SQLite serializes writers with BEGIN IMMEDIATE. PostgreSQL skips rows
        # held by competing consumers. Both generate a fresh token for each row.
        sql = (
            "WITH due AS (SELECT response FROM harnest_online "
            "WHERE space=? AND agent=? AND mode='defer' AND expires>? AND available_at<=?"
            + extra
            + " ORDER BY available_at,completed,response LIMIT ?"
            + self._claim_lock
            + ") "
            "UPDATE harnest_online SET lease_token=" + self._fresh_token + ", "
            "attempts=attempts+1,available_at=? WHERE space=? AND agent=? "
            "AND response IN (SELECT response FROM due) RETURNING payload,lease_token,attempts,expires"
        )
        async with self._job_write("claim") as write:
            now = int(time.time() * 1000)
            until = now + lease_seconds * 1000
            rows = await write.query(
                sql,
                self._space,
                agent,
                now // 1000,
                now,
                *filters,
                limit,
                until,
                self._space,
                agent,
            )
            write.changed = bool(rows)
            return tuple(
                EvaluationLease(
                    EvaluationResult.model_validate_json(payload),
                    token,
                    attempts,
                    min(until, expires * 1000),
                )
                for payload, token, attempts, expires in rows
            )

    async def renew_evaluation(
        self,
        lease: EvaluationLease,
        *,
        lease_seconds: int = 60,
    ) -> EvaluationLease | None:
        """Extend a live claim up to the original retention deadline, or return None if stale."""
        bounded(lease_seconds, 1, 86400)
        async with self._job_write("renew") as write:
            now = int(time.time() * 1000)
            until = now + lease_seconds * 1000
            rows = await write.query(
                "UPDATE harnest_online SET available_at=CASE WHEN available_at>? THEN available_at ELSE ? END "
                "WHERE " + _OWNED + " RETURNING available_at,expires",
                until,
                until,
                *_owner(self._space, lease, now),
            )
            write.changed = bool(rows)
            if not rows:
                return None
            available, expires = rows[0]
            return replace(lease, expires_at=min(available, expires * 1000))

    async def retry_evaluation(
        self, lease: EvaluationLease, *, delay_seconds: int = 30
    ) -> bool:
        """Release a live claim for later pickup without extending data retention."""
        bounded(delay_seconds, 0, 86400)
        async with self._job_write("retry") as write:
            now = int(time.time() * 1000)
            rows = await write.query(
                "UPDATE harnest_online SET available_at=?,lease_token=NULL WHERE "
                + _OWNED
                + " RETURNING 1",
                now + delay_seconds * 1000,
                *_owner(self._space, lease, now),
            )
            write.changed = bool(rows)
            return write.changed

    async def complete_evaluation(
        self, lease: EvaluationLease, *, scores: Sequence[Score]
    ) -> bool:
        """Commit all assigned outcomes together, returning False for a stale or repeated acknowledgement."""
        async with self._job_write("complete") as write:
            # Lock and consume ownership first. If validation fails the transaction
            # rolls back, so the caller can still correct and resubmit the scores.
            rows = await write.query(
                "UPDATE harnest_online SET lease_token=NULL WHERE "
                + _OWNED
                + " RETURNING payload",
                *_owner(self._space, lease, int(time.time() * 1000)),
            )
            if not rows:
                return False
            result = _completed_result(
                EvaluationResult.model_validate_json(rows[0][0]), scores
            )
            await write.query(
                "UPDATE harnest_online SET mode=?,scored=?,errors=?,payload=? "
                "WHERE space=? AND agent=? AND response=?",
                result.mode,
                *_flags(result),
                result.model_dump_json(),
                self._space,
                result.agent,
                result.record_id,
            )
            write.changed = True
            return True

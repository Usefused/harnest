"""Polling and stopping a durable response whose state changes meanwhile."""

from __future__ import annotations

from types import SimpleNamespace
import unittest
from unittest.mock import patch

from starlette.exceptions import HTTPException

from harnest import runtime_durable_actions as actions
from harnest.checkpoint import CheckpointConflictError, RunScope
from harnest.response_status import InMemoryResponseStatusStore
from harnest.runtime_invocation import InvocationCoordinator


class Runs:
    """Return a different state on each read, as a run that moves on does."""

    def __init__(self, *states: str | None) -> None:
        self.states = list(states)
        self.committed: list[str] = []

    async def get_run(self, *, scope: RunScope):
        state = self.states.pop(0) if len(self.states) > 1 else self.states[0]
        # A wait for a signal, which both reads of a poll recognise by this shape.
        action = SimpleNamespace(type="external_continuation", action_id="wait-1", capability="x")
        return None if state is None else SimpleNamespace(
            status=state, pending_action=action if state == "waiting" else None
        )

    async def transition(self, *, scope: RunScope, expected_status: str, status: str):
        if self.states[0] != expected_status:
            raise CheckpointConflictError("checkpoint run status changed")
        self.committed.append(status)


class Continuations:
    """Read the same run a second time, like the runtime behind a poll."""

    def __init__(self, runs: Runs) -> None:
        self.runs = runs
        self.run_owner = SimpleNamespace(_records=object(), _application_id="app", _checkpoints=runs)

    async def response_boundary(self, **_owner):
        run = await self.runs.get_run(scope=None)
        if run is None or run.status == "running":
            raise KeyError("continuation response not found")
        return "error", RuntimeError(run.status)


def coordinator(*states: str | None) -> InvocationCoordinator:
    """Build only what a poll touches."""

    value = object.__new__(InvocationCoordinator)
    value.external_continuations = Continuations(Runs(*states))
    value.response_statuses = InMemoryResponseStatusStore()
    return value


class PollTests(unittest.IsolatedAsyncioTestCase):
    """A response that exists is never reported as missing."""

    async def poll(self, *states: str | None) -> str:
        with patch.object(InvocationCoordinator, "_local_response", return_value=None):
            answer = await coordinator(*states).poll_json(response_id="r", user_id="u", session_id="s")
        return answer["status"]

    async def test_a_run_that_wakes_up_between_two_reads_is_in_progress(self) -> None:
        self.assertEqual(await self.poll("waiting", "running"), "in_progress")

    async def test_an_unknown_run_is_still_missing(self) -> None:
        with self.assertRaises(HTTPException) as caught:
            await self.poll(None)
        self.assertEqual(caught.exception.status_code, 404)


class CommitTests(unittest.IsolatedAsyncioTestCase):
    """Stopping decides again when the run moves on at the same moment."""

    async def commit(self, *states: str | None) -> tuple[bool, list[str]]:
        runs = Runs(*states)
        scope = RunScope("app", "u", "s", "r")
        return await actions._commit_cancelled(SimpleNamespace(_checkpoints=runs), scope), runs.committed

    async def test_a_run_that_starts_waiting_is_stopped_there(self) -> None:
        self.assertEqual(await self.commit("running", "waiting", "waiting"), (True, ["cancelled"]))

    async def test_a_run_that_just_finished_keeps_its_answer(self) -> None:
        with self.assertRaises(HTTPException) as caught:
            await self.commit("running", "completed")
        self.assertEqual(caught.exception.status_code, 409)

    async def test_an_unknown_run_cannot_be_stopped(self) -> None:
        self.assertEqual(await self.commit(None), (False, []))


if __name__ == "__main__":
    unittest.main()

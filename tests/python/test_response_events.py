"""Reconnecting to a response's event stream through ``GET /responses/{id}/events``."""

from __future__ import annotations

import asyncio
import importlib.util
import json
from pathlib import Path
import tempfile
import textwrap
import unittest

from fastapi.testclient import TestClient

from harnest._durability_records import DurableRecords
from harnest.bundle import compile_artifact
from harnest.durability import MemoryDurabilityStore
from harnest.runtime import create_fastapi_app
from harnest.runtime_contract import InvocationRequest
from harnest.runtime_event_log import ResponseEventLog
from harnest.runtime_run_ownership import RUN_KIND, run_key

import _subagent_fixture as fixture
from _session_store_fixture import write_session_store


FRAMEWORKS = [
    name for name, module in (("adk", "google.adk"), ("langgraph", "langgraph"))
    if importlib.util.find_spec(module) is not None
]


def _write(path: Path, value: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(textwrap.dedent(value).lstrip(), encoding="utf-8")


def _frames(body: str) -> list[tuple[str, dict]]:
    frames = []
    for block in body.strip().split("\n\n"):
        lines = block.split("\n")
        frames.append((lines[0].removeprefix("event: "), json.loads(lines[1].removeprefix("data: "))))
    return frames


@unittest.skipUnless(FRAMEWORKS, "ADK or LangGraph is required")
class ResponseEventsRouteTests(unittest.TestCase):

    def client(self, framework: str, tmp: str) -> TestClient:
        root = Path(tmp) / "source"
        _write(root / "agent.py", f"""
            from harnest.durable import Agent
            from _subagent_fixture import model

            root_agent = Agent(name="lead", model=model({framework!r}, "lead"), instruction="Call tools.")
            """)
        _write(root / "tools" / "lookup.py", """
            from harnest.agent import tool


            @tool
            async def lookup(topic: str) -> str:
                '''Look something up.'''

                return f"facts about {topic}"
            """)
        _write(root / "instructions.md", "Call tools.\n")
        _write(root / "agent-card.yaml", "name: Lookup\ndescription: Looks things up.\nversion: 0.1.0\n")
        write_session_store(root)
        artifact = Path(tmp) / "artifact"
        compile_artifact(root, artifact, framework=framework)
        return TestClient(create_fastapi_app(artifact), raise_server_exceptions=True)

    def test_reconnecting_replays_the_live_frames(self) -> None:
        for framework in FRAMEWORKS:
            with self.subTest(framework=framework), tempfile.TemporaryDirectory() as tmp:
                fixture.JOURNAL.clear()
                with self.client(framework, tmp) as client:
                    live = client.post("/responses", json={"input": "lookup", "stream": True})
                    self.assertEqual(live.status_code, 200, live.text)
                    frames = _frames(live.text)
                    response_id = frames[0][1]["responseId"]
                    session_id = frames[0][1]["sessionId"]
                    path = f"/responses/{response_id}/events"
                    replay = client.get(path, params={"sessionId": session_id})
                    tail = client.get(path, params={"sessionId": session_id, "after": 1})
                    foreign = client.get(path, params={"sessionId": "someone-else"})
                self.assertEqual(replay.status_code, 200, replay.text)
                self.assertEqual(_frames(replay.text), frames)
                self.assertEqual(_frames(tail.text), [f for f in frames if f[1]["sequence"] > 1])
                self.assertIn(frames[-1][0], {"response.completed", "error"})
                self.assertEqual(foreign.status_code, 404)


def _request() -> InvocationRequest:
    return InvocationRequest(input="hi", user_id="u", session_id="s", invocation_id="r",
                             metadata={}, state_delta={})


class ResponseEventLogTests(unittest.IsolatedAsyncioTestCase):

    async def asyncSetUp(self) -> None:
        self.store = MemoryDurabilityStore()
        self.records = DurableRecords(self.store)
        self.log = ResponseEventLog(self.records, "app", poll_seconds=0.02)

    async def test_deltas_are_batched_and_other_frames_written_at_once(self) -> None:
        recorder = self.log.recorder(_request())
        for sequence in range(3):
            await recorder.record("response.text.delta", {"sequence": sequence, "delta": "x"})
        self.assertEqual((await self.store.list_records("event", "", limit=10)).records, ())
        await recorder.record("response.tool_call", {"sequence": 3})
        batches = (await self.store.list_records("event", "", limit=10)).records
        self.assertEqual([len(record.value["frames"]) for record in batches], [4])
        self.assertIsNotNone(batches[0].expires_at)

    async def test_follows_a_live_response_until_its_final_frame(self) -> None:
        request = _request()
        await self.records.put_record(RUN_KIND, run_key("app", request), {}, due_at=0.0)
        recorder = self.log.recorder(request)
        await recorder.record("response.created", {"sequence": 0})

        async def finish_later() -> None:
            await asyncio.sleep(0.1)
            await recorder.record("response.tool_call", {"sequence": 1})
            await recorder.record("response.completed", {"sequence": 2})

        task = asyncio.create_task(finish_later())
        # A different log wrapper sharing the store must wake before its long polling interval.
        reader = ResponseEventLog(DurableRecords(self.store), "app", poll_seconds=30)
        async with asyncio.timeout(1):
            seen = [name async for name, _ in reader.replay(
                user_id="u", session_id="s", response_id="r", after=-1, timeout=5)]
        await task
        self.assertEqual(seen, ["response.created", "response.tool_call", "response.completed"])

    async def test_stops_after_a_short_grace_when_the_run_is_gone(self) -> None:
        recorder = self.log.recorder(_request())
        await recorder.record("response.created", {"sequence": 0})
        seen = [name async for name, _ in self.log.replay(
            user_id="u", session_id="s", response_id="r", after=-1, timeout=5)]
        self.assertEqual(seen, ["response.created"])


if __name__ == "__main__":
    unittest.main()

"""Durability, as the docs promise it.

Every expected result here comes from a sentence in the public docs, quoted or named in
the test. When a test and the code disagree, read the docs before changing the test.

https://usefused.com/docs/harnest/runtime/durable-execution
"""

from __future__ import annotations

import asyncio
from functools import cache
import importlib.util
import os
from pathlib import Path
import shutil
import sys
import tempfile
import threading
import time
import unittest
from unittest.mock import patch
import uuid

_HERE = Path(__file__).resolve().parent
sys.path[:0] = [str(_HERE.parent)]

from _service import Launcher, Service, eventually, model_environment  # noqa: E402
from _world import World  # noqa: E402
from harnest.bundle import compile_artifact  # noqa: E402

POSTGRES = os.environ.get("HARNEST_TEST_POSTGRES_URL")
DAY = 24 * 60 * 60

_SETUP = threading.RLock()  # Scenarios may run at the same time, but they share the two below.

# Built once per framework, storage, and layout. Servers only read the artifact.
_BUILDS = tempfile.TemporaryDirectory()
unittest.addModuleCleanup(_BUILDS.cleanup)


@cache
def launcher(framework: str) -> Launcher:
    """Share one set of imports between all servers of a framework."""
    value = Launcher(framework)
    unittest.addModuleCleanup(value.close)
    return value


@cache
def build(framework: str, storage: str, layout: str) -> Path:
    """Compile the order desk, or another layout of the same files."""
    root = Path(_BUILDS.name) / f"{framework}-{storage}-{layout}"
    source = root / "source"
    shutil.copytree(_HERE / "agent", source)
    if layout != "agent":
        # The same desk works one level down, below a graph that the layout provides.
        desk = source / "subagents" / "orders"
        desk.mkdir(parents=True)
        for name in ("agent.py", "instructions.md", "tools"):
            shutil.move(source / name, desk / name)
        (desk / "agent.py").write_text(
            (desk / "agent.py").read_text(encoding="utf-8").replace("root_agent", "orders"), encoding="utf-8"
        )
        shutil.copy(_HERE / "layouts" / f"{layout}.py", source / "agent.py")
        shutil.copy(_HERE / "agent" / "instructions.md", source / "instructions.md")
    (source / "lifecycle").mkdir()
    shutil.copy(_HERE / "storage" / f"{storage}.py", source / "lifecycle" / "storage.py")
    world = World()
    try:
        database = POSTGRES if storage == "postgres" else str(root / "unused.db")
        settings = {**model_environment(world), "SHOP_URL": world.url, "DATABASE_URL": database or ""}
        with patch.dict(os.environ, settings):
            compile_artifact(source, root / "artifact", framework=framework)
    finally:
        world.close()
    return root / "artifact"


class DurabilityPromises:
    """The scenarios. Subclasses choose the framework and the storage."""

    framework: str
    storage: str

    def setUp(self) -> None:
        self.world = World()
        self.addCleanup(self.world.close)

    def serve(self, layout: str = "agent", storage: str | None = None) -> Service:
        """Start a server with an empty database."""
        storage = storage or self.storage
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        database = str(Path(folder.name) / "work.db")
        if storage == "postgres":
            database = _postgres_database(self)
        with _SETUP:
            parent, artifact = launcher(self.framework), build(self.framework, storage, layout)
        return self._start(
            Service(parent, artifact, self.world, {"DATABASE_URL": database}, Path(folder.name) / "server.log")
        )

    def replica(self, desk: Service) -> Service:
        """Start a second server on the same database."""
        if self.storage == "sqlite":
            self.skipTest("a SQLite file is for one server")
        return self._start(desk.replica(desk.log.with_name("replica.log")))

    def _start(self, service: Service) -> Service:
        self.addCleanup(service.close)
        self.addCleanup(self._explain, service)
        service.start()
        return service

    def _explain(self, service: Service) -> None:
        """Show the server's side when a scenario fails."""
        if _failed(self):
            print(f"\n--- server log of {self.id()}\n{service.tail()}", file=sys.stderr)

    # Crashes. "You deploy while an agent is working: it continues on the new version."

    def test_a_crash_does_not_charge_twice(self) -> None:
        """"A tool charged a card, then the server crashed: the saved result is used.\""""
        desk = self.serve()
        with self.world.hold("receipt") as receipt:
            response = desk.stream("pay A-1").response()
            receipt.wait()
            desk.crash()
        desk.start()
        final = desk.result(response)
        self.assertEqual((final["status"], final["outputText"]), ("completed", "[1] A-1 is paid"))
        self.assertEqual(len([call for call in self.world.calls if call.service == "charge"]), 1)

    def test_a_crash_during_the_charge_repeats_it_with_the_same_key(self) -> None:
        """"If the server stops before the result is saved, the step runs again. The key stays the same.\""""
        desk = self.serve()
        with self.world.hold("charge") as charge:
            response = desk.stream("pay A-1").response()
            charge.wait()
            desk.crash()
        desk.start()
        self.assertEqual(desk.result(response)["outputText"], "[1] A-1 is paid")
        self.assertEqual(self.world.count("charge", "A-1"), 1)
        self.assertEqual(self.world.count("receipt", "A-1"), 1)

    def test_a_crash_does_not_repeat_a_finished_ordinary_tool(self) -> None:
        """"In a durable agent, Harnest records the result of every tool, even without durable.step.\""""
        desk = self.serve()
        with self.world.hold("charge") as charge:
            response = desk.stream("reserve A-1 then pay A-1").response()
            charge.wait()
            desk.crash()
        desk.start()
        self.assertEqual(desk.result(response)["outputText"], "[1] A-1 is reserved and A-1 is paid")
        self.assertEqual(self.world.count("reserve", "A-1"), 1)

    def test_the_conversation_goes_on_after_a_crash(self) -> None:
        """"Use one that also keeps conversations, so the answer ends up in the right chat.\""""
        desk = self.serve()
        session = desk.ask("hello")["sessionId"]
        with self.world.hold("receipt") as receipt:
            response = desk.stream("pay A-1", session).response()
            receipt.wait()
            desk.crash()
        desk.start()
        self.assertEqual(desk.result(response)["outputText"], "[2] A-1 is paid")
        self.assertEqual(desk.ask("thanks", session)["outputText"], "[3] thanks")

    # Approvals. "The question is still open in the morning."

    def test_an_approval_survives_a_restart(self) -> None:
        desk = self.serve()
        response = desk.ask("refund A-1")
        self.assertEqual(response["status"], "requires_action")
        desk.stop()
        desk.start()
        pending = desk.result(response)
        # "If it still has the status requires_action, requiredAction is there again."
        self.assertEqual(pending["status"], "requires_action")
        self.assertEqual(pending["requiredAction"], response["requiredAction"])
        self.assertEqual(self.world.count("refund", "A-1"), 0)
        self.assertEqual(desk.decide(pending, "approve").status_code, 200)
        self.assertEqual(desk.result(response)["outputText"], "[1] A-1 is refunded")
        # "Each approval works once. A second click gets an error, usually 409."
        self.assertGreaterEqual(desk.decide(pending, "approve").status_code, 400)
        self.assertEqual(self.world.count("refund", "A-1"), 1)

    def test_a_denial_after_a_restart_never_runs_the_tool(self) -> None:
        """"Denies: the code does not run.\" The model is told, and the run continues."""
        desk = self.serve()
        response = desk.ask("refund A-1")
        desk.stop()
        desk.start()
        self.assertEqual(desk.decide(response, "deny").status_code, 200)
        final = desk.result(response)
        self.assertEqual(final["status"], "completed")
        self.assertIn("did not approve", final["outputText"])
        self.assertEqual(self.world.count("refund", "A-1"), 0)

    def test_storage_that_cannot_recover_says_so_at_startup(self) -> None:
        """Work in a file does not help while the conversations it belongs to are in memory."""
        self.assertIn("unfinished runs fail after a restart", self.serve(storage="scaffold").tail())
        self.assertNotIn("unfinished runs fail after a restart", self.serve().tail())

    def test_a_crash_after_the_approval_does_not_ask_again(self) -> None:
        desk = self.serve()
        response = desk.ask("refund A-1 then pay A-1")
        with self.world.hold("receipt") as receipt:
            decision = desk.begin_decision(response, "approve")
            receipt.wait()
            desk.crash()
        decision.join()
        desk.start()
        self.assertEqual(desk.result(response)["outputText"], "[1] A-1 is refunded and A-1 is paid")
        self.assertEqual(self.world.count("refund", "A-1"), 1)

    # Long waits. "An agent can wait three days without using memory or a worker."

    def test_a_signal_continues_a_tool_after_a_restart(self) -> None:
        """"Both steps return at once with their saved results, and wait_for_signal returns the answer.\""""
        desk = self.serve()
        response = desk.ask("deliver A-1")
        self.assertEqual(response["status"], "in_progress")
        desk.stop()
        desk.start()
        self.assertEqual(desk.poll(response).json()["status"], "in_progress")
        self.assertEqual(desk.signal(response, "delivered", {"signed_by": "Ada"}).status_code, 200)
        self.assertEqual(desk.result(response)["outputText"], "[1] A-1 was signed by Ada")
        # "Over HTTP, you get 404" when nobody is waiting any more.
        self.assertEqual(desk.signal(response, "delivered", {"signed_by": "Bob"}).status_code, 404)
        self.assertEqual((self.world.count("book", "A-1"), self.world.count("notify", "A-1")), (1, 1))

    def test_a_wait_that_ends_while_the_server_is_down_times_out(self) -> None:
        """"wait_for_signal raises TimeoutError if the time runs out.\" The tool handles it."""
        desk = self.serve()
        response = desk.ask("deliver A-1")
        desk.stop()
        desk.start(clock_ahead=4 * DAY)
        self.assertEqual(desk.result(response)["outputText"], "[1] A-1 got lost")
        self.assertEqual((self.world.count("book", "A-1"), self.world.count("notify", "A-1")), (1, 0))

    # Reconnecting. "You get everything after number 17, and then the new events as they happen."

    def assert_nothing_missing(self, events: list[dict], text: str) -> None:
        """Check that an app that joined these events has the answer and saw no gap or repeat."""
        self.assertEqual([event["sequence"] for event in events], list(range(len(events))))
        self.assertEqual((events[-1]["type"], events[-1].get("outputText")), ("response.completed", text))

    def test_a_second_screen_follows_the_same_response(self) -> None:
        desk = self.serve()
        with self.world.hold("receipt") as receipt:
            first = desk.stream("pay A-1")
            response = first.response()
            receipt.wait()
            second = desk.reconnect(response, after=0)
        self.assert_nothing_missing(first.read(), "[1] A-1 is paid")
        self.assertEqual(second.read(), first.events[1:])
        # "Without after, you get all of them from the start."
        self.assertEqual(desk.reconnect(response).read(), first.events)

    def test_a_client_reconnects_after_losing_its_connection(self) -> None:
        """"A run can live longer than the connection that started it. The phone loses its signal.\""""
        desk = self.serve()
        with self.world.hold("receipt") as receipt:
            stream = desk.stream("pay A-1")
            response = stream.response()
            receipt.wait()
            stream.disconnect()
            time.sleep(0.5)  # Let the server notice before the shop answers.
        self.assertEqual(desk.result(response)["outputText"], "[1] A-1 is paid")
        rest = desk.reconnect(response, after=stream.events[-1]["sequence"]).read()
        self.assert_nothing_missing(stream.events + rest, "[1] A-1 is paid")

    def test_a_client_reconnects_after_the_server_crashed(self) -> None:
        """The docs' follow() example: try again, and continue from the last event."""
        desk = self.serve()
        with self.world.hold("receipt") as receipt:
            stream = desk.stream("pay A-1")
            response = stream.response()
            receipt.wait()
            desk.crash()
        stream.disconnect()
        desk.start()
        events = list(stream.events)

        def finished() -> bool:
            events.extend(desk.reconnect(response, after=events[-1]["sequence"]).read())
            return events[-1]["type"] in ("response.completed", "error")

        eventually(finished, lambda: f"the stream never ended: {events[-1]}")
        self.assert_nothing_missing(events, "[1] A-1 is paid")

    def test_a_deployment_moves_a_run_whose_client_has_left(self) -> None:
        """"You deploy while an agent is working. It continues on the new version.\""""
        desk = self.serve()
        with self.world.hold("receipt") as receipt:
            stream = desk.stream("pay A-1")
            response = stream.response()
            receipt.wait()
            stream.disconnect()
            time.sleep(0.5)  # Let the server notice that nobody listens.
            desk.stop()
        desk.start()
        self.assertEqual(desk.result(response)["outputText"], "[1] A-1 is paid")
        self.assertEqual(len([call for call in self.world.calls if call.service == "charge"]), 1)

    # Stopping. A dropped connection no longer stops a durable run, so an app has to say so.

    def test_a_user_stops_a_run_that_is_working(self) -> None:
        desk = self.serve()
        with self.world.hold("charge") as charge:
            stream = desk.stream("pay A-1")
            response = stream.response()
            charge.wait()
            self.assertEqual(desk.cancel(response).json()["status"], "cancelled")
            last = stream.read()[-1]
        self.assertEqual((last["type"], last["status"]), ("response.completed", "cancelled"))
        self.assertEqual(desk.reconnect(response).read(), stream.events)
        self.assertEqual(desk.cancel(response).status_code, 409)
        self.assertEqual(desk.ask("hello", response["sessionId"])["status"], "completed")
        desk.stop()
        desk.start()
        self.assertEqual(desk.result(response)["status"], "cancelled")
        self.assertEqual(self.world.count("receipt", "A-1"), 0)

    def test_a_user_stops_a_run_that_is_waiting(self) -> None:
        desk = self.serve()
        refund, delivery = desk.ask("refund A-1"), desk.ask("deliver A-1")
        desk.stop()
        desk.start()
        for response in (refund, delivery):
            self.assertEqual(desk.cancel(response).json()["status"], "cancelled")
            self.assertEqual(desk.result(response)["status"], "cancelled")
        self.assertGreaterEqual(desk.decide(refund, "approve").status_code, 400)
        self.assertEqual(desk.signal(delivery, "delivered", {"signed_by": "Ada"}).status_code, 404)
        self.assertEqual((self.world.count("refund", "A-1"), self.world.count("notify", "A-1")), (0, 0))
        self.assertEqual(desk.cancel({"id": "resp_unknown", "sessionId": "x"}).status_code, 404)

    # Several servers. "It does not matter which server a request reaches."

    def test_another_server_takes_over_after_a_crash(self) -> None:
        desk = self.serve()
        other = self.replica(desk)
        with self.world.hold("receipt") as receipt:
            response = desk.stream("pay A-1").response()
            receipt.wait()
            self.assertEqual(other.poll(response).json()["status"], "in_progress")
            desk.crash()
        self.assertEqual(other.result(response)["outputText"], "[1] A-1 is paid")
        self.assertEqual(len([call for call in self.world.calls if call.service == "charge"]), 1)

    def test_a_user_stops_a_run_through_another_server(self) -> None:
        desk = self.serve()
        other = self.replica(desk)
        with self.world.hold("charge") as charge:
            response = desk.stream("pay A-1").response()
            charge.wait()
            self.assertEqual(other.cancel(response).json()["status"], "cancelled")
            # The first server finds out when it renews its lease, after a third of its length.
            time.sleep(1.5)
        for server in (desk, other):
            self.assertEqual(server.result(response)["status"], "cancelled")
        self.assertEqual(self.world.count("receipt", "A-1"), 0)

    # Nested agents. "The researcher can resume. The plain graph loses its place before formatting."

    def test_only_the_durable_child_of_a_plain_graph_resumes(self) -> None:
        desk = self.serve("plain_graph")
        with self.world.hold("receipt") as receipt:
            desk.stream("pay A-1").response()
            receipt.wait()
            desk.crash()
        desk.start()
        eventually(lambda: self.world.count("receipt", "A-1") == 2, "the order desk did not resume")
        self.assertEqual(self.world.count("charge", "A-1"), 1)
        self.assertEqual(self.world.count("intake", "pay A-1"), 1)

    def test_a_durable_graph_continues_to_its_last_step(self) -> None:
        """"Use durable.Graph for the parent to continue through the final step.\""""
        desk = self.serve("durable_graph")
        undisturbed = desk.ask("pay A-1")["outputText"]
        self.assertIn("Summary: [1] A-1 is paid", undisturbed)
        with self.world.hold("receipt") as receipt:
            response = desk.stream("pay A-2").response()
            receipt.wait()
            desk.crash()
        desk.start()
        final = desk.result(response)
        self.assertEqual((self.world.count("charge", "A-2"), self.world.count("intake", "pay A-2")), (1, 1))
        self.assertEqual((final["status"], final["outputText"]), ("completed", undisturbed.replace("A-1", "A-2")))

    # Schedules. "If the server is down at nine, that day's report is not built. @durable.cron solves this."

    def test_a_report_that_was_due_while_the_server_was_down_is_built_once(self) -> None:
        desk = self.serve()
        desk.stop()
        desk.start(clock_ahead=DAY)
        eventually(lambda: self.world.count("report", "all") == 1, "the report was not built")
        desk.stop()
        desk.start(clock_ahead=DAY + 60)
        self.assertEqual(desk.ask("hello")["outputText"], "[1] hello")
        self.assertEqual(self.world.count("report", "all"), 1)

    # Deleting. "Deletes it, with its data and everything that was still waiting in it."

    def test_deleting_a_session_stops_its_waiting_work(self) -> None:
        desk = self.serve()
        refund, delivery = desk.ask("refund A-1"), desk.ask("deliver A-1")
        kept = desk.ask("refund A-2")
        for response in (refund, delivery):
            self.assertEqual(desk.client.delete(f"/sessions/{response['sessionId']}").status_code, 204)
        for _restart in range(2):
            for response in (refund, delivery):
                self.assertEqual(desk.poll(response).status_code, 404)
            self.assertGreaterEqual(desk.decide(refund, "approve").status_code, 400)
            self.assertEqual(desk.signal(delivery, "delivered", {"signed_by": "Ada"}).status_code, 404)
            desk.stop()
            desk.start()
        self.assertEqual(desk.decide(kept, "approve").status_code, 200)
        self.assertEqual(desk.result(kept)["outputText"], "[1] A-2 is refunded")
        self.assertEqual((self.world.count("refund", "A-1"), self.world.count("notify", "A-1")), (0, 0))


def _failed(test: unittest.TestCase) -> bool:
    """Tell whether the running scenario has already failed, under unittest or pytest."""
    result = getattr(getattr(test, "_outcome", None), "result", None)
    found = [*getattr(result, "errors", ()), *getattr(result, "failures", ())]
    return any(case is test for case, _trace in found) or not getattr(getattr(test, "_outcome", None), "success", True)


def _postgres_database(test: unittest.TestCase) -> str:
    """Give one scenario its own database, so no other server picks up its work."""
    name = f"feature_{uuid.uuid4().hex}"
    asyncio.run(_postgres(f'CREATE DATABASE "{name}"'))
    test.addCleanup(lambda: asyncio.run(_postgres(f'DROP DATABASE IF EXISTS "{name}" WITH (FORCE)')))
    assert POSTGRES is not None
    return POSTGRES.rsplit("/", 1)[0] + "/" + name


async def _postgres(statement: str) -> None:
    import asyncpg

    connection = await asyncpg.connect(POSTGRES)
    try:
        await connection.execute(statement)
    finally:
        await connection.close()


_ADK = unittest.skipUnless(importlib.util.find_spec("google.adk"), "ADK is not installed")
_LANGGRAPH = unittest.skipUnless(importlib.util.find_spec("langgraph"), "LangGraph is not installed")
_DATABASE = unittest.skipUnless(POSTGRES, "set HARNEST_TEST_POSTGRES_URL to test several servers' storage")


@_ADK
class ADKWithSQLite(DurabilityPromises, unittest.TestCase):
    framework, storage = "adk", "sqlite"


@_LANGGRAPH
class LangGraphWithSQLite(DurabilityPromises, unittest.TestCase):
    framework, storage = "langgraph", "sqlite"


@_ADK
@_DATABASE
class ADKWithPostgres(DurabilityPromises, unittest.TestCase):
    framework, storage = "adk", "postgres"


@_LANGGRAPH
@_DATABASE
class LangGraphWithPostgres(DurabilityPromises, unittest.TestCase):
    framework, storage = "langgraph", "postgres"


if __name__ == "__main__":
    unittest.main()

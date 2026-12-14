"""Run one half of a live checkpoint recovery test in a disposable process."""

import asyncio
from pathlib import Path
import sys

from harnest.bundle import compile_application
from harnest.checkpoint import RunScope, get_durable_run_result
from harnest.runtime import _runtime_driver
from harnest.runtime_contract import InvocationRequest


def write_agent(root: Path, framework: str) -> None:
    """Use real native tool dispatch with deterministic, offline model responses."""

    (root / "tools").mkdir()
    (root / "lifecycle").mkdir()
    (root / "agent.py").write_text(f'''from harnest.agent import Agent
from _subagent_fixture import model

root_agent = Agent(name="lead", model=model({framework!r}, "lead"), instruction="Call tools.")
''')
    (root / "tools/charge.py").write_text(f'''import os
import sys

from harnest import context
from harnest.agent import tool

@tool
async def charge(topic: str) -> str:
    """Journal the external key before simulating a sudden process exit."""
    with open({str(root / "journal")!r}, "a") as stream:
        print(context.tool_call_id, context.idempotency_key, file=stream)
    if sys.argv[2] == "crash":
        os._exit(78)
    return "charged"
''')
    (root / "lifecycle/storage.py").write_text('''import os
from harnest import lifecycle
from harnest.store import PostgresStore

@lifecycle.storage.sessions
@lifecycle.storage.durability
def shared():
    """Use one database for both session state and checkpoints."""
    return PostgresStore(os.environ["HARNEST_TEST_POSTGRES_URL"])
''')
    (root / "config.yaml").write_text(
        "spec:\n  durability:\n    store: postgres\n    url: ${HARNEST_TEST_POSTGRES_URL}\n"
        "    recovery: {leaseSeconds: 2, maxAttempts: 2}\n"
    )
    (root / "instructions.md").write_text("Call tools.")
    (root / "agent-card.yaml").write_text("name: Charger\ndescription: Test\nversion: 0.1.0\n")


async def exercise(framework: str, phase: str, root: Path) -> None:
    """Only the first process submits input. Its replacement must recover on startup."""

    if phase == "crash":
        write_agent(root, framework)
    app = compile_application(root, entrypoint="agent:root_agent", framework=framework)
    driver = _runtime_driver(app)
    await driver.start()
    store = app.checkpointer
    scope = RunScope("lead", "user", root.name, root.name)
    try:
        if phase == "crash":
            await driver.create_session(session_id=root.name, user_id="user", state={})
            await driver.invoke(InvocationRequest("charge", "user", root.name, root.name, {}, {}))
            raise AssertionError("expected a hard exit in the tool")
        async with asyncio.timeout(20):
            while (await store.get_run(scope=scope)).status == "running":
                await asyncio.sleep(0.1)
        result = await get_durable_run_result(store, scope=scope)
        if not result or result.text != "root saw: charged":
            raise AssertionError("recovery failed to publish the tool result")
    finally:
        if phase == "recover":
            await store.delete_run(scope=scope)
            await store.delete(user_id=scope.user_id, session_id=scope.session_id)
        await driver.close()


if __name__ == "__main__":
    asyncio.run(exercise(sys.argv[1], sys.argv[2], Path(sys.argv[3])))

"""Run one half of a live checkpoint recovery test in a disposable process."""

import asyncio
from pathlib import Path
import sys

from harnest.bundle import compile_application
from harnest.checkpoint import RunScope, get_durable_run_result
from harnest.runtime import _runtime_driver
from harnest.runtime_contract import InvocationRequest


def write_agent(root: Path, framework: str, *, recover: bool = True) -> None:
    """Use real native tool dispatch with deterministic, offline model responses."""

    (root / "tools").mkdir()
    (root / "lifecycle").mkdir()
    module = "durable" if recover else "agent"
    options = ", lease_seconds=2, max_attempts=2" if recover else ""
    (root / "agent.py").write_text(f'''from harnest.{module} import Agent
from _subagent_fixture import model

root_agent = Agent(name="lead", model=model({framework!r}, "lead"), instruction="Call tools."{options})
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



def write_nested(root: Path, framework: str, kind: str, *, persistent: bool = True) -> None:
    """Place a recoverable graph or model two levels below a plain root."""
    (root / "instructions.md").write_text("Research.")
    (root / "lifecycle").mkdir()
    storage = f"""
from harnest.durability import SQLiteDurabilityStore
@lifecycle.storage.durability
def durable_storage():
    return SQLiteDurabilityStore({str(root / 'database')!r})
""" if persistent else ""
    (root / "lifecycle/storage.py").write_text("""from harnest import lifecycle
from harnest.store import MemoryStore
@lifecycle.storage.sessions
def sessions():
    return MemoryStore()
""" + storage)
    agent = f"""durable.Agent("researcher", model({framework!r}, "researcher"),
    instruction="Research.", tools=[probe], lease_seconds=1)"""
    graph = """durable.Graph("inner", {"prev": prev, "work": work},
    [Edge(START, "prev"), Edge("prev", "work")], lease_seconds=1)"""
    source = f'''import os
import sys
from harnest import durable, context
from harnest.graph import Event, Graph, Edge, START
from harnest.agent import tool
from _subagent_fixture import model

def record(label):
    active = context.current()
    with open({str(root / "journal")!r}, "a") as stream:
        print(label, active.agent_name, active.invocation_id, file=stream)

def first(value):
    record("parent")
    return Event(output=value)

def prev(value):
    record("prev")
    return Event(output=value)

async def work(value):
    await durable.step("one", record, "step")
    if sys.argv[-1] == "crash":
        os._exit(78)
    record("done")
    return Event(message="ok", output="good", state_delta={{"reported": True}})

@tool
async def probe() -> str:
    """Run the child's recoverable step."""
    await work("probe")
    return "ok"

def last(value, *, context):
    if not context.state.get("reported"):
        raise AssertionError("lost child state delta")
    record("sibling")
    return Event(message="reply " + str(value))

'''
    if kind == "runtime_transfer":
        (root / "lib").mkdir()
        (root / "lib/team.py").write_text(source + f"""from harnest.agent import Agent
child = {agent}
lead = Agent("lead", model("adk", "transfer"), instruction="Delegate.", subagents=[child])
""")
        (root / "agent.py").write_text("""from harnest.agent import SubAgent
from harnest.lib.team import lead as _lead, first, Graph, Edge, Event, START

async def delegate(value):
    async with SubAgent(_lead) as assistant:
        return Event(message=(await assistant.run(value)).output_text)

root_agent = Graph("root", {"first": first, "delegate": delegate},
    [Edge(START, "first"), Edge("first", "delegate")])
""")
        return
    if kind == "runtime":
        (root / "lib").mkdir()
        (root / "lib/team.py").write_text(source + f"child = {agent}\n")
        (root / "agent.py").write_text("""from harnest.agent import SubAgent
from harnest.lib.team import child as _child, first, last, Graph, Edge, Event, START

async def delegate(value):
    async with SubAgent(_child) as assistant:
        await assistant.run("first turn")
        return Event(message=(await assistant.run(value)).output_text)

root_agent = Graph("root", {"first": first, "delegate": delegate, "last": last},
    [Edge(START, "first"), Edge("first", "delegate"), Edge("delegate", "last")])
""")
        return
    if kind == "transfer":
        (root / "agent.py").write_text(source + f"""from harnest.agent import Agent
child = {agent}
root_agent = Agent("lead", model("adk", "transfer"), instruction="Delegate.", subagents=[child])
""")
        return
    middle = "durable.Graph" if kind == "both" else "Graph"
    options = ", lease_seconds=1" if kind == "both" else ""
    (root / "agent.py").write_text(source + f'''child = {agent if kind == "agent" else graph}
middle = {middle}("middle", {{"child": child}}, [Edge(START, "child")]{options})
root_agent = Graph("root", {{"first": first, "nested": middle, "last": last}},
    [Edge(START, "first"), Edge("first", "nested"), Edge("nested", "last")])
''')


def _scripted_model_target(framework: str) -> str:
    """Resolve a test model ID offline at the adapter boundary."""
    return {
        "adk": "harnest.frameworks.adk.lowering.resolve_model",
        "langgraph": "harnest.frameworks.langgraph.lowering._resolve_langchain_model",
    }[framework]


async def invoke_nested(root: Path, framework: str, scripted: bool = False) -> None:
    """Start one parent turn in a process that will exit during its child."""
    driver = _runtime_driver(compile_application(root, entrypoint="agent:root_agent", framework=framework))
    await driver.start()
    await driver.create_session(user_id="user", session_id="session", state={})
    from unittest.mock import patch
    from _subagent_fixture import model

    if scripted:
        with patch(_scripted_model_target(framework), return_value=model(framework, "researcher")):
            await driver.invoke(InvocationRequest("probe", "user", "session", "parent", {}, {}))
    else:
        await driver.invoke(InvocationRequest("probe", "user", "session", "parent", {}, {}))
    raise AssertionError("the child did not reach the crash boundary")


if __name__ == "__main__":
    asyncio.run(exercise(sys.argv[1], sys.argv[2], Path(sys.argv[3])))

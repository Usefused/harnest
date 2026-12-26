"""Runs the Python agent above through the embedded host."""
import asyncio
import os
from harnest import Runtime


async def check():
    """Require both a delta and a lifecycle-adjusted response."""
    events = []
    runtime = Runtime(root_agent, binary=os.environ["HARNEST_CONTRACT_CLI"])
    try:
        result = await runtime.run("hello", user_id="ada", session_id="s", on_event=events.append)
        assert result.text == "answer!" and any(e["type"] == "text.delta" for e in events), (result, events)
        plain = await runtime.run("hello", user_id="ada", session_id="second")
        assert plain.text == "answer!", plain
    finally:
        await runtime.close()


asyncio.run(check())

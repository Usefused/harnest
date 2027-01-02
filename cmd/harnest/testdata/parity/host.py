"""Runs the Python agent above through the embedded host."""
import asyncio
import json
from urllib.request import Request, urlopen
import os
from harnest.sdk import Runtime, task


@task
async def embedded_task() -> int:
    """Return a known result from an explicitly registered standalone task."""
    return 42


async def check():
    """Require both a delta and a lifecycle-adjusted response."""
    events = []
    runtime = Runtime(root_agent, units=[embedded_task], binary=os.environ["HARNEST_CONTRACT_CLI"])
    try:
        base = await runtime.serve()
        # Keep the loop available for the provider's reverse call.
        with await asyncio.to_thread(urlopen, Request(base + "/fixture", headers={"X-User": "ada"}), timeout=10) as response:
            assert response.status == 201 and await asyncio.to_thread(response.read) == b"ok"
        result = await runtime.run("hello", user_id="ada", session_id="s", on_event=events.append)
        assert any(e["type"] == "ui.event" for e in events), events
        assert result.text == "answer!" and any(e["type"] == "text.delta" for e in events), (result, events)
        plain = await runtime.run("hello", user_id="ada", session_id="second")
        assert plain.text == "answer!", plain
        request = Request(base + "/responses", b'{"sessionId":"s","input":"hello"}',
                          {"Content-Type": "application/json", "X-User": "ada"})
        with await asyncio.to_thread(urlopen, request, timeout=10) as response:
            assert response.status == 200 and b"answer!" in await asyncio.to_thread(response.read)
        report = await runtime.evaluate(json.loads(os.environ["PARITY_SET"]), user_id="ada", config={"trajectory": "strict"})
        assert report["trajectory"] == "strict" and report["summary"]["passedCases"] == 1, report
        for output_format in ("text", "json", "ndjson"):
            lines = []
            await runtime.run_to("hello", lines.append, format=output_format, session_id="s", user_id="ada")
            # Only NDJSON streams events before the terminal result.
            assert (len(lines) > 1) == (output_format == "ndjson")
            assert (lines[0].strip() if output_format == "text" else json.loads(lines[-1])["text"]) == "answer!"
    finally:
        await runtime.close()


asyncio.run(check())

"""Run the js-units agent end to end against a scripted local model.

Compiles the agent, serves it with Harnest's runtime, and holds three
conversations through the public HTTP API: a small credit, a large credit that
waits for human approval, closing a ticket behind a declared approval, and
resolving a ticket with a TypeScript tool that calls other tools and a store.
The scripted model (scripted_model.py) stands in for a real LLM so the run
needs no API key; every tool call and approval is real.

Run from the repository root with Harnest importable, Node.js 18+ on PATH, and
esbuild installed (`npm install` in examples/js-units, or esbuild on PATH):

    python examples/js-units/demo/run_demo.py
"""

from __future__ import annotations

import json
import os
import socket
import subprocess
import sys
import tempfile
import time
import urllib.request
from pathlib import Path
from typing import Any


AGENT = Path(__file__).resolve().parents[1]


def free_port() -> int:
    with socket.socket() as probe:
        probe.bind(("127.0.0.1", 0))
        return int(probe.getsockname()[1])


def post(base: str, path: str, body: dict[str, Any]) -> dict[str, Any]:
    request = urllib.request.Request(
        base + path, data=json.dumps(body).encode(), headers={"content-type": "application/json"}
    )
    with urllib.request.urlopen(request, timeout=60) as response:
        return json.loads(response.read())


def wait_for(url: str, process: subprocess.Popen[bytes]) -> None:
    for _ in range(120):
        if process.poll() is not None:
            raise SystemExit(f"agent exited early with code {process.returncode}")
        try:
            urllib.request.urlopen(url, timeout=1)
            return
        except OSError:
            time.sleep(0.5)
    raise SystemExit("agent did not become healthy")


def show(title: str, response: dict[str, Any]) -> None:
    print(f"\n=== {title}")
    for item in response.get("output", []):
        if item.get("type") == "tool_call":
            print(f"  model called {item['name']}({json.dumps(item['arguments'], ensure_ascii=False)})")
        elif item.get("type") == "tool_result":
            print(f"    -> {item['name']} returned {json.dumps(item['output'], ensure_ascii=False)}")
    if response.get("status") == "requires_action":
        action = response["requiredAction"]
        print(f"  PAUSED for a human: {action['message']}  ({action['action']})")
    else:
        print(f"  status: {response.get('status')}  reply: {response.get('outputText')!r}")


def converse(base: str) -> None:
    show("Credit £25 (under the £50 limit)",
         post(base, "/responses", {"input": "Ticket T-100: please credit £25 for the late delivery."}))

    paused = post(base, "/responses", {"input": "Ticket T-200: credit £80 for the damaged item."})
    show("Credit £80 (over the limit)", paused)
    show("...a human approves",
         post(base, f"/approvals/{paused['requiredAction']['id']}", {"decision": "approve"}))

    closing = post(base, "/responses", {"input": "Please close ticket T-200, the replacement arrived."})
    show("Close a ticket (Harnest asks before every close)", closing)
    print("  ...a human denies:", post(base, f"/approvals/{closing['requiredAction']['id']}", {"decision": "deny"}))

    resolving = post(base, "/responses", {"input": "Please resolve ticket T-100."})
    show("Resolve a ticket (a TypeScript tool calling other tools and a store)", resolving)
    show("...a human approves the close inside it",
         post(base, f"/approvals/{resolving['requiredAction']['id']}", {"decision": "approve"}))


def main() -> None:
    model_port, agent_port = free_port(), free_port()
    environment = {
        **os.environ,
        "OPENAI_MODEL": "scripted",
        "OPENAI_BASE_URL": f"http://127.0.0.1:{model_port}/v1",
        "OPENAI_API_KEY": "not-needed",
        "HELPDESK_API_TOKEN": "demo-helpdesk-token",
    }
    with tempfile.TemporaryDirectory() as artifact:
        subprocess.run(
            [sys.executable, "-m", "harnest.cli", "compile", str(AGENT), "--output", artifact],
            check=True, env=environment, stdout=subprocess.DEVNULL,
        )
        model = subprocess.Popen([sys.executable, str(Path(__file__).with_name("scripted_model.py")), str(model_port)])
        log = open(Path(artifact) / "agent.log", "wb")
        agent = subprocess.Popen(
            [sys.executable, "-m", "harnest.runtime", "--artifact", artifact, "serve",
             "--host", "127.0.0.1", "--port", str(agent_port)],
            env=environment, stdout=log, stderr=subprocess.STDOUT, cwd=artifact,
        )
        try:
            base = f"http://127.0.0.1:{agent_port}"
            wait_for(base + "/healthz", agent)
            converse(base)
            time.sleep(1)  # let queued tasks finish so their logs appear
        finally:
            agent.terminate()
            model.terminate()
            agent.wait(timeout=30)
            log.close()
        print("\n=== Unit and task log lines from the agent")
        for line in (Path(artifact) / "agent.log").read_text().splitlines():
            if '"compiled unit' in line or '"task.execute"' in line:
                event = json.loads(line)
                print("  " + event["event"])


if __name__ == "__main__":
    main()

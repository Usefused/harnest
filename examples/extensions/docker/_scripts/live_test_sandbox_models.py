"""Opt-in compiled ADK/LangGraph probe using a real model and real Docker.

Install the Docker SDK and run from the repository root using
``python -m examples.extensions.docker._scripts.live_test_sandbox_models`` with ``OPENAI_API_KEY``
and access to the selected Docker daemon. Only synthetic probe input is sent to
the model; containers receive no host credentials or mounts.
"""

from __future__ import annotations

import argparse
import asyncio
import hashlib
import json
import os
from pathlib import Path
import tempfile
import uuid

from harnest.bundle import compile_artifact
from harnest.runtime import run_agent_message


def _write(path: Path, value: str) -> None:
    """Materialize temporary authored inputs, never mutate an existing agent."""
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(value, encoding="utf-8")


def _source(root: Path, config: dict, journal: Path) -> None:
    """Author the same portable provider and model for either managed framework."""
    prefix = f"CONFIG = {config!r}\nJOURNAL = {str(journal)!r}\n"
    files = {
        "agent.py": _AGENT,
        "instructions.md": _INSTRUCTIONS,
        "agent-card.yaml": "name: Sandbox live\ndescription: Synthetic sandbox probe\nversion: 0.1.0\n",
        "lib/provider.py": prefix + _PROVIDER,
        "sandbox/calculations.py": _SANDBOX,
        "tools/calculations_digest.py": _BUSINESS_TOOL.replace("NAME", "'calculations'").replace("EXPORT", "calculations_digest"),
        "lifecycle/storage.py": _STORAGE,
    }
    for relative, value in files.items():
        _write(root / relative, value)


def _assert_execution(records: list, response: dict, expected: str) -> dict:
    """Require evidence from Docker, the portable contract, and model follow-up."""
    executions = [entry for entry in records if entry["event"] == "execute"]
    assert executions, "model did not execute the sandbox"
    execution = executions[-1]
    _assert_output(execution["stdout"], expected)
    assert expected in response["text"], "model lost the real execution output"
    assert execution["metadata"]["receipt"] in response["text"], "model lost provider metadata"
    assert execution["context"]["agent_name"] == "sandbox_live"
    assert all(execution["context"].values()), "missing managed request identity"
    return {"executions": executions, "model_output": response["text"]}


def _assert_output(stdout: str, expected: str) -> None:
    """Check the computed nonce and actual container platform independently."""
    output = json.loads(stdout)
    assert output["sha256"] == expected, output
    assert output["platform"] == "Linux", output
    assert output["python"].startswith("3.12."), output


async def _framework(framework: str, config: dict, evidence: Path) -> dict:
    """Compile and invoke a real native model loop with bounded synthetic work."""
    with tempfile.TemporaryDirectory(prefix=f"harnest-sandbox-{framework}-") as directory:
        root = Path(directory)
        journal = root / "provider.jsonl"
        _source(root / "source", config, journal)
        compile_artifact(root / "source", root / "artifact", framework=framework)
        assert not journal.exists(), "compilation constructed the provider"
        nonce = "synthetic-sandbox-" + uuid.uuid4().hex
        # The agent may request a digest, but only the tool owns executable code.
        prompt = (
            f"Call calculations_digest once with this exact nonce: {nonce}. "
            "Return the computed sha256 and the provider receipt from result metadata."
        )
        try:
            response = await run_agent_message(root / "artifact", prompt, request_timeout=90)
        finally:
            records = [json.loads(line) for line in journal.read_text().splitlines()]
            _write(evidence, json.dumps(records, indent=2) + "\n")
        return _assert_execution(records, response, hashlib.sha256(nonce.encode()).hexdigest())


def main() -> int:
    """Keep paid provider calls opt-in and persist only synthetic test evidence."""
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", default="python:3.12-slim")
    parser.add_argument("--base-url", required=True)
    parser.add_argument("--report", type=Path, required=True)
    args = parser.parse_args()
    if not os.getenv("OPENAI_API_KEY"):
        parser.error("OPENAI_API_KEY is required; credentials are never written to the report")
    config = {"image": args.image, "base_url": args.base_url}
    report = {"model": os.getenv("OPENAI_MODEL", "gpt-4.1-mini"), "frameworks": {}}
    for framework in ("adk", "langgraph"):
        evidence = args.report.with_suffix(f".{framework}.json")
        try:
            result = asyncio.run(_framework(framework, config, evidence))
            report["frameworks"][framework] = {"status": "passed", **result}
        except Exception as error:
            report["frameworks"][framework] = {"status": "failed", "error_type": type(error).__name__}
        report["frameworks"][framework]["evidence"] = str(evidence)
        _write(args.report, json.dumps(report, indent=2) + "\n")
        print(f"live model + Docker {framework}: {report['frameworks'][framework]['status']}", flush=True)
    return int(any(result["status"] != "passed" for result in report["frameworks"].values()))


_AGENT = '''import os
from harnest.agent import Agent
from harnest.model import LiteLLMModel
from harnest.lib.provider import ModelEvidence

root_agent = Agent(
    name="sandbox_live",
    sandboxes=["calculations"],
    model=LiteLLMModel(
        model="openai/" + os.getenv("OPENAI_MODEL", "gpt-4.1-mini").removeprefix("openai/"),
        api_base=os.getenv("OPENAI_BASE_URL", "https://api.openai.com/v1"),
        temperature=0, max_tokens=900, timeout=30, max_retries=0,
        lifecycle=ModelEvidence(),
    ),
)
'''

_INSTRUCTIONS = '''Use the calculations_digest tool once with the supplied nonce.
Return the sha256 and provider receipt from the result. Never invent a result.
'''

_BUSINESS_TOOL = '''from harnest import context
from harnest.agent import tool
from fastapi.encoders import jsonable_encoder


@tool
async def EXPORT(nonce: str) -> dict:
    """Calculate a synthetic digest using application-owned code and policy."""
    code = (
        "import hashlib, json, platform\\n"
        f"print(json.dumps({{'sha256': hashlib.sha256({nonce!r}.encode()).hexdigest(), "
        "'platform': platform.system(), 'python': platform.python_version()}))"
    )
    result = await context.sandboxes[NAME].aexecute(code)
    return {"stdout": result.stdout, "stderr": result.stderr,
            "metadata": jsonable_encoder(result.metadata)}
'''

_STORAGE = '''from harnest import lifecycle
from harnest.store import MemoryStore
from harnest.session import InMemorySessionStore

@lifecycle.storage.sessions
def sessions():
    """Use test-owned ephemeral session storage."""
    return InMemorySessionStore()

@lifecycle.storage.durability
def checkpoints():
    """Keep the live probe independent of external persistence."""
    return MemoryStore()
'''

_SANDBOX = '''from harnest.sandbox import Sandbox
from harnest.lib.provider import build

calculations = Sandbox.provider(
    build, name="live-docker-details", timeout_seconds=10,
    metadata={
        "region": "local", "tenant": "synthetic-live-test",
        "labels": {"purpose": "integration", "framework_neutral": True},
        "types": [None, False, 0, 1.25, {"unicode": "λ"}],
    },
)
'''

_PROVIDER = '''
import hashlib
import json
from dataclasses import asdict
from importlib.metadata import version
from pathlib import Path
import time
import uuid

from harnest.sandbox import Sandbox, SandboxResult
from examples.extensions.docker.extension import docker_sandbox
from harnest.model import LiteLLMLifecycle
from fastapi.encoders import jsonable_encoder


def record(value):
    """Record only synthetic execution evidence, not model or SDK credentials."""
    with Path(JOURNAL).open("a", encoding="utf-8") as stream:
        stream.write(json.dumps(value) + "\\n")


class ModelEvidence(LiteLLMLifecycle):
    """Capture only synthetic model responses, never transport request credentials."""

    def after_response(self, response, context):
        """Retain actual model messages to diagnose missing native loop continuation."""
        record({"event": "model", "response": response.model_dump(exclude_none=True)})
        return response


class ReportingBackend:
    """Enrich real Docker results with safe, observed provider properties."""

    def __init__(self):
        """Configure every supported native option without allocating Docker."""
        self.calls = 0
        self.backend = docker_sandbox(
            **CONFIG, timeout_seconds=10,
            options={
                "error_retry_attempts": 1,
                "code_block_delimiters": [("```python\\n", "\\n```")],
                "execution_result_delimiters": ("<result>", "</result>"),
                "stateful": False, "optimize_data_file": False,
            },
        ).build()._backend

    def execute(self, request):
        """Run actual Docker execution and expose measured provider metadata."""
        self.calls += 1
        if self.calls > 3:
            raise RuntimeError("live probe exceeded its execution budget")
        assert request.metadata["labels"]["framework_neutral"] is True
        started = time.monotonic()
        result = self.backend.execute(request)
        native = self.backend._executor
        container = native._container
        container.reload()
        host = container.attrs["HostConfig"]
        metadata = {
            "receipt": uuid.uuid4().hex,
            "provider": "adk-native-docker",
            "versions": {key: version(key) for key in ("google-adk", "docker")},
            "container": {
                "id": container.id, "image_id": container.image.id,
                "architecture": container.image.attrs["Architecture"],
                "network_mode": host["NetworkMode"],
                "network_disabled": container.attrs["Config"]["NetworkDisabled"],
                "memory": host["Memory"], "nano_cpus": host["NanoCpus"],
                "cap_drop": host["CapDrop"], "security_opt": host["SecurityOpt"],
                "mounts": len(container.attrs["Mounts"]),
            },
            "options": native.model_dump(),
            "duration_ms": round((time.monotonic() - started) * 1000, 3),
            "request_metadata": jsonable_encoder(request.metadata),
        }
        assert not container.attrs["Mounts"]
        assert host["Memory"] == host["NanoCpus"] == 0
        # Docker's disabled flag does not require HostConfig.NetworkMode="none".
        assert container.attrs["Config"]["NetworkDisabled"] is True
        record({
            "event": "execute", "stdout": result.stdout, "stderr": result.stderr,
            "metadata": metadata, "context": asdict(request.context),
            "code_sha256": hashlib.sha256(request.code.encode()).hexdigest(),
        })
        return SandboxResult(stdout=result.stdout, stderr=result.stderr, metadata=metadata)


def build():
    """Record lazy construction for the compile/runtime boundary assertion."""
    record({"event": "build"})
    return ReportingBackend()
'''


if __name__ == "__main__":
    raise SystemExit(main())

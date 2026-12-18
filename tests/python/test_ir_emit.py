"""Verify Python-to-agent-ir.json compilation, JSON schema validity, and Go IR loading end to end."""

from __future__ import annotations

import json
import os
from pathlib import Path
import subprocess
from typing import Any

from jsonschema import Draft202012Validator
from pydantic import BaseModel, Field
import pytest

from harnest.agent import Agent, client_tool, tool
from harnest.agent.approval import require_human_approval
from harnest.graph import START, Edge, Graph, Join
from harnest.ir_emit import emit_ir, emit_ir_file, load_agent_target
from harnest.mcp import MCPClient
from harnest.model import DeferredModel, LiteLLMModel
from harnest.tokens import TokenPolicy

_ROOT = Path(__file__).resolve().parents[2]
_IR_SCHEMA = json.loads((_ROOT / "schemas/agent-ir.schema.json").read_text(encoding="utf-8"))
_IR_VALIDATOR = Draft202012Validator(_IR_SCHEMA)


class _TicketInput(BaseModel):
    """Structured ticket payload for inputSchema lowering."""

    ticket_id: str
    summary: str


class _TriageDecision(BaseModel):
    """Structured output payload for outputSchema lowering."""

    queue: str = Field(min_length=1)
    urgent: bool = False


def _verify_with_go(ir_path: Path) -> None:
    """Invoke the Go agentir package to LoadFile and ValidateDeep an emitted agent-ir.json."""

    env = {
        **os.environ,
        "GOCACHE": str(_ROOT / ".cache/go-build"),
        "HARNEST_E2E_IR_FILE": str(ir_path),
    }
    proc = subprocess.run(
        ["go", "test", "./internal/agentir", "-run", "^TestE2EVerifyIRFileFromEnv$", "-count=1"],
        cwd=_ROOT,
        env=env,
        capture_output=True,
        text=True,
        check=False,
    )
    # Fail with full Go output if canonical decoding or deep validation rejects the IR.
    if proc.returncode != 0:
        raise AssertionError(
            f"Go ValidateDeep failed for {ir_path}:\nSTDOUT:\n{proc.stdout}\nSTDERR:\n{proc.stderr}"
        )


@pytest.mark.parametrize(
    ("example_rel", "expected_kind", "expected_id", "expected_python_required", "expected_packaging"),
    [
        ("examples/self-serve/agents/helpdesk", "agent", "helpdesk", True, "host"),
        ("examples/mcp-agent", "agent", "mcp_agent", False, "none"),
        ("examples/jev-triage", "graph", "jev_triage", True, "host"),
    ],
)
def test_e2e_emit_examples_validate_schema_and_go_deep(
    tmp_path: Path,
    example_rel: str,
    expected_kind: str,
    expected_id: str,
    expected_python_required: bool,
    expected_packaging: str,
) -> None:
    """Compile real example bundles to agent-ir.json on disk and validate with jsonschema and Go."""

    example_dir = _ROOT / example_rel
    target = load_agent_target(example_dir)
    out_one = tmp_path / "one" / "agent-ir.json"
    out_two = tmp_path / "two" / "agent-ir.json"

    emit_ir_file(target, out_one, bundle_root=example_dir)
    emit_ir_file(example_dir, out_two)

    raw_one = out_one.read_text(encoding="utf-8")
    raw_two = out_two.read_text(encoding="utf-8")
    # Ensure deterministic emission regardless of whether caller passed loaded target or directory.
    assert raw_one == raw_two

    doc = json.loads(raw_one)
    _IR_VALIDATOR.validate(doc)
    assert doc["apiVersion"] == "harnest.dev/ir/v1"
    assert doc["digest"].startswith("sha256:")
    assert doc["entrypoint"] == {"kind": expected_kind, "id": expected_id}
    assert doc["runtime"]["python"] == {
        "required": expected_python_required,
        "packaging": expected_packaging,
        "version": "3.12",
    }
    # Ensure helpdesk's config.yaml placeholder OPENAI_MODEL/OPENAI_BASE_URL stay env-backed.
    if example_rel == "examples/self-serve/agents/helpdesk":
        _assert_env_backed_openai_model(doc["models"]["default"])
    _verify_with_go(out_one)


def _assert_env_backed_openai_model(model_spec: dict[str, Any]) -> None:
    """Assert that env-backed OpenAI model specs reference env vars instead of placeholder literals."""

    assert model_spec["modelEnv"] == "OPENAI_MODEL"
    assert model_spec["baseUrlEnv"] == "OPENAI_BASE_URL"
    assert model_spec["model"] != "your-model"
    assert "baseUrl" not in model_spec


def test_e2e_zero_python_mcp_and_schemas_pass_go_validation(tmp_path: Path) -> None:
    """Lower an MCP-only Agent with Pydantic schemas and TokenPolicy to zero-Python IR."""

    mcp = MCPClient.streamable_http(
        "${DOCS_MCP_URL}",
        headers={"Authorization": "Bearer ${DOCS_TOKEN}"},
        tools=("search_docs",),
        prefix="docs",
    )
    specialist = Agent(
        name="specialist",
        model=LiteLLMModel("anthropic/claude-sonnet-4-5", max_tokens=512, temperature=0.2),
        instruction="Inspect technical logs.",
        history="turn",
    )
    root = Agent(
        name="router",
        description="Route requests with structured schemas.",
        model=DeferredModel(lambda: "openai/gpt-4o-mini"),
        instruction="Route carefully.",
        input_schema=_TicketInput,
        output_schema=_TriageDecision,
        output_key="decision",
        mcp=(mcp,),
        subagents=(specialist,),
        token_policy=TokenPolicy(max_model_calls=6, max_input_tokens=8000),
    )

    out_file = emit_ir_file(root, tmp_path / "agent-ir.json")
    doc = json.loads(out_file.read_text(encoding="utf-8"))
    _IR_VALIDATOR.validate(doc)
    assert doc["runtime"]["python"] == {"required": False, "packaging": "none"}
    assert doc["agents"]["specialist"]["history"] == "last_turn"
    assert doc["agents"]["router"]["loop"] == {"maxSteps": 6, "maxTokens": 8000}
    assert doc["agents"]["router"]["outputKey"] == "decision"
    assert "properties" in doc["agents"]["router"]["inputSchema"]
    assert "properties" in doc["agents"]["router"]["outputSchema"]
    assert doc["mcpServers"]["docs"]["transport"] == "streamable_http"
    _verify_with_go(out_file)


def test_e2e_graph_with_join_routes_and_tools_passes_go_validation(tmp_path: Path) -> None:
    """Lower a Graph with branch routes, Join node, and typed @tool unit into validated IR."""

    @tool
    def score_ticket(summary: str, urgent: bool = False) -> _TriageDecision:
        """Score a support ticket."""
        return _TriageDecision(queue="support", urgent=urgent)

    def finalize(payload: Any) -> str:
        """Finalize response."""
        return str(payload)

    responder = Agent(
        name="responder",
        model="openai/gpt-4o-mini",
        instruction="Draft reply.",
        tools=(score_ticket,),
    )
    workflow = Graph(
        name="triage_flow",
        description="Parallel route and join workflow.",
        max_concurrency=2,
        nodes={
            "responder": responder,
            "score": score_ticket,
            "merge": Join(),
            "finish": finalize,
        },
        edges=(
            Edge(START, "score"),
            Edge("score", "responder", route=("a", "b")),
            Edge("score", "merge"),
            Edge("responder", "merge"),
            Edge("merge", "finish"),
        ),
    )

    out_file = emit_ir_file(workflow, tmp_path / "graph-ir.json")
    doc = json.loads(out_file.read_text(encoding="utf-8"))
    _IR_VALIDATOR.validate(doc)
    assert doc["runtime"]["python"] == {"required": True, "packaging": "host"}
    assert doc["graphs"]["triage_flow"]["nodes"]["merge"] == {"kind": "join"}
    assert len(doc["graphs"]["triage_flow"]["edges"]) == 6
    assert "outputSchema" in doc["tools"]["score_ticket"]
    _verify_with_go(out_file)


def test_hooks_directory_marks_python_required_and_rejects_packaging_none(tmp_path: Path) -> None:
    """Discover lifecycle hooks into agent.hooks and enforce Python packaging consistency."""

    bundle = tmp_path / "hooked"
    (bundle / "lifecycle").mkdir(parents=True)
    (bundle / "instructions.md").write_text("Follow hooks.\n", encoding="utf-8")
    (bundle / "agent.py").write_text(
        "from harnest.agent import Agent\n"
        "root_agent = Agent(name='hooked', model='openai/gpt-4o-mini')\n",
        encoding="utf-8",
    )
    (bundle / "lifecycle" / "guard.py").write_text(
        "from harnest import lifecycle\n"
        "@lifecycle.model.before\n"
        "def inspect_prompt(request, context):\n"
        "    return None\n",
        encoding="utf-8",
    )

    doc = emit_ir(bundle)
    _IR_VALIDATOR.validate(doc)
    assert doc["agents"]["hooked"]["hooks"] == {"before_model": "lifecycle.guard:inspect_prompt"}
    assert doc["runtime"]["python"] == {"required": True, "packaging": "host"}

    # Reject packaging="none" when Python hooks are present.
    with pytest.raises(ValueError, match="cannot be 'none'"):
        emit_ir(bundle, packaging="none")


def test_approval_options_thinking_and_client_tool() -> None:
    """Emit ApprovalPolicy options, thinking=true/false, and client_tool without requiring Python."""

    @tool
    @require_human_approval(message="Approve delete?", on_deny="end_run")
    def delete_record(record_id: str) -> str:
        """Delete a record."""
        return record_id

    @require_human_approval(message="Approve read?", tools=("read_one",), on_deny="tell_model")
    @tool
    def read_record(record_id: str) -> str:
        """Read a record."""
        return record_id

    @client_tool
    def pick_file(label: str) -> str:
        """Ask the client to pick a file."""
        return label

    # Client-tool-only agent must not require Python runtime.
    client_only = Agent(
        name="client_only",
        model=LiteLLMModel("anthropic/claude-sonnet-4-5", thinking=True),
        instruction="Use client tool.",
        tools=(pick_file,),
    )
    client_doc = emit_ir(client_only)
    _IR_VALIDATOR.validate(client_doc)
    assert client_doc["runtime"]["python"] == {"required": False, "packaging": "none"}
    assert client_doc["tools"]["pick_file"]["runtime"]["kind"] == "native_go"
    assert client_doc["tools"]["pick_file"]["options"]["clientTool"] is True
    assert client_doc["models"]["default"]["thinking"] is True

    # Approval-decorated tools emit approval mode and schema-valid onDeny without AttributeError.
    approved = Agent(
        name="approved",
        model=LiteLLMModel("openai/gpt-4o-mini", thinking=False),
        instruction="Run safely.",
        tools=(delete_record, read_record),
    )
    approved_doc = emit_ir(approved)
    _IR_VALIDATOR.validate(approved_doc)
    assert approved_doc["tools"]["delete_record"]["options"]["approval"] == "always"
    assert approved_doc["tools"]["delete_record"]["options"]["onDeny"] == "fail"
    assert approved_doc["tools"]["read_record"]["options"]["approval"] == "selective"
    assert approved_doc["tools"]["read_record"]["options"]["onDeny"] == "tell_model"
    assert approved_doc["models"]["default"]["thinking"] is False


def test_runtime_metadata_and_env_default_model_emission(tmp_path: Path) -> None:
    """Emit runtime.python.version/packaging from config.yaml and preserve default_model with modelEnv."""

    bundle = tmp_path / "meta"
    bundle.mkdir()
    (bundle / "config.yaml").write_text(
        "apiVersion: harnest.dev/v1alpha1\n"
        "kind: Agent\n"
        "metadata:\n"
        "  name: meta-agent\n"
        "spec:\n"
        "  entrypoint: agent:root_agent\n"
        "  runtime:\n"
        "    version: '3.13'\n"
        "    packaging: container\n",
        encoding="utf-8",
    )
    (bundle / "agent.py").write_text(
        "from harnest.agent import Agent\n"
        "from harnest.model import LiteLLMModel\n"
        "root_agent = Agent(name='meta_agent', model=LiteLLMModel.from_openai_environment(default_model='gpt-4o-mini'))\n",
        encoding="utf-8",
    )
    meta_doc = emit_ir(bundle)
    _IR_VALIDATOR.validate(meta_doc)
    assert meta_doc["runtime"]["python"] == {
        "required": False,
        "packaging": "container",
        "version": "3.13",
    }
    assert meta_doc["models"]["default"]["model"] == "gpt-4o-mini"
    assert meta_doc["models"]["default"]["modelEnv"] == "OPENAI_MODEL"
    assert meta_doc["models"]["default"]["baseUrlEnv"] == "OPENAI_BASE_URL"


def test_mcp_header_secret_leak_rejected() -> None:
    """Reject literal plaintext MCP header values while permitting env var names and ${VAR} templates."""

    secret_mcp = MCPClient.streamable_http(
        "https://mcp.example.invalid/mcp",
        headers={"Authorization": "Bearer sk-live-secret-123"},
        prefix="bad",
    )
    agent_bad = Agent(name="bad_mcp", model="openai/gpt-4o-mini", mcp=(secret_mcp,))
    with pytest.raises(ValueError, match="literal secret"):
        emit_ir(agent_bad)

    mixed_mcp = MCPClient.streamable_http(
        "https://mcp.example.invalid/mcp",
        headers={"Authorization": "Bearer ${TOKEN} sk-extra"},
        prefix="mixed",
    )
    with pytest.raises(ValueError, match="literal secret"):
        emit_ir(Agent(name="mixed_mcp", model="openai/gpt-4o-mini", mcp=(mixed_mcp,)))

    good_mcp = MCPClient.streamable_http(
        "https://mcp.example.invalid/mcp",
        headers={"Authorization": "Bearer ${MCP_TOKEN}", "X-API-Key": "MCP_API_KEY"},
        prefix="good",
    )
    good_doc = emit_ir(Agent(name="good_mcp", model="openai/gpt-4o-mini", mcp=(good_mcp,)))
    _IR_VALIDATOR.validate(good_doc)
    assert good_doc["mcpServers"]["good"]["headersEnv"] == {
        "Authorization": "Bearer ${MCP_TOKEN}",
        "X-API-Key": "MCP_API_KEY",
    }

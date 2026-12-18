"""End-to-end LoopProtocol v1 conformance and cross-language bridge tests."""

from __future__ import annotations

import asyncio
from collections.abc import Mapping, Sequence
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
from typing import Any
import unittest


ROOT = Path(__file__).resolve().parents[2]
CASES_PATH = ROOT / "sdk" / "loop-protocol" / "conformance" / "cases.json"
ADK_SRC = ROOT / "packages" / "harnest-loop-adk" / "src"
LANGGRAPH_SRC = ROOT / "packages" / "harnest-loop-langgraph" / "src"

ADK_CONFORMANCE_TARGET = '''"""Duck-typed ADK agent implementing all LoopProtocol conformance cases."""
import asyncio
from harnest_loop_adk import LoopFailure, SuspendLoop, get_harness_client, get_harness_tools

class ConformanceADKAgent:
    name = "adk_conformance"

    async def run_async(self, run: dict | None = None, **kwargs):
        del kwargs
        payload = run or {}
        text = str((payload.get("input") or {}).get("text") or "")
        if text == "stream_full_turn":
            yield {"type": "step.started", "step": 1}
            yield {"type": "reasoning.delta", "text": "Checking order #123"}
            yield {"type": "tool.call", "call_id": "tc-1", "name": "lookup_order", "input": {"order_id": "123"}}
            out = await get_harness_tools()["lookup_order"](order_id="123")
            yield {"type": "tool.result", "call_id": "tc-1", "name": "lookup_order", "output": out}
            yield {"type": "text.delta", "text": f"Your order #123 is {out['status']}."}
            yield {"type": "state.delta", "delta": {"last_order_id": "123"}}
            yield {"type": "usage", "input_tokens": 120, "output_tokens": 32}
            return
        if text == "callback_roundtrip":
            client = get_harness_client()
            st = await client.get_state()
            apr = await client.request_approval("refund_order", "Approve refund?")
            out = await client.call_tool("lookup_order", {"order_id": "456"})
            yield {"type": "text.delta", "text": f"tier={st['tier']} approved={apr['approved']} status={out['status']}"}
            return
        if text == "suspend_for_approval":
            raise SuspendLoop(
                reason="approval", continuation_id="apr_adk_1", message="Approve refund?",
                payload={"amount": 5000}, state={"checkpoint": "adk-cp-1"},
            )
        if text == "slow_cancellable_run":
            await asyncio.sleep(5)
            yield {"type": "text.delta", "text": "finished"}
            return
        if text == "trigger_retryable_error":
            raise LoopFailure("model_error", "upstream 503", retryable=True)
        yield {"type": "text.delta", "text": text}

    async def resume_async(self, resume: dict | None = None, **kwargs):
        del kwargs
        approved = bool(((resume or {}).get("payload") or {}).get("approved"))
        yield {"type": "text.delta", "text": f"refund approved={approved}"}

agent = ConformanceADKAgent()
'''

LANGGRAPH_CONFORMANCE_TARGET = '''"""Real LangGraph StateGraph implementing all LoopProtocol conformance cases."""
import asyncio
from typing import Any, TypedDict
from langgraph.checkpoint.memory import InMemorySaver
from langgraph.graph import END, START, StateGraph
from langgraph.types import interrupt
from harnest_loop_langgraph import LoopFailure, get_harness_client, get_harness_tools

class ConformanceState(TypedDict):
    text: str
    output: str
    last_order_id: str

async def prepare_node(state: ConformanceState) -> dict[str, Any]:
    del state
    return {}

async def dispatch_node(state: ConformanceState) -> dict[str, Any]:
    text = state.get("text", "")
    client = get_harness_client()
    if text == "stream_full_turn":
        await client.emit({"type": "reasoning.delta", "text": "Checking order #123"})
        await client.emit({"type": "tool.call", "call_id": "tc-1", "name": "lookup_order", "input": {"order_id": "123"}})
        out = await get_harness_tools()["lookup_order"](order_id="123")
        await client.emit({"type": "tool.result", "call_id": "tc-1", "name": "lookup_order", "output": out})
        msg = f"Your order #123 is {out['status']}."
        await client.emit({"type": "text.delta", "text": msg})
        await client.emit({"type": "state.delta", "delta": {"last_order_id": "123"}})
        await client.emit({"type": "usage", "input_tokens": 120, "output_tokens": 32})
        return {"output": msg, "last_order_id": "123"}
    if text == "callback_roundtrip":
        st = await client.get_state()
        apr = await client.request_approval("refund_order", "Approve refund?")
        out = await client.call_tool("lookup_order", {"order_id": "456"})
        msg = f"tier={st['tier']} approved={apr['approved']} status={out['status']}"
        await client.emit({"type": "text.delta", "text": msg})
        return {"output": msg}
    if text == "suspend_for_approval":
        decision = interrupt({"reason": "approval", "message": "Approve refund?", "amount": 5000})
        msg = f"refund approved={bool((decision or {}).get('approved'))}"
        await client.emit({"type": "text.delta", "text": msg})
        return {"output": msg}
    if text == "slow_cancellable_run":
        await asyncio.sleep(5)
        return {"output": "finished"}
    if text == "trigger_retryable_error":
        raise LoopFailure("model_error", "upstream 503", retryable=True)
    return {"output": text}

builder = StateGraph(ConformanceState)
builder.add_node("prepare", prepare_node)
builder.add_node("dispatch", dispatch_node)
builder.add_edge(START, "prepare")
builder.add_edge("prepare", "dispatch")
builder.add_edge("dispatch", END)
graph = builder.compile(checkpointer=InMemorySaver())
'''

REAL_ADK_E2E_TARGET = '''"""Genuine google.adk App + BaseAgent target for real ADK Runner E2E tests."""
from google.adk.agents import BaseAgent
from google.adk.apps import App
from google.adk.events import Event
from google.adk.events.event_actions import EventActions
from google.adk.tools.tool_confirmation import ToolConfirmation
from google.genai import types
from harnest_loop_adk import get_harness_client

class RealADKE2EAgent(BaseAgent):
    tools: list = []

    async def _run_async_impl(self, ctx):
        parts = ctx.user_content.parts if ctx.user_content and ctx.user_content.parts else []
        text = parts[0].text or "" if parts else ""
        func_resp = parts[0].function_response if parts else None
        if func_resp is not None and func_resp.name == "adk_request_confirmation":
            confirmed = bool((func_resp.response or {}).get("confirmed"))
            yield Event(author=self.name, invocation_id=ctx.invocation_id, content=types.Content(role="model", parts=[types.Part.from_text(text=f"real_adk_resumed:{confirmed}")]))
            return
        if text == "ask_approval":
            yield Event(
                author=self.name,
                invocation_id=ctx.invocation_id,
                actions=EventActions(requested_tool_confirmations={"c-1": ToolConfirmation(hint="Confirm real ADK?", payload={"amount": 99})}),
            )
            return
        client = get_harness_client()
        st = await client.get_state()
        proxy = next(t for t in self.tools if t.name == "lookup_order")
        out = await proxy.run_async(args={"order_id": "ADK-9"}, tool_context=None)
        yield Event(
            author=self.name,
            invocation_id=ctx.invocation_id,
            actions=EventActions(state_delta={"tier": st.get("tier")}),
            content=types.Content(role="model", parts=[
                types.Part(text="adk thought", thought=True),
                types.Part.from_text(text=f"real_adk:{out['status']}"),
            ]),
            usage_metadata=types.GenerateContentResponseUsageMetadata(prompt_token_count=10, candidates_token_count=4),
        )

app = App(name="real_adk_e2e", root_agent=RealADKE2EAgent(name="real_adk_agent"))
'''


def _matches(got: Any, want: Any) -> bool:
    """Recursively compare actual LoopProtocol JSON against conformance expectations."""
    if isinstance(want, Mapping):
        return _matches_object(got, want)
    if isinstance(want, list):
        return isinstance(got, list) and len(got) == len(want) and all(
            _matches(item, expected) for item, expected in zip(got, want)
        )
    return got == want


def _matches_object(got: Any, want: Mapping[str, Any]) -> bool:
    """Check required keys in want against got, supporting $contains and $present matchers."""
    if "$contains" in want:
        return isinstance(got, str) and str(want["$contains"]) in got
    if "$present" in want:
        return got is not None
    return isinstance(got, Mapping) and all(
        key in got and _matches(got[key], value) for key, value in want.items()
    )


def _match_ordered_events(events: Sequence[Mapping[str, Any]], expected: Sequence[Mapping[str, Any]]) -> bool:
    """Verify every expected event appears in order among emitted LoopProtocol events."""
    idx = 0
    for want in expected:
        # Advance through emitted events until the next expected event pattern matches.
        while idx < len(events) and not _matches(events[idx], want):
            idx += 1
        if idx >= len(events):
            return False
        idx += 1
    return True


def _load_cases() -> list[dict[str, Any]]:
    """Load canonical LoopProtocol v1 conformance test cases from disk."""
    raw = json.loads(CASES_PATH.read_text(encoding="utf-8"))
    return list(raw["cases"])


class _SubprocessLoopDriver:
    """Async NDJSON driver managing one spawned LoopProtocol v1 bridge subprocess."""

    def __init__(self, module: str, entrypoint: Path, symbol: str, pythonpath: Path) -> None:
        """Store subprocess launch parameters without starting the process yet."""
        self._module = module
        self._entrypoint = entrypoint
        self._symbol = symbol
        self._pythonpath = pythonpath
        self._proc: asyncio.subprocess.Process | None = None

    async def __aenter__(self) -> _SubprocessLoopDriver:
        """Spawn the Python bridge subprocess with isolated PYTHONPATH."""
        env = dict(os.environ)
        existing_pp = env.get("PYTHONPATH", "")
        env["PYTHONPATH"] = f"{self._pythonpath}{os.pathsep}{existing_pp}" if existing_pp else str(self._pythonpath)
        self._proc = await asyncio.create_subprocess_exec(
            sys.executable, "-m", self._module, "--entrypoint", f"{self._entrypoint}:{self._symbol}",
            stdin=asyncio.subprocess.PIPE,
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.PIPE,
            env=env,
        )
        return self

    async def __aexit__(self, *_: object) -> None:
        """Close stdin and terminate the subprocess cleanly if still running."""
        if self._proc is None:
            return
        if self._proc.stdin and not self._proc.stdin.is_closing():
            self._proc.stdin.close()
        try:
            await asyncio.wait_for(self._proc.wait(), timeout=5.0)
        except TimeoutError:
            self._proc.kill()
            await self._proc.wait()

    async def send(self, frame: Mapping[str, Any]) -> None:
        """Write one NDJSON frame to the bridge subprocess stdin."""
        assert self._proc is not None and self._proc.stdin is not None
        self._proc.stdin.write((json.dumps(frame) + "\n").encode("utf-8"))
        await self._proc.stdin.drain()

    async def recv(self) -> dict[str, Any]:
        """Read and decode the next NDJSON envelope from the bridge subprocess stdout."""
        assert self._proc is not None and self._proc.stdout is not None
        line = await asyncio.wait_for(self._proc.stdout.readline(), timeout=10.0)
        # Include stderr diagnostics when stdout closes unexpectedly.
        if not line:
            assert self._proc.stderr is not None
            err = (await self._proc.stderr.read()).decode("utf-8", errors="replace")
            raise EOFError(f"bridge {self._module} closed stdout unexpectedly: {err}")
        return dict(json.loads(line.decode("utf-8")))

    async def wait_exit(self) -> int:
        """Wait for the subprocess to exit after shutdown and return its exit code."""
        assert self._proc is not None
        return await asyncio.wait_for(self._proc.wait(), timeout=5.0)

    async def run_until_terminal(
        self,
        req_id: str,
        host_steps: list[dict[str, Any]],
    ) -> tuple[list[dict[str, Any]], dict[str, Any]]:
        """Consume frames for req_id, answer reverse host callbacks, and return (events, terminal)."""
        events: list[dict[str, Any]] = []
        steps = list(host_steps)
        while True:
            frame = await self.recv()
            # Answer reverse callbacks inline using the case's scripted host steps.
            if "call" in frame:
                await self._answer_call(frame, steps)
                continue
            if frame.get("id") != req_id:
                continue
            if "event" in frame:
                events.append(dict(frame["event"]))
                continue
            return events, frame

    async def _answer_call(self, frame: Mapping[str, Any], steps: list[dict[str, Any]]) -> None:
        """Validate a reverse call frame against the next scripted step and send its reply."""
        assert steps, f"unexpected reverse callback: {frame}"
        step = steps.pop(0)
        assert _matches(frame["call"], step["call"]), f"callback mismatch: {frame['call']} != {step['call']}"
        await self.send({"v": 1, "id": frame["id"], "seq": frame["seq"], "reply": step["reply"]})


class LoopProtocolConformanceTests(unittest.TestCase):
    """Run sdk/loop-protocol/conformance/cases.json against ADK and LangGraph bridges."""

    def setUp(self) -> None:
        """Write temporary ADK and LangGraph conformance targets for subprocess tests."""
        self._tmpdir = tempfile.TemporaryDirectory()
        root = Path(self._tmpdir.name)
        self._adk_path = root / "adk_conf.py"
        self._lg_path = root / "lg_conf.py"
        self._real_adk_path = root / "real_adk.py"
        self._adk_path.write_text(ADK_CONFORMANCE_TARGET, encoding="utf-8")
        self._lg_path.write_text(LANGGRAPH_CONFORMANCE_TARGET, encoding="utf-8")
        self._real_adk_path.write_text(REAL_ADK_E2E_TARGET, encoding="utf-8")

    def tearDown(self) -> None:
        """Remove temporary test target files."""
        self._tmpdir.cleanup()

    def test_adk_bridge_passes_conformance_suite(self) -> None:
        """Verify all conformance cases pass against python -m harnest_loop_adk."""
        asyncio.run(self._run_conformance_suite("harnest_loop_adk", self._adk_path, "agent", ADK_SRC))

    def test_langgraph_bridge_passes_conformance_suite(self) -> None:
        """Verify all conformance cases pass against python -m harnest_loop_langgraph."""
        asyncio.run(self._run_conformance_suite("harnest_loop_langgraph", self._lg_path, "graph", LANGGRAPH_SRC))

    def test_real_google_adk_app_e2e(self) -> None:
        """Verify genuine google.adk App+BaseAgent+Runner end-to-end over stdio."""
        asyncio.run(self._verify_real_adk_app())

    @unittest.skipUnless(shutil.which("go"), "Go toolchain is required for cross-language integration")
    def test_go_client_python_bridges_e2e(self) -> None:
        """Run Go loopclient E2E tests against both Python bridges over stdio and HTTP+SSE."""
        env = dict(os.environ)
        env["GOCACHE"] = str(ROOT / ".cache" / "go-build")
        completed = subprocess.run(
            ["go", "test", "-race", "./internal/goruntime/loopclient/...", "-run", "TestPython"],
            cwd=ROOT,
            env=env,
            capture_output=True,
            text=True,
        )
        self.assertEqual(completed.returncode, 0, completed.stdout + "\n" + completed.stderr)

    async def _run_conformance_suite(
        self, module: str, entrypoint: Path, symbol: str, pythonpath: Path
    ) -> None:
        """Execute every conformance case sequentially over one persistent stdio bridge session."""
        cases = _load_cases()
        async with _SubprocessLoopDriver(module, entrypoint, symbol, pythonpath) as driver:
            for case in cases:
                await self._execute_case(driver, case, module)
            exit_code = await driver.wait_exit()
            self.assertEqual(exit_code, 0, f"{module} did not exit cleanly after shutdown")

    async def _execute_case(
        self, driver: _SubprocessLoopDriver, case: dict[str, Any], label: str
    ) -> None:
        """Run one conformance case by kind (control, run, suspend_resume, cancel)."""
        kind = case["kind"]
        if kind == "control":
            await driver.send(case["request"])
            resp = await driver.recv()
            self.assertTrue(_matches(resp, case["expect"]), f"{label} {case['name']}: {resp}")
            return
        if kind == "run":
            await self._execute_run_case(driver, case, label)
            return
        if kind == "suspend_resume":
            await self._execute_suspend_resume_case(driver, case, label)
            return
        if kind == "cancel":
            await self._execute_cancel_case(driver, case, label)
            return
        self.fail(f"unsupported conformance case kind {kind!r}")

    async def _execute_run_case(
        self, driver: _SubprocessLoopDriver, case: dict[str, Any], label: str
    ) -> None:
        """Execute a standard streaming run case with optional reverse callbacks."""
        req = case["request"]
        await driver.send(req)
        events, terminal = await driver.run_until_terminal(req["id"], list(case.get("host") or ()))
        if "expect_events" in case:
            self.assertTrue(
                _match_ordered_events(events, case["expect_events"]),
                f"{label} {case['name']} events mismatch: {events}",
            )
        self.assertTrue(_matches(terminal, case["expect"]), f"{label} {case['name']}: {terminal}")

    async def _execute_suspend_resume_case(
        self, driver: _SubprocessLoopDriver, case: dict[str, Any], label: str
    ) -> None:
        """Execute a suspend turn and feed its continuation_id/state into the follow-up resume."""
        req = case["request"]
        await driver.send(req)
        _, susp_frame = await driver.run_until_terminal(req["id"], [])
        self.assertTrue(_matches(susp_frame, case["expect"]), f"{label} suspend: {susp_frame}")
        susp = susp_frame["suspend"]

        resume_spec = case["resume"]
        resume_req = json.loads(json.dumps(resume_spec["request"]))
        resume_req["resume"]["continuation_id"] = susp["continuation_id"]
        resume_req["resume"]["state"] = susp["state"]
        await driver.send(resume_req)
        events, done_frame = await driver.run_until_terminal(resume_req["id"], [])
        self.assertTrue(
            _match_ordered_events(events, resume_spec["expect_events"]),
            f"{label} resume events: {events}",
        )
        self.assertTrue(_matches(done_frame, resume_spec["expect"]), f"{label} resume: {done_frame}")

    async def _execute_cancel_case(
        self, driver: _SubprocessLoopDriver, case: dict[str, Any], label: str
    ) -> None:
        """Start a slow run, issue concurrent cancel, and verify acknowledgement plus cancelled failure."""
        req = case["request"]
        cancel_req = case["concurrent_request"]
        await driver.send(req)
        await asyncio.sleep(0.05)
        await driver.send(cancel_req)
        ack_frame: dict[str, Any] | None = None
        term_frame: dict[str, Any] | None = None
        # Drain intermediate streaming events until both cancel ack and terminal frame arrive.
        while ack_frame is None or term_frame is None:
            frame = await driver.recv()
            if frame.get("id") == cancel_req["id"]:
                ack_frame = frame
            elif frame.get("id") == req["id"] and "event" not in frame:
                term_frame = frame
        self.assertTrue(_matches(ack_frame, case["expect_concurrent"]), f"{label} cancel ack: {ack_frame}")
        self.assertTrue(_matches(term_frame, case["expect"]), f"{label} cancel terminal: {term_frame}")

    async def _verify_real_adk_app(self) -> None:
        """Exercise real google.adk App + BaseAgent + Runner events, tools, and ToolConfirmation."""
        async with _SubprocessLoopDriver("harnest_loop_adk", self._real_adk_path, "app", ADK_SRC) as driver:
            await driver.send({"v": 1, "id": "i-1", "op": "initialize", "harness": {"version": "0.6.0", "capabilities": []}})
            init_resp = await driver.recv()
            self.assertEqual(init_resp["initialized"]["framework"], "adk")

            await driver.send({
                "v": 1, "id": "r-1", "op": "run",
                "run": {
                    "run_id": "adk-run-1", "session_id": "adk-sess-1",
                    "input": {"type": "text", "text": "check order"},
                    "tools": [{"name": "lookup_order", "description": "Lookup order"}],
                    "ctx": {"invocation_id": "adk-run-1"},
                },
            })
            events, done_frame = await driver.run_until_terminal("r-1", [
                {"call": {"op": "state.get"}, "reply": {"ok": True, "output": {"tier": "gold"}}},
                {"call": {"op": "tool.call", "name": "lookup_order", "input": {"order_id": "ADK-9"}}, "reply": {"ok": True, "output": {"status": "shipped"}}},
            ])
            self.assertIn("real_adk:shipped", done_frame["done"]["text"])
            self.assertTrue(any(ev.get("type") == "reasoning.delta" for ev in events))
            self.assertTrue(any(ev.get("type") == "usage" for ev in events))

            await driver.send({
                "v": 1, "id": "r-2", "op": "run",
                "run": {"run_id": "adk-run-2", "session_id": "adk-sess-2", "input": {"type": "text", "text": "ask_approval"}, "ctx": {"invocation_id": "adk-run-2"}},
            })
            _, susp_frame = await driver.run_until_terminal("r-2", [])
            susp = susp_frame["suspend"]
            self.assertEqual(susp["reason"], "approval")

            await driver.send({
                "v": 1, "id": "r-3", "op": "resume",
                "resume": {
                    "run_id": "adk-run-2", "session_id": "adk-sess-2",
                    "continuation_id": susp["continuation_id"], "reason": "approval",
                    "state": susp["state"], "payload": {"approved": True},
                },
            })
            _, resumed_frame = await driver.run_until_terminal("r-3", [])
            self.assertEqual(resumed_frame["done"]["text"], "real_adk_resumed:True")
            await driver.send({"v": 1, "id": "stop", "op": "shutdown"})
            await driver.recv()
            self.assertEqual(await driver.wait_exit(), 0)


class LoopBridgeRegressionTests(unittest.TestCase):
    """Focused regression tests for protocol guards, stdout isolation, ADK/LangGraph edge cases."""

    def test_stdout_print_during_import_does_not_corrupt_ndjson(self) -> None:
        """Verify import-time prints go to stderr while protocol NDJSON stays valid on stdout."""
        with tempfile.TemporaryDirectory() as tmp:
            ep = Path(tmp) / "noisy_adk.py"
            ep.write_text(
                'import sys\nprint("IMPORT_NOISE")\n'
                'class A:\n    name="noisy"\n    async def run_async(self, **kw):\n'
                '        yield {"type":"text.delta","text":"clean"}\nagent = A()\n',
                encoding="utf-8",
            )
            asyncio.run(self._check_noisy_init(ep))

    async def _check_noisy_init(self, ep: Path) -> None:
        """Send initialize to a noisy target and assert the first stdout frame is valid JSON."""
        async with _SubprocessLoopDriver("harnest_loop_adk", ep, "agent", ADK_SRC) as driver:
            await driver.send({"v": 1, "id": "i1", "op": "initialize", "harness": {"version": "0.6.0", "capabilities": []}})
            resp = await driver.recv()
            self.assertEqual(resp["initialized"]["name"], "noisy")
            await driver.send({"v": 1, "id": "s1", "op": "shutdown"})
            await driver.recv()
            self.assertEqual(await driver.wait_exit(), 0)

    def test_protocol_rejects_non_dict_and_bool_seq(self) -> None:
        """Verify non-dict JSON lines fail cleanly and bool seq replies are ignored."""
        sys.path.insert(0, str(ADK_SRC))
        try:
            from io import StringIO
            from harnest_loop_adk.protocol import StdioProtocolServer

            out = StringIO()
            server = StdioProtocolServer(object(), stdin=StringIO(""), stdout=out)
            asyncio.run(server._dispatch_line("[1, 2, 3]"))
            frame = json.loads(out.getvalue().strip())
            self.assertEqual(frame["failed"]["code"], "invalid_json")
            server._resolve_reply({"id": "r1", "seq": True, "reply": {"ok": True}})
            server._resolve_reply({"id": "r1", "seq": "bad", "reply": {"ok": True}})
        finally:
            sys.path.remove(str(ADK_SRC))

    def test_adk_partial_dedup_and_long_running_tool_with_actions(self) -> None:
        """Verify partial streaming deduplicates final text and long_running_tool_ids fires with actions."""
        sys.path.insert(0, str(ADK_SRC))
        try:
            from types import SimpleNamespace
            from harnest_loop_adk.bridge import _check_adk_suspension, _emit_adk_content
            from harnest_loop_adk.protocol import HarnessClient, SuspendLoop

            emitted: list[dict[str, Any]] = []

            async def _emit(ev: dict[str, Any]) -> None:
                emitted.append(ev)

            async def _call(_op: str, _fields: dict[str, Any]) -> Any:
                return None

            client = HarnessClient("r1", _emit, _call)
            parts: list[str] = []
            state: dict[str, Any] = {"saw_partial": False}
            ev_partial = SimpleNamespace(partial=True, content=SimpleNamespace(parts=[SimpleNamespace(text="hi", thought=False, function_call=None, function_response=None)]))
            ev_final = SimpleNamespace(partial=False, content=SimpleNamespace(parts=[SimpleNamespace(text="hi", thought=False, function_call=None, function_response=None)]))
            asyncio.run(_emit_adk_content(ev_partial, client, parts, state))
            asyncio.run(_emit_adk_content(ev_final, client, parts, state))
            self.assertEqual("".join(parts), "hi")
            with self.assertRaises(SuspendLoop):
                _check_adk_suspension(SimpleNamespace(actions=SimpleNamespace(state_delta=None, requested_tool_confirmations=None), long_running_tool_ids=["lr-1"], invocation_id="inv-1"), {"run_id": "r1"})
        finally:
            sys.path.remove(str(ADK_SRC))

    def test_langgraph_sibling_updates_and_ai_message_filter(self) -> None:
        """Verify sibling node updates run before __interrupt__, output fallback emits text, and non-AI chunks are ignored."""
        sys.path.insert(0, str(LANGGRAPH_SRC))
        try:
            from types import SimpleNamespace
            from harnest_loop_langgraph.bridge import _handle_message_chunk, _handle_updates
            from harnest_loop_langgraph.protocol import HarnessClient, SuspendLoop

            emitted: list[dict[str, Any]] = []

            async def _emit(ev: dict[str, Any]) -> None:
                emitted.append(ev)

            async def _call(_op: str, _fields: dict[str, Any]) -> Any:
                return None

            client = HarnessClient("r1", _emit, _call)
            ctx: dict[str, Any] = {"text_parts": [], "step": 0, "result": None, "metadata": {}, "saw_message_text": False, "explicit_text": False}
            # Human message chunk must be ignored.
            asyncio.run(_handle_message_chunk(SimpleNamespace(type="human", content="user prompt"), client, ctx))
            self.assertEqual(emitted, [])
            # Sibling node update must emit before __interrupt__ raises SuspendLoop.
            with self.assertRaises(SuspendLoop):
                asyncio.run(_handle_updates({"worker": {"output": "before pause"}, "__interrupt__": [SimpleNamespace(id="i1", value={"reason": "approval", "message": "ok?"})]}, client, ctx, "t1"))
            self.assertTrue(any(ev.get("type") == "text.delta" and ev.get("text") == "before pause" for ev in emitted))
        finally:
            sys.path.remove(str(LANGGRAPH_SRC))


if __name__ == "__main__":
    unittest.main()

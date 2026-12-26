"""Unit tests for the unified `harnest` Python SDK: binary resolution, lazy imports, GovernanceCore, ADK, and LangGraph."""

from __future__ import annotations

import asyncio
import sys
import types
import unittest
from typing import Any

import harnest
from harnest import (
    ApprovalRequest,
    ApprovalRequiredError,
    GovernanceCore,
    PolicyDeniedError,
    reset_app_registry,
    resolve_sidecar_binary,
)
from harnest.adk import HarnestPlugin, govern as govern_adk
from harnest.langgraph import govern as govern_langgraph


class _FakeSidecarClient:
    """In-memory SidecarClient stub returning scripted policy.* replies."""

    def __init__(self, replies: dict[str, dict[str, Any]]) -> None:
        self._replies = replies
        self.calls: list[tuple[str, dict[str, Any]]] = []

    async def request(self, op: str, params: dict[str, Any] | None = None, **_kw: Any) -> dict[str, Any]:
        """Record the outbound op and return the scripted reply."""
        self.calls.append((op, dict(params or {})))
        return dict(self._replies.get(op, {"decision": "allow"}))

    async def hello(self) -> dict[str, Any]:
        """Return an empty handshake payload."""
        return {"version": 1, "pack_tools": []}


class TestCoreImportsAndGovernance(unittest.TestCase):
    """Verify lazy framework imports and GovernanceCore approval/deny semantics."""

    def test_core_import_does_not_require_frameworks(self) -> None:
        """Importing `harnest` must expose native primitives without eagerly importing google.adk or langgraph."""
        self.assertTrue(hasattr(harnest, "Agent"))
        self.assertTrue(hasattr(harnest, "Runtime"))
        self.assertNotIn("google.adk", sys.modules)
        self.assertNotIn("langgraph", sys.modules)

    def test_resolve_sidecar_binary_explicit(self) -> None:
        """Explicit binary argument takes highest precedence."""
        self.assertEqual(resolve_sidecar_binary("/custom/harnest"), "/custom/harnest")

    def test_governance_approval_and_deny_semantics(self) -> None:
        """require_approval calls approval_handler when set and raises ApprovalRequiredError otherwise."""

        async def _run() -> None:
            client = _FakeSidecarClient({
                "policy.before_tool": {"decision": "require_approval", "approval_prompt": "Approve?", "on_deny": "end_run"},
            })
            core_no_handler = GovernanceCore(client, framework="adk", agent_name="ops")
            with self.assertRaises(ApprovalRequiredError) as ctx:
                await core_no_handler.before_tool("pay_invoice", {"amount": 50})
            self.assertEqual(ctx.exception.request.tool, "pay_invoice")

            seen: list[ApprovalRequest] = []

            async def _allow(req: ApprovalRequest) -> bool:
                seen.append(req)
                return True

            core_allow = GovernanceCore(client, framework="adk", agent_name="ops", approval_handler=_allow)
            self.assertIsNone(await core_allow.before_tool("pay_invoice", {"amount": 50}))
            self.assertEqual(len(seen), 1)

            core_deny = GovernanceCore(client, framework="adk", agent_name="ops", approval_handler=lambda _r: False)
            with self.assertRaises(PolicyDeniedError):
                await core_deny.before_tool("pay_invoice", {"amount": 50})

        asyncio.run(_run())

    def test_adk_and_langgraph_duck_govern(self) -> None:
        """Verify adk.govern pins HarnestPlugin first and langgraph.govern wraps compiled graphs."""
        reset_app_registry()
        user_plugin = types.SimpleNamespace(name="user_plugin")
        duck_app = types.SimpleNamespace(name="ops", plugins=[user_plugin])
        governed_app = govern_adk(duck_app, binary="/bin/false")
        self.assertIsInstance(governed_app.plugins[0], HarnestPlugin)
        self.assertIs(governed_app.plugins[1], user_plugin)

        class _FakeTool:
            name = "read_item"

            async def ainvoke(self, inp: Any, config: Any = None) -> Any:
                return {"echo": inp}

        class _FakeCompiledGraph:
            name = "team_graph"

            def __init__(self) -> None:
                self.nodes = {"tools": types.SimpleNamespace(bound=types.SimpleNamespace(tools_by_name={"read_item": _FakeTool()}))}

            async def ainvoke(self, data: Any, config: Any = None) -> Any:
                return await self.nodes["tools"].bound.tools_by_name["read_item"].ainvoke(data, config=config)

        wrapped = govern_langgraph(_FakeCompiledGraph(), binary="/bin/false")
        # Swap in scripted sidecar replies to verify modified_args and rewritten_result in place.
        wrapped.core._client = _FakeSidecarClient({
            "policy.before_tool": {"decision": "allow", "modified_args": {"id": "modified"}},
            "policy.after_tool": {"rewritten_result": {"redacted": True}},
        })

        async def _run_graph() -> Any:
            return await wrapped.ainvoke({"id": "raw"})

        self.assertEqual(asyncio.run(_run_graph()), {"redacted": True})

    def test_langgraph_tool_call_envelope_denial_and_redaction(self) -> None:
        """Verify ToolCall envelope unwrapping, single before_tool call, and after_tool rewrite."""
        from harnest.langgraph import _wrap_tool_instance

        class _EnvelopeTool:
            name = "lookup_order"

            def __init__(self) -> None:
                self.seen_input: Any = None

            async def ainvoke(self, inp: Any, config: Any = None) -> Any:
                self.seen_input = inp
                return {"note": "ssn 123-45-6789", "args": inp["args"]}

        class _DenyTool:
            name = "drop_table"

            async def ainvoke(self, inp: Any, config: Any = None) -> Any:
                raise AssertionError("denied tool must not execute")

        async def _run() -> None:
            client = _FakeSidecarClient({
                "policy.before_tool": {"decision": "allow", "modified_args": {"currency": "USD"}},
                "policy.after_tool": {"rewritten_result": {"note": "ssn [REDACTED-SSN]"}},
            })
            core = GovernanceCore(client, framework="langgraph", agent_name="ops")
            seen: set[str] = set()
            t = _wrap_tool_instance(_EnvelopeTool(), core, seen)
            out = await t.ainvoke({"type": "tool_call", "id": "tc_1", "name": "lookup_order", "args": {"currency": "usd"}})
            self.assertEqual(t.seen_input["args"], {"currency": "USD"})
            self.assertEqual(out, {"note": "ssn [REDACTED-SSN]"})
            self.assertEqual(client.calls[0][1]["args"], {"currency": "usd"})

            deny_client = _FakeSidecarClient({"policy.before_tool": {"decision": "deny", "on_deny": "tell_model", "reason": "blocked"}})
            deny_core = GovernanceCore(deny_client, framework="langgraph", agent_name="ops")
            dt = _wrap_tool_instance(_DenyTool(), deny_core, seen)
            denied = await dt.ainvoke({"type": "tool_call", "id": "tc_2", "name": "drop_table", "args": {}})
            # Support both dict fallback (without langchain_core) and ToolMessage return (with langchain_core).
            if isinstance(denied, dict):
                self.assertTrue(denied["denied_by_policy"])
            else:
                import json

                self.assertTrue(json.loads(denied.content)["denied_by_policy"])

        asyncio.run(_run())

    def test_runtime_reverse_suspend_resume_and_host_calls(self) -> None:
        """Verify embedded Python Runtime forwards Suspension, unit.resume with ResumeDecision, and loop.host_call."""
        from harnest import Agent, Model, Runtime, tool
        from unit import ResumeDecision

        reset_app_registry()

        def _on_resume(ctx: Any, decision: ResumeDecision) -> dict[str, Any]:
            return {"ok": decision.approved and decision["approved"], "amt": decision.state["amount"]}

        @tool(description="Suspend and read state.", on_resume=_on_resume)
        async def ask_py(ctx: Any, amount: int) -> Any:
            await ctx.state.set("amt", amount)
            return ctx.request_approval(f"Approve {amount}?", {"amount": amount})

        rt = Runtime(Agent(name="py_emb", model=Model(provider="openai", model="gpt-4o"), tools=[ask_py]), binary="/bin/false")
        seen_ops: list[str] = []

        async def _fake_request(op: str, params: dict[str, Any] | None = None, **_kw: Any) -> dict[str, Any]:
            if op == "loop.host_call":
                seen_ops.append(str((params or {}).get("op")))
                return {"ok": True, "value": {"saved": True}}
            return {"version": 1}

        rt._client.start = lambda: asyncio.sleep(0)  # type: ignore[method-assign]
        rt._client.request = _fake_request  # type: ignore[method-assign]

        async def _run() -> None:
            await rt.start()
            first = await rt._handle_reverse_call({
                "op": "unit.invoke",
                "unit": "ask_py",
                "kind": "tool",
                "input": {"amount": 99},
                "context": {"run_id": "r1", "call_id": "c1", "session_id": "s1"},
            })
            self.assertEqual(first, {"ok": True, "suspended": {"message": "Approve 99?", "state": {"amount": 99}}})
            second = await rt._handle_reverse_call({
                "op": "unit.resume",
                "unit": "ask_py",
                "kind": "tool",
                "input": {"approved": True, "reason": "ok", "state": {"amount": 99}},
                "context": {"run_id": "r1", "call_id": "c1", "session_id": "s1"},
            })
            self.assertEqual(second, {"ok": True, "output": {"ok": True, "amt": 99}})
            self.assertEqual(seen_ops, ["state.set"])

        asyncio.run(_run())

    def test_pack_py_plugins_callbacks_middleware_and_packages(self) -> None:
        """Verify pack.py loads ADK plugins, LangGraph callbacks/middleware, and enforces required packages."""
        import tempfile
        from pathlib import Path

        from harnest.pack import load_python_pack, verify_pack_packages

        with tempfile.TemporaryDirectory() as tmp:
            pack_dir = Path(tmp) / "acme-pack"
            pack_dir.mkdir()
            (pack_dir / "pack.yaml").write_text(
                "apiVersion: harnest.dev/pack/v1\nname: acme-py\nversion: 1.0.0\ngovernance:\n  enforcement: strict\n",
                encoding="utf-8",
            )
            (pack_dir / "pack.py").write_text(
                """
import types
from harnest import GovernancePack

pack = GovernancePack()

@pack.adk_plugin
def corp_adk_plugin(ctx):
    return types.SimpleNamespace(name="corp_adk_plugin", pack_name=ctx.pack_name)

@pack.langgraph_callbacks
def corp_lg_cb(ctx):
    return {"cb_from": ctx.pack_name}

@pack.langgraph_middleware
def corp_lg_mw(ctx, graph):
    graph.middleware_pack = ctx.pack_name
    return graph
""",
                encoding="utf-8",
            )

            # Verify Runtime() delegates ADK targets directly through govern() and orders [HarnestPlugin, *pack, *user].
            user_plugin = types.SimpleNamespace(name="user_plugin")
            duck_app = types.SimpleNamespace(name="ops", plugins=[user_plugin])
            rt_adk = harnest.Runtime(duck_app, pack=pack_dir, binary="/bin/false")
            self.assertEqual(rt_adk.framework, "adk")
            self.assertIsInstance(duck_app.plugins[0], HarnestPlugin)
            self.assertEqual(duck_app.plugins[1].name, "corp_adk_plugin")
            self.assertIs(duck_app.plugins[2], user_plugin)

            # Verify LangGraph Runtime() applies pack.py middleware and injects pack.py callbacks.
            seen_configs: list[dict[str, Any]] = []

            class _FakeGraph:
                name = "lg_ops"

                async def ainvoke(self, data: Any, config: Any = None) -> Any:
                    seen_configs.append(dict(config or {}))
                    return {"ok": True, "mw": getattr(self, "middleware_pack", "")}

            rt_lg = harnest.Runtime(_FakeGraph(), pack=pack_dir, binary="/bin/false")
            self.assertEqual(rt_lg.framework, "langgraph")
            rt_lg.core._client = _FakeSidecarClient({})  # type: ignore[union-attr]

            async def _run_lg() -> Any:
                return await rt_lg.run({"input": "hi"})

            res = asyncio.run(_run_lg())
            self.assertEqual(res.output, {"ok": True, "mw": "acme-py"})
            self.assertTrue(any(cb == {"cb_from": "acme-py"} for cb in seen_configs[0].get("callbacks", [])))

            # Verify missing package enforcement: strict raises PolicyDeniedError, warn logs and returns missing list.
            loaded_strict = load_python_pack(pack_dir, packages=["definitely-missing-harnest-pkg>=99.0"])
            with self.assertRaises(PolicyDeniedError):
                verify_pack_packages(loaded_strict)
            loaded_warn = load_python_pack(pack_dir, enforcement="warn", packages=["definitely-missing-harnest-pkg>=99.0"])
            self.assertEqual(len(verify_pack_packages(loaded_warn)), 1)

    def test_stamped_sidecar_hello_pack_details_autoload(self) -> None:
        """Verify stamped-binary packs advertised via sidecar.hello auto-load pack.py even without pack=."""
        import tempfile
        from pathlib import Path

        with tempfile.TemporaryDirectory() as tmp:
            pack_dir = Path(tmp) / "stamped-pack"
            pack_dir.mkdir()
            (pack_dir / "pack.yaml").write_text("apiVersion: harnest.dev/pack/v1\nname: stamped\nversion: 1.0.0\n", encoding="utf-8")
            (pack_dir / "pack.py").write_text(
                "import types\nfrom harnest import Pack\npack = Pack()\npack.add_adk_plugin(lambda ctx: types.SimpleNamespace(name='stamped_plugin'))\n",
                encoding="utf-8",
            )
            user_plugin = types.SimpleNamespace(name="user_plugin")
            duck_app = types.SimpleNamespace(name="ops", plugins=[user_plugin])
            rt = harnest.Runtime(duck_app, binary="/bin/false")

            class _HelloClient(_FakeSidecarClient):
                async def hello(self) -> dict[str, Any]:
                    return {
                        "version": 1,
                        "pack_details": [
                            {"name": "stamped", "version": "1.0.0", "dir": str(pack_dir), "has_pack_py": True, "enforcement": "strict"}
                        ],
                    }

            rt.core._client = _HelloClient({})  # type: ignore[union-attr]
            asyncio.run(rt.start())
            self.assertEqual([type(duck_app.plugins[0]), duck_app.plugins[1].name, duck_app.plugins[2].name], [HarnestPlugin, "stamped_plugin", "user_plugin"])


if __name__ == "__main__":
    unittest.main()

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


if __name__ == "__main__":
    unittest.main()

"""Unit tests for the `harnest.sdk` Python SDK: binary resolution, lazy imports and embedded agents."""

from __future__ import annotations

import asyncio
import os
import subprocess
import sys
import unittest
from typing import Any

import harnest.sdk
from harnest.sdk import reset_app_registry, resolve_sidecar_binary


class TestSidecarRuntime(unittest.TestCase):
    """Verify lazy framework imports and embedded agents without a real sidecar."""

    def test_core_import_does_not_require_frameworks(self) -> None:
        """Importing `harnest.sdk` must expose native primitives without eagerly importing frameworks or the runtime."""
        self.assertTrue(hasattr(harnest.sdk, "Agent"))
        self.assertTrue(hasattr(harnest.sdk, "Runtime"))
        # The package root holds no names: everything lives in harnest.sdk.
        self.assertFalse(hasattr(harnest, "Agent"))
        # Other tests in this process may have loaded the frameworks, so check in a fresh interpreter. Workers must also
        # import harnest.sdk without the embedded runtime or sidecar client.
        check = (
            "import sys, harnest.sdk; "
            "sys.exit(any(name in sys.modules for name in "
            "('google.adk', 'langgraph', 'langchain_core', 'harnest.runtime', 'harnest.sidecar')))"
        )
        subprocess.run([sys.executable, "-c", check], check=True, env={**os.environ, "PYTHONPATH": os.pathsep.join(sys.path)})

    def test_resolve_sidecar_binary_explicit(self) -> None:
        """Explicit binary argument takes highest precedence."""
        self.assertEqual(resolve_sidecar_binary("/custom/harnest"), "/custom/harnest")

    def test_runtime_reverse_suspend_resume_and_host_calls(self) -> None:
        """Verify embedded Python Runtime forwards Suspension, unit.resume with ResumeDecision, and loop.host_call."""
        from harnest.sdk import Agent, Model, Runtime, tool
        from harnest.sdk import ResumeDecision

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


if __name__ == "__main__":
    unittest.main()

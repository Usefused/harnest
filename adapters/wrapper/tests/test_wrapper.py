"""Consolidated unit and LoopProtocol v1.1 conformance tests for harnest-wrapper."""

from __future__ import annotations

import json
import unittest
from pathlib import Path
from types import SimpleNamespace
from typing import Any

from harnest_wrapper import (
    ADKGovernanceWrapper,
    GOVERNANCE_HOOKS,
    GovernanceCore,
    HarnestGovernancePlugin,
    LangGraphGovernanceWrapper,
    PolicyDeniedError,
    SuspendLoop,
)
from harnest_wrapper.__main__ import build_wrapper


class _FakeClient:
    """In-memory HarnessClient stub returning scripted policy.* responses."""

    def __init__(self, responses: dict[str, dict[str, Any]]) -> None:
        self.responses = responses
        self.calls: list[tuple[str, dict[str, Any]]] = []

    async def policy_before_tool(self, **kwargs: Any) -> dict[str, Any]:
        self.calls.append(("policy.before_tool", kwargs))
        return self.responses.get("policy.before_tool", {"decision": "allow"})

    async def policy_after_tool(self, **kwargs: Any) -> dict[str, Any]:
        self.calls.append(("policy.after_tool", kwargs))
        return self.responses.get("policy.after_tool", {})

    async def policy_before_model(self, **kwargs: Any) -> dict[str, Any]:
        self.calls.append(("policy.before_model", kwargs))
        return self.responses.get("policy.before_model", {"decision": "allow"})

    async def policy_after_model(self, **kwargs: Any) -> dict[str, Any]:
        self.calls.append(("policy.after_model", kwargs))
        return self.responses.get("policy.after_model", {"decision": "allow"})


class UnifiedWrapperTests(unittest.IsolatedAsyncioTestCase):
    async def test_build_wrapper_and_describe_hooks(self) -> None:
        adk = build_wrapper("adk", lambda *_: "ok", name="demo-adk")
        lg = build_wrapper("langgraph", lambda *_: "ok", name="demo-lg")
        self.assertIsInstance(adk, ADKGovernanceWrapper)
        self.assertIsInstance(lg, LangGraphGovernanceWrapper)
        for wrapper, expected in ((adk, "adk"), (lg, "langgraph")):
            info = wrapper.describe()
            self.assertEqual(info["framework"], expected)
            self.assertEqual(info["capabilities"]["governance_hooks"], GOVERNANCE_HOOKS)
        with self.assertRaises(ValueError):
            build_wrapper("unknown", lambda *_: "ok")

    async def test_adk_plugin_delegates_deny_and_model_checks(self) -> None:
        tool = SimpleNamespace(name="delete_file")
        tell = HarnestGovernancePlugin(
            GovernanceCore(
                client=_FakeClient({"policy.before_tool": {"decision": "deny", "reason": "blocked", "on_deny": "tell_model"}}),  # type: ignore[arg-type]
                framework="adk",
                agent_name="demo",
            )
        )
        self.assertEqual(
            await tell.before_tool_callback(tool=tool, tool_args={"path": "/tmp/a"}),
            {"error": "blocked", "denied_by_policy": True},
        )
        end = HarnestGovernancePlugin(
            GovernanceCore(
                client=_FakeClient({  # type: ignore[arg-type]
                    "policy.before_tool": {"decision": "deny", "reason": "blocked", "on_deny": "end_run"},
                    "policy.before_model": {"decision": "deny", "reason": "forbidden model"},
                    "policy.after_model": {"decision": "deny", "reason": "budget exceeded"},
                }),
                framework="adk",
                agent_name="demo",
            )
        )
        with self.assertRaises(PolicyDeniedError):
            await end.before_tool_callback(tool=tool, tool_args={"path": "/tmp/a"})
        with self.assertRaises(PolicyDeniedError):
            await end.before_model_callback(llm_request=SimpleNamespace(model="claude-opus", provider="anthropic"))
        with self.assertRaises(PolicyDeniedError):
            await end.after_model_callback(
                llm_response=SimpleNamespace(usage_metadata=SimpleNamespace(prompt_token_count=900, candidates_token_count=200))
            )

    async def test_shared_suspend_resume_and_redaction_across_both_frameworks(self) -> None:
        for cls in (ADKGovernanceWrapper, LangGraphGovernanceWrapper):
            executed = 0

            async def target(payload: dict[str, Any], hook: Any, emit: Any) -> dict[str, Any]:
                nonlocal executed
                if hasattr(hook, "before_tool_callback"):
                    tool = SimpleNamespace(name="pay_vendor")
                    args = {"amount": 42}
                    short = await hook.before_tool_callback(tool=tool, tool_args=args)
                    if short is not None:
                        return {"text": str(short)}
                    executed += 1
                    out = await hook.after_tool_callback(tool=tool, tool_args=args, tool_response="secret")
                    return {"text": str(out)}

                async def pay(_args: dict[str, Any]) -> str:
                    nonlocal executed
                    executed += 1
                    return "secret"

                return {"text": str(await hook.wrap_tool_call("pay_vendor", {"amount": 42}, pay))}

            wrapper = cls(target, name="billing")
            client = _FakeClient({
                "policy.before_tool": {"decision": "require_approval", "approval_prompt": "Approve?", "on_deny": "end_run"},
                "policy.after_tool": {"rewritten_result": "[REDACTED]"},
            })

            async def emit(_ev: dict[str, Any]) -> None:
                return None

            with self.assertRaises(SuspendLoop) as ctx:
                await wrapper.run_turn({"input": "pay"}, client, emit)  # type: ignore[arg-type]
            self.assertEqual(executed, 0)
            done = await wrapper.resume_turn(
                {"continuation_id": ctx.exception.continuation_id, "payload": {"approved": True}},
                client,  # type: ignore[arg-type]
                emit,
            )
            self.assertEqual(done["text"], "[REDACTED]")
            self.assertEqual(executed, 1)

            with self.assertRaises(SuspendLoop) as ctx2:
                await wrapper.run_turn({"input": "pay"}, client, emit)  # type: ignore[arg-type]
            with self.assertRaises(PolicyDeniedError):
                await wrapper.resume_turn(
                    {"continuation_id": ctx2.exception.continuation_id, "payload": {"approved": False, "reason": "no"}},
                    client,  # type: ignore[arg-type]
                    emit,
                )

    def test_conformance_file_matches_hooks(self) -> None:
        cases_path = Path(__file__).resolve().parents[3] / "sdk" / "loop-protocol" / "conformance" / "cases.json"
        data = json.loads(cases_path.read_text())
        self.assertEqual(data["transport"], "stdio")
        self.assertEqual(data["cases"][0]["expect"]["includes"], GOVERNANCE_HOOKS)


if __name__ == "__main__":
    unittest.main()

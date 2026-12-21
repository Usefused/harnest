"""Shared LoopProtocol v1.1 governance state machine and base wrapper for framework shims."""

from __future__ import annotations

import importlib
import inspect
import uuid
from typing import Any, Awaitable, Callable

from .protocol import GOVERNANCE_HOOKS, HarnessClient, PolicyDeniedError, SuspendLoop

EmitFn = Callable[[dict[str, Any]], Awaitable[None]]


def load_entrypoint(spec: str) -> Any:
    """Import an existing framework target object from 'module:symbol' syntax."""
    if ":" not in spec:
        raise ValueError(f"entrypoint {spec!r} must use 'module:symbol' format")
    module_name, symbol = spec.split(":", 1)
    return getattr(importlib.import_module(module_name.strip()), symbol.strip())


def approval_cache_key(tool_name: str, args: dict[str, Any]) -> str:
    """Build a deterministic key identifying a tool invocation across suspend and resume."""
    pairs = ",".join(f"{k}={args[k]!r}" for k in sorted(args))
    return f"{tool_name}({pairs})"


class GovernanceCore:
    """Framework-agnostic tool/model policy checker with single-use approval resume caches."""

    def __init__(
        self,
        *,
        client: HarnessClient,
        framework: str,
        agent_name: str,
        approved_calls: set[str] | None = None,
        denied_calls: set[str] | None = None,
    ) -> None:
        self._client = client
        self._framework = framework
        self._agent_name = agent_name
        self._approved_calls = approved_calls if approved_calls is not None else set()
        self._denied_calls = denied_calls if denied_calls is not None else set()

    @property
    def client(self) -> HarnessClient:
        """Return the active HarnessClient for reverse policy and Fused tool RPCs."""
        return self._client

    async def before_tool(self, tool_name: str, args: dict[str, Any], *, call_id: str = "") -> dict[str, Any] | None:
        """Evaluate policy.before_tool; returns a denial dict for tell_model or None to proceed."""
        key = approval_cache_key(tool_name, args)
        # Honor explicit resume decisions once so approved calls do not re-trigger suspension loops.
        if key in self._approved_calls:
            self._approved_calls.discard(key)
            return None
        if key in self._denied_calls:
            self._denied_calls.discard(key)
            return {"error": f"Tool {tool_name!r} was denied by approver", "denied_by_policy": True}
        reply = await self._client.policy_before_tool(
            tool=tool_name,
            args=dict(args),
            call_id=call_id,
            framework=self._framework,
            agent_name=self._agent_name,
        )
        decision = str(reply.get("decision", "allow"))
        on_deny = str(reply.get("on_deny", "tell_model"))
        if decision == "deny":
            reason = str(reply.get("reason") or f"tool {tool_name!r} denied by pack governance")
            # Abort the whole turn on end_run; otherwise feed a structured denial back to the model.
            if on_deny == "end_run":
                raise PolicyDeniedError(reason)
            return {"error": reason, "denied_by_policy": True}
        if decision == "require_approval":
            prompt = str(reply.get("approval_prompt") or f"Approve tool {tool_name!r}?")
            raise SuspendLoop(
                reason="approval",
                continuation_id=f"appr_{uuid.uuid4().hex[:12]}",
                message=prompt,
                payload={"tool": tool_name, "args": dict(args), "call_id": call_id, "on_deny": on_deny},
                state={"pending_approval_key": key},
            )
        modified = reply.get("modified_args")
        if isinstance(modified, dict):
            args.clear()
            args.update(modified)
        return None

    async def after_tool(
        self, tool_name: str, args: dict[str, Any], result: Any, *, error: str = "", call_id: str = ""
    ) -> tuple[bool, Any]:
        """Report tool output to policy.after_tool; returns (rewritten, value)."""
        reply = await self._client.policy_after_tool(
            tool=tool_name,
            args=dict(args),
            result=result,
            error=error,
            call_id=call_id,
            framework=self._framework,
            agent_name=self._agent_name,
        )
        if "rewritten_result" in reply and reply["rewritten_result"] is not None:
            return True, reply["rewritten_result"]
        return False, result

    async def before_model(self, *, provider: str = "", model: str = "", tools: list[str] | None = None) -> dict[str, Any]:
        """Check model allowlists and budgets before an LLM call, raising PolicyDeniedError on deny."""
        reply = await self._client.policy_before_model(
            provider=provider,
            model=model,
            tools=tools or [],
            framework=self._framework,
            agent_name=self._agent_name,
        )
        if str(reply.get("decision", "allow")) == "deny":
            raise PolicyDeniedError(str(reply.get("reason") or "model call denied by pack governance"))
        return reply

    async def after_model(
        self, *, provider: str = "", model: str = "", input_tokens: int = 0, output_tokens: int = 0, text: str = ""
    ) -> str | None:
        """Report model token usage and output; returns rewritten text when policy rewrote it."""
        reply = await self._client.policy_after_model(
            provider=provider,
            model=model,
            input_tokens=input_tokens,
            output_tokens=output_tokens,
            text=text,
            framework=self._framework,
            agent_name=self._agent_name,
        )
        if str(reply.get("decision", "allow")) == "deny":
            raise PolicyDeniedError(str(reply.get("reason") or "model output denied by pack governance"))
        rewritten = reply.get("rewritten_output")
        return str(rewritten) if rewritten else None

    async def wrap_tool_call(
        self,
        tool_name: str,
        args: dict[str, Any],
        execute: Callable[[dict[str, Any]], Awaitable[Any]],
        *,
        call_id: str = "",
    ) -> Any:
        """Execute before_tool, invoke execute if allowed, and return post-processed after_tool result."""
        short = await self.before_tool(tool_name, args, call_id=call_id)
        if short is not None:
            return short
        res = await execute(args)
        _, final = await self.after_tool(tool_name, args, res, call_id=call_id)
        return final


class BaseGovernanceWrapper:
    """Shared describe, suspend/resume continuation cache, and duck-target runner for framework wrappers."""

    framework: str = "custom"
    supports_reasoning: bool = False

    def __init__(self, target: Any, *, name: str = "") -> None:
        self._target = target
        self._name = name or getattr(target, "name", "") or f"{self.framework}-agent"
        self._pending: dict[str, dict[str, Any]] = {}

    def describe(self) -> dict[str, Any]:
        """Return LoopProtocol initialize metadata advertising all four enforced governance hooks."""
        return {
            "name": self._name,
            "framework": self.framework,
            "capabilities": {
                "streaming": True,
                "resume": True,
                "cancel": True,
                "external_tools": True,
                "state_delta": True,
                "reasoning": self.supports_reasoning,
                "multimodal": False,
                "governance_hooks": list(GOVERNANCE_HOOKS),
            },
        }

    async def run_turn(self, payload: dict[str, Any], client: HarnessClient, emit: EmitFn) -> dict[str, Any]:
        """Execute a fresh turn with a clean GovernanceCore instance."""
        core = GovernanceCore(client=client, framework=self.framework, agent_name=self._name)
        return await self._execute(payload, core, emit)

    async def resume_turn(self, payload: dict[str, Any], client: HarnessClient, emit: EmitFn) -> dict[str, Any]:
        """Resume a suspended turn after recording the approval or denial decision."""
        saved = self._pending.pop(str(payload.get("continuation_id", "")), {})
        approved_calls: set[str] = set()
        denied_calls: set[str] = set()
        pending_key = str((saved.get("state") or {}).get("pending_approval_key", ""))
        res_payload = payload.get("payload") or {}
        if pending_key:
            if res_payload.get("approved"):
                approved_calls.add(pending_key)
            else:
                denied_calls.add(pending_key)
                # Abort immediately when the suspended rule declared on_deny=end_run.
                if (saved.get("payload") or {}).get("on_deny") == "end_run":
                    raise PolicyDeniedError(str(res_payload.get("reason") or "approval denied"))
        core = GovernanceCore(
            client=client,
            framework=self.framework,
            agent_name=self._name,
            approved_calls=approved_calls,
            denied_calls=denied_calls,
        )
        merged = dict(saved.get("run_payload") or {})
        for key, val in payload.items():
            # Preserve saved turn context when resume omits or passes empty optional fields.
            if val is None or (key in ("session_id", "input", "tools", "ctx") and not val and key in merged):
                continue
            merged[key] = val
        return await self._execute(merged, core, emit)

    async def _execute(self, payload: dict[str, Any], core: GovernanceCore, emit: EmitFn) -> dict[str, Any]:
        """Capture SuspendLoop state into _pending before re-raising to LoopProtocolServer."""
        try:
            return await self._run_target(payload, core, emit)
        except SuspendLoop as susp:
            self._pending[susp.continuation_id] = {
                "run_payload": payload,
                "payload": susp.payload,
                "state": susp.state,
            }
            raise

    async def _run_target(self, payload: dict[str, Any], core: GovernanceCore, emit: EmitFn) -> dict[str, Any]:
        """Override in framework shims to adapt native execution onto GovernanceCore."""
        return await self._run_duck_target(payload, core, emit)

    async def _run_duck_target(self, payload: dict[str, Any], hook: Any, emit: EmitFn) -> dict[str, Any]:
        """Invoke a duck-typed callable or .run_turn object used in offline and conformance tests."""
        fn = self._target.run_turn if hasattr(self._target, "run_turn") else self._target
        result = fn(payload, hook, emit)
        if inspect.isawaitable(result):
            result = await result
        if isinstance(result, dict):
            return result
        text = "" if result is None else str(result)
        if text:
            await emit({"type": "message.delta", "text": text})
        return {"text": text}

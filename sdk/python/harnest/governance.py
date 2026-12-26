"""Framework-agnostic Pack governance client shared by ADK, LangGraph, and custom host apps."""

from __future__ import annotations

import asyncio
import inspect
import uuid
from dataclasses import dataclass
from typing import Any, Awaitable, Callable, Union

from .sidecar import SidecarClient


@dataclass(frozen=True)
class ApprovalRequest:
    """Metadata describing a tool invocation paused by a Pack require_approval rule."""

    tool: str
    args: dict[str, Any]
    prompt: str
    call_id: str = ""
    agent_name: str = ""
    framework: str = ""
    on_deny: str = "tell_model"


ApprovalHandler = Callable[[ApprovalRequest], Union[bool, Awaitable[bool]]]


class PolicyDeniedError(RuntimeError):
    """Raised when Fused Pack governance denies a tool or model call with end_run semantics."""


class ApprovalRequiredError(RuntimeError):
    """Raised when require_approval triggers without an approval_handler or checkpoint interrupt."""

    def __init__(self, request: ApprovalRequest, continuation_id: str = "") -> None:
        super().__init__(request.prompt or f"Approval required for tool {request.tool!r}")
        self.request = request
        self.continuation_id = continuation_id or f"appr_{uuid.uuid4().hex[:12]}"


def _deny_result(reason: str, on_deny: str) -> dict[str, Any]:
    """Apply end_run vs tell_model denial semantics consistently across frameworks."""
    if on_deny == "end_run":
        raise PolicyDeniedError(reason)
    return {"error": reason, "denied_by_policy": True}


class GovernanceCore:
    """Evaluates policy.* RPCs and pack.tool_call over a SidecarClient."""

    def __init__(
        self,
        client: SidecarClient,
        *,
        framework: str,
        agent_name: str = "",
        approval_handler: ApprovalHandler | None = None,
    ) -> None:
        self._client = client
        self._framework = framework
        self._agent_name = agent_name
        self._approval_handler = approval_handler
        self._hello_cache: dict[str, Any] | None = None
        self._applied_pack_dirs: set[str] = set()

    @property
    def client(self) -> SidecarClient:
        """Return the underlying SidecarClient instance."""
        return self._client

    @property
    def has_approval_handler(self) -> bool:
        """Report whether the caller installed an interactive approval_handler callback."""
        return self._approval_handler is not None

    async def before_tool(
        self,
        tool_name: str,
        args: dict[str, Any],
        *,
        call_id: str = "",
        session_id: str = "",
        allow_approval_callback: bool = True,
    ) -> dict[str, Any] | None:
        """Evaluate policy.before_tool; returns a denial dict for tell_model or None to proceed."""
        reply = await self._client.request(
            "policy.before_tool",
            {
                "tool": tool_name,
                "args": dict(args),
                "call_id": call_id,
                "session_id": session_id,
                "framework": self._framework,
                "agent_name": self._agent_name,
            },
        )
        reply = reply if isinstance(reply, dict) else {"decision": "allow"}
        decision = str(reply.get("decision", "allow"))
        on_deny = str(reply.get("on_deny", "tell_model"))
        if decision == "deny":
            reason = str(reply.get("reason") or f"tool {tool_name!r} denied by pack governance")
            return _deny_result(reason, on_deny)
        if decision == "require_approval":
            req = ApprovalRequest(
                tool=tool_name,
                args=dict(args),
                prompt=str(reply.get("approval_prompt") or f"Approve tool {tool_name!r}?"),
                call_id=call_id,
                agent_name=self._agent_name,
                framework=self._framework,
                on_deny=on_deny,
            )
            if allow_approval_callback and self._approval_handler is not None:
                approved = self._approval_handler(req)
                if inspect.isawaitable(approved):
                    approved = await approved
                if bool(approved):
                    return None
                return _deny_result(f"Tool {tool_name!r} was denied by approver", on_deny)
            raise ApprovalRequiredError(req)
        modified = reply.get("modified_args")
        if isinstance(modified, dict):
            args.clear()
            args.update(modified)
        return None

    async def after_tool(
        self,
        tool_name: str,
        args: dict[str, Any],
        result: Any,
        *,
        error: str = "",
        call_id: str = "",
        session_id: str = "",
    ) -> tuple[bool, Any]:
        """Report tool output to policy.after_tool; returns (rewritten, value)."""
        reply = await self._client.request(
            "policy.after_tool",
            {
                "tool": tool_name,
                "args": dict(args),
                "result": result,
                "error": error,
                "call_id": call_id,
                "session_id": session_id,
                "framework": self._framework,
                "agent_name": self._agent_name,
            },
        )
        if isinstance(reply, dict) and "rewritten_result" in reply and reply["rewritten_result"] is not None:
            return True, reply["rewritten_result"]
        return False, result

    async def before_model(
        self,
        *,
        provider: str = "",
        model: str = "",
        tools: list[str] | None = None,
        session_id: str = "",
    ) -> dict[str, Any]:
        """Check model allowlists and budgets before an LLM call, raising PolicyDeniedError on deny."""
        reply = await self._client.request(
            "policy.before_model",
            {
                "provider": provider,
                "model": model,
                "tools": list(tools or []),
                "session_id": session_id,
                "framework": self._framework,
                "agent_name": self._agent_name,
            },
        )
        reply = reply if isinstance(reply, dict) else {"decision": "allow"}
        if str(reply.get("decision", "allow")) == "deny":
            raise PolicyDeniedError(str(reply.get("reason") or "model call denied by pack governance"))
        return reply

    async def after_model(
        self,
        *,
        provider: str = "",
        model: str = "",
        input_tokens: int = 0,
        output_tokens: int = 0,
        text: str = "",
        session_id: str = "",
    ) -> str | None:
        """Report model usage and text to policy.after_model; returns rewritten output when provided."""
        reply = await self._client.request(
            "policy.after_model",
            {
                "provider": provider,
                "model": model,
                "input_tokens": input_tokens,
                "output_tokens": output_tokens,
                "text": text,
                "session_id": session_id,
                "framework": self._framework,
                "agent_name": self._agent_name,
            },
        )
        if isinstance(reply, dict):
            if str(reply.get("decision", "allow")) == "deny":
                raise PolicyDeniedError(str(reply.get("reason") or "model output denied by pack governance"))
            rewritten = reply.get("rewritten_output")
            if isinstance(rewritten, str) and rewritten:
                return rewritten
        return None

    @property
    def framework(self) -> str:
        """Return the governed host framework identifier."""
        return self._framework

    @property
    def agent_name(self) -> str:
        """Return the governed agent or graph name."""
        return self._agent_name

    @property
    def applied_pack_dirs(self) -> set[str]:
        """Return resolved pack directories already loaded in-process for this core."""
        return self._applied_pack_dirs

    async def hello(self, *, refresh: bool = False) -> dict[str, Any]:
        """Fetch and cache the sidecar.hello handshake payload (pack details and pack tool schemas)."""
        if self._hello_cache is None or refresh:
            self._hello_cache = await self._client.hello()
        return self._hello_cache

    async def list_pack_tools(self) -> list[dict[str, Any]]:
        """Query the sidecar handshake for Pack-contributed Fused tool schemas."""
        hello = await self.hello()
        tools = hello.get("pack_tools")
        return list(tools) if isinstance(tools, list) else []

    async def call_pack_tool(self, name: str, args: dict[str, Any] | None = None, *, call_id: str = "", session_id: str = "") -> Any:
        """Invoke a Fused Pack-contributed tool by name via pack.tool_call."""
        return await self._client.request(
            "pack.tool_call",
            {"name": name, "args": dict(args or {}), "call_id": call_id, "session_id": session_id},
        )


def close_governance_sync(client: SidecarClient) -> None:
    """Best-effort synchronous shutdown helper for callers outside an async context."""
    try:
        loop = asyncio.get_running_loop()
    except RuntimeError:
        client._kill_process_sync()
        return
    loop.create_task(client.close())

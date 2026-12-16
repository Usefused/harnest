"""Lower durable callables to ADK's native long-running tool boundary."""

from __future__ import annotations

from collections.abc import Callable
from typing import Any

from ..._journal import current
from ..._run_recovery import recovery_id
from ...durable import (
    FrameworkDurableSuspended,
    ResumeArtifact,
    _required_identity,
    is_durable_tool,
    framework_durable_call,
)


def prepare_tool_replay(invocation: Any) -> None:
    """Let ADK re-dispatch an unfinished Harnest tool on checkpoint recovery."""
    active = current()
    if active is None or active.request is None:
        return
    native_id = recovery_id(active.request)
    if native_id is None or native_id != invocation.invocation_id:
        # External continuations supply a FunctionResponse and must never
        # re-enter the tool that submitted the external work.
        return
    events = invocation.session.events
    event = next((item for item in reversed(events) if item.invocation_id == native_id), None)
    if event is None or not event.long_running_tool_ids or event.author != invocation.agent.name:
        return
    _replay_managed_calls(event, invocation.agent)


def _replay_managed_calls(event: Any, agent: Any) -> None:
    """Preserve native interrupts while releasing managed calls for journal replay."""
    names = {
        tool.name for tool in getattr(agent, "tools", ())
        if is_durable_tool(getattr(tool, "func", None))
    }
    # ADK otherwise waits for an external result and emits no events. Keep the
    # original call IDs and arguments so the tool reads its own recorded answer.
    replay = {call.id for call in event.get_function_calls() if call.name in names}
    event.long_running_tool_ids = event.long_running_tool_ids - replay or None


def adk_durable_tool(value: Callable[..., Any]) -> Any:
    """Lower a durable callable to ADK's native long-running tool boundary."""

    if not is_durable_tool(value):
        return value
    try:
        from google.adk.tools import LongRunningFunctionTool
    except ImportError as exc:  # pragma: no cover - optional runtime dependency
        raise RuntimeError("durable ADK tools require google-adk") from exc

    class _HarnestLongRunningFunctionTool(LongRunningFunctionTool):
        """Bind ADK's persisted invocation identity around authored execution."""

        async def run_async(self, *, args: dict[str, Any], tool_context: Any) -> Any:
            artifact = _adk_resume_artifact(tool_context, self.name)
            with framework_durable_call(artifact):
                try:
                    return await super().run_async(args=args, tool_context=tool_context)
                except FrameworkDurableSuspended:
                    return None

    return _HarnestLongRunningFunctionTool(value)


def _adk_resume_artifact(tool_context: Any, tool_name: str) -> ResumeArtifact:
    """Read the two ADK identities required by a later FunctionResponse."""

    # ToolContext exposes these stable identities directly. Reading its private
    # InvocationContext would couple Harnest to ADK's session proxy internals.
    invocation_id = getattr(tool_context, "invocation_id", None)
    function_call_id = getattr(tool_context, "function_call_id", None)
    return ResumeArtifact(
        framework="adk",
        framework_invocation_id=_required_identity(invocation_id, "invocation_id"),
        tool_call_id=_required_identity(function_call_id, "function_call_id"),
        tool_name=tool_name,
    )

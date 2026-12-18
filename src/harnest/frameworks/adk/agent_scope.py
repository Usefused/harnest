"""Scope actual native ADK work to the managed agent that owns its capabilities."""

from __future__ import annotations

from contextvars import ContextVar
from dataclasses import dataclass
from typing import Any

from ...context import activate_agent_scope


@dataclass(frozen=True, slots=True)
class _PendingModelOverride:
    """Carry one per-call BaseLlm override between before_model_callback and canonical_model_async."""

    model: Any
    agent_name: str | None
    invocation_id: str | None


_PENDING_MODEL_OVERRIDE: ContextVar[_PendingModelOverride | None] = ContextVar(
    "harnest_adk_pending_model_override", default=None
)


def set_adk_model_override(
    model: Any, *, agent_name: str | None, invocation_id: str | None
) -> None:
    """Bind one per-call ADK BaseLlm override for the upcoming canonical_model_async resolution."""
    _PENDING_MODEL_OVERRIDE.set(
        _PendingModelOverride(
            model=model,
            agent_name=agent_name,
            invocation_id=invocation_id,
        )
    )


def clear_adk_model_override() -> None:
    """Clear any unconsumed per-call ADK model override in the active context."""
    _PENDING_MODEL_OVERRIDE.set(None)


def consume_adk_model_override(
    *, agent_name: str | None, invocation_id: str | None
) -> Any | None:
    """Consume and return a matching per-call ADK model override, or None if absent."""
    pending = _PENDING_MODEL_OVERRIDE.get()
    # Skip override lookup when before_model did not install a replacement BaseLlm.
    if pending is None:
        return None
    same_agent = pending.agent_name is None or pending.agent_name == agent_name
    same_invocation = (
        pending.invocation_id is None
        or invocation_id is None
        or pending.invocation_id == invocation_id
    )
    # Prevent a parent or sibling agent's pending override from leaking into another agent.
    if not (same_agent and same_invocation):
        return None
    _PENDING_MODEL_OVERRIDE.set(None)
    return pending.model


def _agent_token_policy(agent: Any) -> Any | None:
    """Resolve any Harnest TokenPolicy attached to this agent's model or inherited from an ancestor."""
    current = agent
    while current is not None:
        model = getattr(current, "model", None)
        policy = getattr(model, "_harnest_token_policy", None)
        # Return immediately when the model wrapper exposes an attached TokenPolicy.
        if policy is not None:
            return policy
        # Stop walking ancestors once an agent configures its own unwrapped model.
        if model:
            return None
        current = getattr(current, "parent_agent", None)
    return None


def managed_adk_agent_type(native_type: type) -> type:
    """Wrap native execution without leaking child authority across yielded events."""

    class ManagedScopeLlmAgent(native_type):
        """Keep callbacks, model work, and authored tools under their owning agent."""

        async def canonical_model_async(self, ctx: Any) -> Any:
            """Honor a per-call before_model BaseLlm override while preserving token policy."""
            override = consume_adk_model_override(
                agent_name=self.name,
                invocation_id=getattr(ctx, "invocation_id", None),
            )
            # Fall back to standard ADK model resolution when no override is pending.
            if override is None:
                return await super().canonical_model_async(ctx)
            token_policy = _agent_token_policy(self)
            # Re-wrap overridden models so configured token budgets remain enforced.
            if token_policy is not None:
                from .tokens import wrap_adk_model

                return wrap_adk_model(override, token_policy, self.name)
            return override

        async def _run_impl(self, *, ctx: Any, node_input: Any) -> Any:
            """Show a graph's first agent the user's message once.

            ADK adds a node's input to the conversation. The first agent already
            has the same message there, as part of the session history.
            """
            if self.include_contents == "default" and node_input == ctx.user_content:
                node_input = None
            events = super()._run_impl(ctx=ctx, node_input=node_input)
            try:
                async for event in events:
                    yield event
            finally:
                await events.aclose()

        async def run_async(self, parent_context: Any) -> Any:
            """Re-enter scope per advancement so event consumers retain their own."""
            events = super().run_async(parent_context)
            try:
                while True:
                    with activate_agent_scope(self.name):
                        try:
                            event = await anext(events)
                        except StopAsyncIteration:
                            break
                    yield event
            finally:
                with activate_agent_scope(self.name):
                    await events.aclose()

    return ManagedScopeLlmAgent


def scope_native_adk_agent(target: Any) -> Any:
    """Deny inherited sandbox grants inside explicitly unmanaged native children."""
    from ...context_sandboxes import deny_sandbox_authority

    original = getattr(target, "run_async", None)
    if not callable(original) or getattr(target, "_harnest_sandbox_scoped", False):
        return target

    async def run_async(parent_context: Any) -> Any:
        """Keep unmanaged native execution separate from parent capabilities."""
        events = original(parent_context)
        try:
            while True:
                with deny_sandbox_authority(), activate_agent_scope(target.name):
                    try:
                        event = await anext(events)
                    except StopAsyncIteration:
                        break
                yield event
        finally:
            with deny_sandbox_authority(), activate_agent_scope(target.name):
                await events.aclose()

    # Preserve the native instance and its lifecycle; scope only its operation.
    object.__setattr__(target, "run_async", run_async)
    object.__setattr__(target, "_harnest_sandbox_scoped", True)
    return target

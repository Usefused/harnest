"""Bind nested durable declarations to stable paths in the deployed definition tree."""

from __future__ import annotations

from dataclasses import dataclass, replace
from typing import Any

from ._durability_config import RunPolicy
from .agent import AgentDefinition, _AdvancedAgentDefinition
from .graph import Event, Graph, GraphContext


@dataclass(frozen=True)
class ChildDefinition:
    """Pair a trusted authored identity with its framework-ready descendants."""

    original: Any
    lowered: Any


def descendants(root: Any) -> set[int]:
    """Allow named child declarations without allowing competing public roots."""
    from .agent_tree import walk_agent_tree

    return {id(item) for item in walk_agent_tree(root) if item is not root}


def bind_children(root: Any, targets: dict[str, Any], path: str = "") -> Any:
    """Prepare a lowering copy while leaving authored definitions and grants unchanged."""
    if isinstance(root, Graph):
        nodes = {
            name: _bind(node, targets, f"{path}/node/{name}", True)
            for name, node in root.nodes.items()
        }
        if any(node is not root.nodes[name] for name, node in nodes.items()):
            return replace(root, nodes=nodes)
    elif isinstance(root, AgentDefinition) and root.subagents:
        children = tuple(
            _bind(child, targets, f"{path}/agent/{getattr(child, 'name', '')}", False)
            for child in root.subagents
        )
        if any(a is not b for a, b in zip(children, root.subagents)):
            return replace(root, subagents=children)
    return root


def _bind(value: Any, targets: dict[str, Any], path: str, node: bool) -> Any:
    """Register children bottom-up so their own nested calls use independent owners."""
    definition = bind_children(value, targets, path)
    if not isinstance(value, RunPolicy):
        return definition
    if isinstance(value, _AdvancedAgentDefinition) and (
        value.input_adapter or value.output_adapter
    ):
        raise ValueError("embedded Agent.advanced cannot use root input/output adapters")
    if path in targets:
        raise ValueError(f"ambiguous durable child path {path}")
    targets[path] = ChildDefinition(value, definition)
    if node:
        return _child_node(path)
    # A native delegation target still needs its name and description for the
    # framework's routing. Only the lowering copy carries the private path.
    return _delegate(definition, path)


def _delegate(definition: Any, path: str) -> Any:
    """Tag only the adapter's private copy, never the reusable authored object."""
    delegate = replace(definition)
    object.__setattr__(delegate, "_child_path", path)
    return delegate


def runtime_parent(root: Any) -> Any:
    """Pass a dynamic delegate to the same child runtime as an explicit SubAgent."""
    if not isinstance(root, AgentDefinition) or not root.subagents:
        return root
    children = tuple(
        _delegate(child, "/runtime") if isinstance(child, RunPolicy) else runtime_parent(child)
        for child in root.subagents
    )
    return replace(root, subagents=children)


def _child_node(path: str) -> Any:
    """Adapt child output back to the graph's portable event contract."""

    async def invoke(value: Any, *, context: GraphContext) -> Event:
        """Forward only the node input and portable workflow state."""
        return await _child_runs().node(path, value, context.state)

    return invoke


def _child_runs() -> Any:
    """Resolve the driver from the live application, never from persisted import names."""
    from .context import current

    host = current()._subagent_host
    if host is None or host.children is None:
        raise RuntimeError("durable child requires its managed application runtime")
    return host.children


async def invoke_child(path: str, value: Any, state: Any, definition: Any) -> Any:
    """Dispatch a native transfer using the same private owner as graph nodes."""
    if path == "/runtime":
        from .context import current
        from ._child_runs import open_child

        handle = await open_child(current()._subagent_host, definition)
        try:
            return await handle.runs.invoke(handle.path, value, state)
        finally:
            await handle.close()
    return await _child_runs().invoke(path, value, state)

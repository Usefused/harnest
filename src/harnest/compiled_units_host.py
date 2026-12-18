"""Answer compiled units' calls back into Harnest: tools, sandboxes, and stores.

Each operation mirrors what the agent's Python code can do in the same
invocation: call one of the agent's tools (approvals included), run code in
one of its sandboxes (``context.sandboxes``), or call a method on one of its
custom stores (``context.storage``). Units get exactly the agent's access; no
per-unit declarations are needed.
"""

from __future__ import annotations

import base64
import inspect
from collections.abc import Awaitable, Callable, Mapping
from typing import Any

from .compiled_units_exchange import HostCallFailed


class HostServices:
    """The operations units may call mid-call, bound to one agent's tools."""

    def __init__(self) -> None:
        self._tools: dict[str, Callable[..., Any]] = {}

    def bind_tools(self, tools: Mapping[str, Callable[..., Any]]) -> None:
        """Let units call the agent's tools by name, in any language."""

        from .tool_lifecycle import awaitable_tool

        self._tools = {name: awaitable_tool(function) for name, function in tools.items()}

    async def handle(self, call: Mapping[str, Any]) -> Any:
        """Run one call and return its JSON-serialisable result."""

        operations: dict[str, Callable[[Mapping[str, Any]], Awaitable[Any]]] = {
            "tool.call": self._call_tool,
            "sandbox.run": _run_sandbox,
            "storage.call": _call_store,
        }
        operation = operations.get(str(call.get("op")))
        if operation is None:
            raise HostCallFailed(f"unknown operation {call.get('op')!r}", "not_found")
        arguments = call.get("args") or {}
        if not isinstance(arguments, Mapping):
            raise HostCallFailed("call arguments must be an object")
        return _jsonable(await operation(arguments))

    async def _call_tool(self, arguments: Mapping[str, Any]) -> Any:
        name = arguments.get("name")
        function = self._tools.get(name) if isinstance(name, str) else None
        if function is None:
            raise HostCallFailed(f"no tool named {name!r}", "not_found")
        return await _call(function, _object(arguments.get("input"), "tool input"))


async def _run_sandbox(arguments: Mapping[str, Any]) -> dict[str, Any]:
    from . import context
    from .sandbox_types import SandboxFile

    name, code = arguments.get("name"), arguments.get("code")
    if not isinstance(name, str) or not isinstance(code, str):
        raise HostCallFailed("sandbox.run needs a sandbox name and code")
    files = tuple(
        SandboxFile(name=item["name"], content=item["content_base64"], mime_type=item.get("mime_type") or "text/plain")
        for item in arguments.get("files") or ()
    )
    try:
        sandbox = context.sandboxes[name]
    except LookupError as exc:
        raise HostCallFailed(str(exc) or f"no sandbox named {name!r}", "not_found") from exc
    result = await sandbox.aexecute(code, input_files=files)
    return {
        "status": result.status.value,
        "exit_code": result.exit_code,
        "stdout": result.stdout,
        "stderr": result.stderr,
        "files": [_file(item) for item in result.output_files],
    }


def _file(item: Any) -> dict[str, Any]:
    content = item.content if isinstance(item.content, str) else base64.b64encode(item.content).decode()
    return {"name": item.name, "mime_type": item.mime_type, "content_base64": content}


async def _call_store(arguments: Mapping[str, Any]) -> Any:
    from . import context

    name, method = arguments.get("name"), arguments.get("method")
    if not isinstance(name, str) or not isinstance(method, str) or method.startswith("_"):
        raise HostCallFailed("storage.call needs a store name and a public method name")
    try:
        store = context.storage(name)
    except LookupError as exc:
        raise HostCallFailed(str(exc) or f"no store named {name!r}", "not_found") from exc
    function = getattr(store, method, None)
    if not callable(function):
        raise HostCallFailed(f"store {name!r} has no method {method!r}", "not_found")
    return await _call(function, _object(arguments.get("args"), "store arguments"))


async def _call(function: Callable[..., Any], arguments: Mapping[str, Any]) -> Any:
    result = function(**arguments)
    return await result if inspect.isawaitable(result) else result


def _object(value: Any, label: str) -> Mapping[str, Any]:
    if value is None:
        return {}
    if not isinstance(value, Mapping):
        raise HostCallFailed(f"{label} must be an object")
    return value


def _jsonable(value: Any) -> Any:
    """Convert models, dataclasses, and enums the way Python tools' results are."""

    from pydantic_core import PydanticSerializationError, to_jsonable_python

    try:
        return to_jsonable_python(value)
    except (PydanticSerializationError, TypeError, ValueError) as exc:
        raise HostCallFailed(f"result is not JSON-serialisable: {exc}") from exc


__all__ = ["HostServices"]

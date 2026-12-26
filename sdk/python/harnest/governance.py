"""Applies a company's pack to an app that runs its own turns. ADK, LangGraph and other frameworks share this client."""

from __future__ import annotations

import asyncio
import contextvars
import importlib.metadata
import inspect
import json
import os
import re
import sys
import tomllib
import uuid
from dataclasses import dataclass, field
from typing import Any, Awaitable, Callable, Coroutine, Union

from .sidecar import SidecarClient, background_loop, resolve_company_cli


@dataclass(frozen=True)
class ApprovalRequest:
    """Describes a tool call that waits for a person."""

    tool: str
    args: dict[str, Any]
    prompt: str
    call_id: str = ""
    agent_name: str = ""
    framework: str = ""
    on_deny: str = "tell_model"


ApprovalHandler = Callable[[ApprovalRequest], Union[bool, Awaitable[bool]]]


class PolicyDeniedError(RuntimeError):
    """Raised when the pack stops a run."""


class ApprovalRequiredError(RuntimeError):
    """Raised when a tool needs approval and nothing in the app can ask for it."""

    def __init__(self, request: ApprovalRequest, continuation_id: str = "") -> None:
        super().__init__(request.prompt or f"Approval required for tool {request.tool!r}")
        self.request = request
        self.continuation_id = continuation_id or f"appr_{uuid.uuid4().hex[:12]}"


@dataclass(frozen=True)
class Turn:
    """Identifies one run of the app, so that hooks and token budgets see its steps together."""

    run_id: str = field(default_factory=lambda: f"run_{uuid.uuid4().hex}")
    session_id: str = ""
    user_id: str = ""
    # The agent that takes this step, when the app has several.
    agent_name: str = ""


# Set while a synchronous caller waits for the coroutines below.
_blocking: contextvars.ContextVar[bool] = contextvars.ContextVar("harnest_blocking", default=False)


def run_blocking(coroutine: Coroutine[Any, Any, Any]) -> Any:
    """Finish a coroutine of this module in the caller's own thread and context, with or without a running event loop."""
    token = _blocking.set(True)
    try:
        coroutine.send(None)
    except StopIteration as done:
        return done.value
    finally:
        _blocking.reset(token)
    coroutine.close()
    raise RuntimeError("a synchronous run cannot wait for asynchronous code; use the asynchronous method instead")


def denied(reason: str, on_deny: str) -> dict[str, Any]:
    """Stop the run, or return the refusal as the tool's result so that the model can react."""
    if on_deny == "end_run":
        raise PolicyDeniedError(reason)
    return {"error": reason, "denied_by_policy": True}


def to_json(value: Any) -> Any:
    """Convert values that only exist in the app, such as message objects, to text."""
    return json.loads(json.dumps(value, default=str))


class GovernanceCore:
    """Runs the pack's rules, hooks and tools inside the company CLI."""

    def __init__(
        self,
        pack: str | os.PathLike[str],
        *,
        framework: str = "custom",
        agent_name: str = "",
        approval_handler: ApprovalHandler | None = None,
        cwd: str | os.PathLike[str] | None = None,
        env: dict[str, str] | None = None,
    ) -> None:
        """Start the company CLI at once, so an app without its pack fails before the first user message."""
        self._binary = resolve_company_cli(pack)
        self._framework = framework
        self._agent_name = agent_name
        self._approval_handler = approval_handler
        self._options = {"cwd": cwd, "env": env}
        self._client: SidecarClient | None = None
        self._pid = 0
        self._pack = run_blocking(self._describe())
        _check_python_packages(self._pack, env)

    def __deepcopy__(self, _memo: dict[int, Any]) -> GovernanceCore:
        """Frameworks copy tools and requests. The copies use the same connection."""
        return self

    async def _describe(self) -> dict[str, Any]:
        """Read the pack's name, instructions and tools."""
        hello = await self._call("sidecar.hello", {})
        pack = hello.get("pack") if isinstance(hello, dict) else None
        if not isinstance(pack, dict):
            await self.close()
            raise ValueError(f"{self._binary} contains no pack. Pass the company CLI that `harnest compile` built from a pack agent.")
        return pack

    @property
    def pack_name(self) -> str:
        """Return the name of the original agent."""
        return str(self._pack.get("name") or "")

    @property
    def instructions(self) -> str:
        """Return the instructions of the original agent."""
        return str(self._pack.get("instructions") or "")

    @property
    def tools(self) -> list[dict[str, Any]]:
        """Return the name, description and input_schema of every tool of the original agent."""
        return list(self._pack.get("tools") or [])

    @property
    def holds_answers(self) -> bool:
        """Report whether hooks see the finished answer, which means that it cannot be streamed before that."""
        return bool(self._pack.get("holds_answers"))

    @property
    def framework(self) -> str:
        """Return the framework of the app."""
        return self._framework

    @property
    def agent_name(self) -> str:
        """Return the name of the app's agent."""
        return self._agent_name

    def check_names(self, names: list[str]) -> None:
        """Refuse an app that has its own tool with the name of a pack tool."""
        same = sorted({str(tool["name"]) for tool in self.tools} & set(names))
        if same:
            raise ValueError(f"pack {self.pack_name} already has these tools: {', '.join(same)}. Rename or remove yours.")

    async def _call(self, op: str, params: dict[str, Any]) -> Any:
        """Send one request from any thread or event loop."""
        if self._client is None or self._pid != os.getpid():
            self._client, self._pid = SidecarClient(binary=self._binary, **self._options), os.getpid()  # type: ignore[arg-type]
        future = asyncio.run_coroutine_threadsafe(self._client.request(op, params), background_loop())
        if _blocking.get():
            return future.result()
        return await asyncio.wrap_future(future)

    async def _policy(self, step: str, turn: Turn, **params: Any) -> dict[str, Any]:
        """Report one step and return what the pack decided."""
        reply = await self._call(f"policy.{step}", to_json({
            "framework": self._framework, "agent_name": turn.agent_name or self._agent_name, "run_id": turn.run_id,
            "session_id": turn.session_id, "principal": {"user_id": turn.user_id}, **params,
        }))
        return reply if isinstance(reply, dict) else {}

    async def _checked(self, step: str, turn: Turn, **params: Any) -> dict[str, Any]:
        """Report a step whose refusal always ends the run."""
        reply = await self._policy(step, turn, **params)
        if reply.get("decision") != "allow":
            raise PolicyDeniedError(str(reply.get("reason") or f"pack {self.pack_name} stopped this run"))
        return reply

    async def before_invoke(self, input: Any, turn: Turn) -> dict[str, Any]:
        """Check the user's message. The reply may contain a new `input`, or an `output` to answer with."""
        return await self._checked("before_invoke", turn, input=input)

    async def after_invoke(self, text: str, turn: Turn) -> Any:
        """Check the final answer and return the one to use."""
        reply = await self._checked("after_invoke", turn, text=text)
        return text if reply.get("output") is None else reply["output"]

    async def before_model(
        self, turn: Turn, *, provider: str = "", model: str = "", tools: list[str] | None = None, messages: list[Any] | None = None,
    ) -> dict[str, Any]:
        """Check a model call. The reply may hide tools, add directives, choose another model or contain the `output`."""
        return await self._checked("before_model", turn, provider=provider, model=model, tools=list(tools or []), messages=messages or [])

    async def after_model(
        self, turn: Turn, *, provider: str = "", model: str = "", input_tokens: int = 0, output_tokens: int = 0, tool_calls: int = 0, text: str = "",
    ) -> Any:
        """Count the tokens, and return the text that replaces the model's answer or None."""
        reply = await self._checked(
            "after_model", turn, provider=provider, model=model, input_tokens=input_tokens, output_tokens=output_tokens, tool_calls=tool_calls, text=text,
        )
        return reply.get("output")

    async def before_tool(self, tool: str, args: dict[str, Any], turn: Turn | None = None, *, call_id: str = "") -> Any:
        """Check a tool call and change args in place. Return a result to use instead of running the tool, or None."""
        reply = await self._policy("before_tool", turn or Turn(), tool=tool, args=args, call_id=call_id)
        decision, on_deny = reply.get("decision"), str(reply.get("on_deny") or "tell_model")
        if decision not in ("allow", "require_approval"):
            return denied(str(reply.get("reason") or f"tool {tool!r} is blocked"), on_deny)
        if isinstance(reply.get("input"), dict):
            args.clear()
            args.update(reply["input"])
        if decision == "require_approval" and not await self._approve(ApprovalRequest(
            tool=tool, args=dict(args), prompt=str(reply.get("approval_prompt") or f"Approve tool {tool!r}?"),
            call_id=call_id, agent_name=(turn.agent_name if turn else "") or self._agent_name, framework=self._framework, on_deny=on_deny,
        )):
            return denied(f"Tool {tool!r} was denied by approver", on_deny)
        return reply.get("output")

    async def _approve(self, request: ApprovalRequest) -> bool:
        """Ask the app's approval handler, or let the framework ask."""
        if self._approval_handler is None:
            raise ApprovalRequiredError(request)
        answer = self._approval_handler(request)
        if inspect.isawaitable(answer):
            answer = asyncio.run(_wait(answer)) if _blocking.get() else await answer
        return bool(answer)

    async def after_tool(self, tool: str, args: dict[str, Any], result: Any, turn: Turn | None = None, *, call_id: str = "") -> tuple[bool, Any]:
        """Check a tool's result. Return whether it changed, and the result to use."""
        reply = await self._policy("after_tool", turn or Turn(), tool=tool, args=args, result=result, call_id=call_id)
        if reply.get("decision") != "allow":
            return True, denied(str(reply.get("reason") or f"the result of {tool!r} is blocked"), "tell_model")
        return (False, result) if reply.get("output") is None else (True, reply["output"])

    async def tool_failed(self, tool: str, error: BaseException, turn: Turn, *, call_id: str = "") -> None:
        """Tell the pack's hooks that a tool failed."""
        await self._policy("on_tool_error", turn, tool=tool, error=str(error) or type(error).__name__, call_id=call_id)

    async def call_pack_tool(self, name: str, args: dict[str, Any] | None = None, turn: Turn | None = None, *, call_id: str = "") -> Any:
        """Run one of the pack's tools. Call before_tool and after_tool around it, as for the app's own tools."""
        turn = turn or Turn()
        reply = await self._call("pack.tool_call", to_json({
            "name": name, "args": dict(args or {}), "call_id": call_id, "run_id": turn.run_id,
            "session_id": turn.session_id, "principal": {"user_id": turn.user_id},
        }))
        return {"error": reply["error"]} if "error" in reply else reply.get("output")

    async def end_run(self, turn: Turn, error: BaseException | None = None) -> None:
        """Finish a run, and tell the pack's hooks when it failed."""
        if error is not None:
            await self._policy("on_error", turn, error=str(error) or type(error).__name__)
        await self._call("pack.end_run", {"run_id": turn.run_id})

    async def close(self) -> None:
        """Stop the company CLI."""
        client, self._client = self._client, None
        if client is None or self._pid != os.getpid():
            return
        future = asyncio.run_coroutine_threadsafe(client.close(), background_loop())
        if _blocking.get():
            future.result()
        else:
            await asyncio.wrap_future(future)


    def close_now(self) -> None:
        """Stop the company CLI from synchronous code."""
        run_blocking(self.close())


async def _wait(answer: Awaitable[Any]) -> Any:
    """Give asyncio.run a coroutine for any awaitable."""
    return await answer


def _check_python_packages(pack: dict[str, Any], env: dict[str, str] | None) -> None:
    """List the packages that the pack's Python code needs and this environment lacks."""
    interpreter = (env or {}).get("HARNEST_PYTHON") or os.environ.get("HARNEST_PYTHON")
    # Another interpreter has its own packages.
    if interpreter and os.path.realpath(interpreter) != os.path.realpath(sys.executable):
        return
    missing = [spec for spec in tomllib.loads(str(pack.get("python_project") or "")).get("project", {}).get("dependencies", []) if not _installed(spec)]
    if missing:
        wanted = " ".join(json.dumps(spec) for spec in missing)
        raise ModuleNotFoundError(f"pack {pack.get('name')} needs Python packages that are not installed. Run: pip install {wanted}")


def _installed(requirement: str) -> bool:
    """Check a requirement such as `httpx>=0.27; python_version > "3.9"`."""
    try:
        from packaging.requirements import Requirement
    except ImportError:
        name = re.match(r"\s*([A-Za-z0-9._-]+)", requirement)
        # A condition after the semicolon may exclude this environment.
        return ";" in requirement or name is None or _version(name.group(1)) is not None
    wanted = Requirement(requirement)
    if wanted.marker is not None and not wanted.marker.evaluate():
        return True
    version = _version(wanted.name)
    return version is not None and wanted.specifier.contains(version, prereleases=True)


def _version(package: str) -> str | None:
    """Return the installed version of a package."""
    try:
        return importlib.metadata.version(package)
    except importlib.metadata.PackageNotFoundError:
        return None

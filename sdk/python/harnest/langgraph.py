"""Adds a company's pack to a LangGraph graph. Importing this module requires langgraph."""

from __future__ import annotations

import contextvars
import functools
import json
import os
from dataclasses import dataclass, field
from typing import Any, AsyncIterator, Callable, Iterator

from langchain_core.language_models.chat_models import BaseChatModel
from langchain_core.language_models.llms import BaseLLM
from langchain_core.messages import AIMessage, AIMessageChunk, HumanMessage, SystemMessage, ToolMessage, convert_to_messages
from langchain_core.outputs import ChatGeneration, ChatResult
from langchain_core.tools import BaseTool, StructuredTool
from langgraph.config import get_config
from langgraph.errors import GraphBubbleUp
from langgraph.graph import StateGraph
from langgraph.prebuilt import ToolNode
from langgraph.pregel import Pregel
from langgraph.types import interrupt

from .governance import ApprovalHandler, ApprovalRequiredError, GovernanceCore, PolicyDeniedError, Turn, denied, run_blocking


# LangChain's provider names, and the names that the rules use.
_PROVIDERS = {"google_genai": "gemini", "amazon_bedrock": "bedrock"}


@dataclass
class _Run:
    """One run of a governed graph."""

    pack: _GraphPack
    turn: Turn
    # An answer that a hook gave instead of the agent.
    answer: Any = None
    hidden: set[str] = field(default_factory=set)
    stopped: PolicyDeniedError | None = None

    def check(self) -> None:
        """End the run even when a node turned our refusal into a message for the model."""
        if self.stopped is not None:
            raise self.stopped

    def check_answer(self) -> None:
        """Refuse a finished run that never gave the hook's answer."""
        if self.answer is not None:
            raise PolicyDeniedError("a hook answered this message itself, but the graph did not ask its agent's model for an answer")


# The run that the current code belongs to. LangGraph copies it into every node, thread and task that it starts.
_current: contextvars.ContextVar[_Run | None] = contextvars.ContextVar("harnest_run", default=None)


def _text(message: Any) -> str:
    """Return the text of a message."""
    content = message.content
    if isinstance(content, str):
        return content
    return "".join(block if isinstance(block, str) else str(block.get("text") or "") for block in content if isinstance(block, (str, dict)))


def _as_text(value: Any) -> str:
    """Show a hook's replacement to the user or the model."""
    return value if isinstance(value, str) else json.dumps(value)


def _tool_names(tools: Any) -> list[str]:
    """List the tool names in a model call, whatever the provider's format."""
    names: list[str] = []
    for entry in tools or []:
        if not isinstance(entry, dict):
            names.append(str(getattr(entry, "name", "")))
            continue
        for shape in (entry, entry.get("function"), entry.get("toolSpec"), *(entry.get("function_declarations") or [])):
            if isinstance(shape, dict) and shape.get("name"):
                names.append(str(shape["name"]))
    return names


def _without_tools(tools: list[Any], hidden: set[str]) -> list[Any]:
    """Take tools out of a model call."""
    kept = []
    for entry in tools:
        if isinstance(entry, dict) and entry.get("function_declarations"):
            entry = {**entry, "function_declarations": [item for item in entry["function_declarations"] if item.get("name") not in hidden]}
            if entry["function_declarations"]:
                kept.append(entry)
        elif not hidden.intersection(_tool_names([entry])):
            kept.append(entry)
    return kept


def _model_names(model: BaseChatModel, kwargs: dict[str, Any]) -> tuple[str, str]:
    """Return the provider and model the way that LangChain reports them to tracing."""
    known = model._get_ls_params(**{key: value for key, value in kwargs.items() if key == "model"})
    provider = str(known.get("ls_provider") or type(model).__name__.lower())
    return _PROVIDERS.get(provider, provider), str(kwargs.get("model") or known.get("ls_model_name") or "")


def _with_system_text(messages: list[Any], first: str, last: str) -> list[Any]:
    """Add text before and after the system message."""
    if not first and not last:
        return messages
    own = _text(messages[0]) if messages and messages[0].type == "system" else ""
    rest = messages[1:] if own else messages
    return [SystemMessage(content="\n\n".join(filter(None, [first, own, last]))), *rest]


class _GraphPack:
    """Connects one graph to its pack."""

    def __init__(self, core: GovernanceCore, graph: Pregel) -> None:
        """Add the pack's tools to the graph, or explain why that is impossible."""
        self.core = core
        nodes = _find_tool_nodes(graph)
        self._team_tools = {name for node in nodes for name in node.tools_by_name}
        core.check_names(sorted(self._team_tools))
        self.tools = [self._make_tool(spec) for spec in core.tools]
        # Refuse attaching Pack tools when the graph lacks a ToolNode to execute them (create_react_agent omits ToolNode on an empty list).
        if self.tools and not nodes:
            raise ValueError(
                f"pack {core.pack_name} has tools, but this graph has no ToolNode to run them. "
                "Add a ToolNode to your StateGraph (which may be empty: ToolNode([])), "
                "or pass at least one tool to create_react_agent."
            )
        for node in nodes:
            node.tools_by_name.update({tool.name: tool for tool in self.tools})

    def _make_tool(self, spec: dict[str, Any]) -> BaseTool:
        """Create a LangChain tool that runs in the company CLI."""
        name = str(spec["name"])

        async def call(args: dict[str, Any]) -> Any:
            """Send a call that the wrapper around every tool has already checked."""
            run = _current.get()
            # The graph can also be used without the pack's rules.
            if run is None or run.pack is not self:
                raise PolicyDeniedError(f"tool {name!r} belongs to a pack; use the graph returned by govern()")
            return await self.core.call_pack_tool(name, args, run.turn)

        async def run_async(**args: Any) -> Any:
            """Run the tool from asynchronous code."""
            return await call(args)

        return StructuredTool(
            name=name, description=str(spec.get("description") or name), args_schema=spec.get("input_schema") or {"type": "object", "properties": {}},
            func=lambda **args: run_blocking(call(args)), coroutine=run_async,
        )

    def is_agent_call(self, offered: list[str]) -> bool:
        """Tell the agent's own model calls from others, such as a summary: they offer a tool that the graph can run."""
        return not self._team_tools or not self._team_tools.isdisjoint(offered)

    def add_to_call(self, model: BaseChatModel, messages: list[Any], kwargs: dict[str, Any]) -> tuple[list[Any], dict[str, Any]]:
        """Give an agent's model call the pack's instructions and tools."""
        offered = _tool_names(kwargs.get("tools"))
        self.core.check_names(offered)
        if self.tools:
            # The model's own method knows the format that its provider expects.
            bound = model.bind_tools(self.tools)
            kwargs = {**kwargs, "tools": [*(kwargs.get("tools") or []), *bound.kwargs["tools"]]}  # type: ignore[attr-defined]
        return _with_system_text(messages, self.core.instructions, ""), kwargs


def _find_tool_nodes(graph: Any) -> list[ToolNode]:
    """Collect the ToolNodes of a graph and its subgraphs, including those that a node function uses."""
    found: list[ToolNode] = []
    seen: set[int] = set()

    def walk(value: Any, depth: int) -> None:
        """Look inside runnables, containers and closures."""
        if value is None or depth > 8 or id(value) in seen:
            return
        seen.add(id(value))
        if isinstance(value, ToolNode):
            found.append(value)
            return
        for part in _parts(value):
            walk(part, depth + 1)

    walk(graph, 0)
    return found


def _parts(value: Any) -> list[Any]:
    """List what a value contains that could be or contain a ToolNode."""
    if isinstance(value, Pregel):
        return list(value.nodes.values())
    if isinstance(value, (list, tuple)):
        return list(value)
    if isinstance(value, dict):
        return list(value.values())
    names = ("bound", "runnable", "func", "afunc", "first", "middle", "last", "steps", "steps__")
    parts = [getattr(value, name, None) for name in names]
    function = getattr(value, "__func__", value)
    for cell in getattr(function, "__closure__", None) or ():
        try:
            parts.append(cell.cell_contents)
        except ValueError:
            continue
    # A node function can also use a graph or ToolNode of its module.
    names_used = getattr(getattr(function, "__code__", None), "co_names", ())
    module = getattr(function, "__globals__", {})
    parts += [module[name] for name in names_used if isinstance(module.get(name), (ToolNode, Pregel))]
    return parts


@dataclass
class _ModelCall:
    """A model call after the pack changed it."""

    messages: list[Any]
    kwargs: dict[str, Any]
    is_agent: bool
    provider: str = ""
    model: str = ""
    answer: Any = None


async def _before_model(run: _Run, model: BaseChatModel, messages: list[Any], kwargs: dict[str, Any]) -> _ModelCall:
    """Check a model call and apply what the pack returns."""
    run.check()
    pack = run.pack
    is_agent = pack.is_agent_call(_tool_names(kwargs.get("tools")))
    if is_agent:
        messages, kwargs = pack.add_to_call(model, messages, kwargs)
        # A hook answered the user already, so the agent says exactly that.
        if run.answer is not None:
            answer, run.answer = run.answer, None
            return _ModelCall(messages, kwargs, is_agent, answer=answer)
    provider, name = _model_names(model, kwargs)
    offered = _tool_names(kwargs.get("tools"))
    roles = {"human": "user", "ai": "assistant"}
    reply = await pack.core.before_model(
        run.turn, provider=provider, model=name, tools=offered,
        messages=[{"role": roles.get(item.type, item.type), "content": [{"type": "text", "text": _text(item)}]} for item in messages],
    )
    hidden = set(reply.get("hide_tools") or [])
    if reply.get("allowed_tools") is not None:
        hidden |= set(offered) - set(reply["allowed_tools"])
    run.hidden = hidden
    if hidden and kwargs.get("tools"):
        kwargs = {**kwargs, "tools": _without_tools(kwargs["tools"], hidden)}
        if not kwargs["tools"]:
            kwargs = {key: value for key, value in kwargs.items() if key not in ("tools", "tool_choice")}
    if reply.get("model_override"):
        kwargs = {**kwargs, "model": reply["model_override"]}
    messages = _with_system_text(messages, "", "\n\n".join(reply.get("system_directives") or []))
    return _ModelCall(messages, kwargs, is_agent, provider, name, reply.get("output"))


async def _after_model(run: _Run, call: _ModelCall, result: ChatResult) -> ChatResult:
    """Count tokens and check the answer. An agent's answer without tool calls is also the answer of the run."""
    if not run.pack.core.holds_answers:
        return result
    message = result.generations[0].message
    usage = getattr(message, "usage_metadata", None) or {}
    # A skipped call used no tokens and has no model.
    if call.answer is None:
        output = await run.pack.core.after_model(
            run.turn, provider=call.provider, model=call.model, text=_text(message), tool_calls=len(getattr(message, "tool_calls", None) or []),
            input_tokens=usage.get("input_tokens", 0), output_tokens=usage.get("output_tokens", 0),
        )
        if output is not None:
            message = _answer(output, message)
    if call.is_agent and not getattr(message, "tool_calls", None):
        text = _text(message)
        answer = await run.pack.core.after_invoke(text, run.turn)
        if answer != text:
            message = _answer(answer, message)
    return result if message is result.generations[0].message else ChatResult(generations=[ChatGeneration(message=message)], llm_output=result.llm_output)


def _answer(value: Any, original: AIMessage | None = None) -> AIMessage:
    """Create the message that replaces a model's answer. It keeps the usage, and nothing else that could repeat the old text."""
    return AIMessage(content=_as_text(value), id=original.id if original else None, usage_metadata=original.usage_metadata if original else None)


def _finish_message(result: ChatResult, run_manager: Any) -> ChatResult:
    """Give the message the ID that LangChain would have given it."""
    for index, generation in enumerate(result.generations):
        if generation.message.id is None and run_manager is not None:
            generation.message.id = f"lc_run--{run_manager.run_id}-{index}"
    return result


def _generate(original: Callable[..., ChatResult]) -> Callable[..., ChatResult]:
    """Wrap the method behind every finished answer of a chat model."""

    @functools.wraps(original)
    def generate(self: BaseChatModel, messages: list[Any], stop: Any = None, run_manager: Any = None, **kwargs: Any) -> ChatResult:
        """Check the call before and after the model."""
        run = _current.get()
        if run is None:
            return original(self, messages, stop=stop, run_manager=run_manager, **kwargs)
        call = run_blocking(_before_model(run, self, messages, kwargs))
        if call.answer is not None:
            result = ChatResult(generations=[ChatGeneration(message=_answer(call.answer))])
        else:
            # Without the run manager, no part of the answer is shown before the hooks have seen it.
            manager = None if run.pack.core.holds_answers else run_manager
            result = original(self, call.messages, stop=stop, run_manager=manager, **call.kwargs)
        return _finish_message(run_blocking(_after_model(run, call, result)), run_manager)

    return generate


def _agenerate(original: Callable[..., Any]) -> Callable[..., Any]:
    """Wrap the asynchronous method behind every finished answer of a chat model."""

    @functools.wraps(original)
    async def agenerate(self: BaseChatModel, messages: list[Any], stop: Any = None, run_manager: Any = None, **kwargs: Any) -> ChatResult:
        """Check the call before and after the model."""
        run = _current.get()
        if run is None:
            return await original(self, messages, stop=stop, run_manager=run_manager, **kwargs)
        call = await _before_model(run, self, messages, kwargs)
        if call.answer is not None:
            result = ChatResult(generations=[ChatGeneration(message=_answer(call.answer))])
        else:
            manager = None if run.pack.core.holds_answers else run_manager
            result = await original(self, call.messages, stop=stop, run_manager=manager, **call.kwargs)
        return _finish_message(await _after_model(run, call, result), run_manager)

    return agenerate


def _chunk(message: AIMessage) -> AIMessageChunk:
    """Return a finished answer as a stream of one part."""
    return AIMessageChunk(**{**message.model_dump(exclude={"type"}), "chunk_position": "last"})


def _streams(run: _Run, model: BaseChatModel, kwargs: dict[str, Any], *, async_api: bool) -> bool:
    """Report whether parts of an answer may be shown as they arrive."""
    return not run.pack.core.holds_answers and model._should_stream(async_api=async_api, **{**kwargs, "stream": True})


def _stream(original: Callable[..., Any]) -> Callable[..., Any]:
    """Wrap a chat model's stream."""

    @functools.wraps(original)
    def stream(self: BaseChatModel, input: Any, config: Any = None, *, stop: Any = None, **kwargs: Any) -> Iterator[Any]:
        """Check the call, and stream only when no hook needs the finished answer."""
        run = _current.get()
        if run is None:
            yield from original(self, input, config, stop=stop, **kwargs)
        elif not _streams(run, self, kwargs, async_api=False):
            yield _chunk(self.invoke(input, config, stop=stop, **kwargs))
        else:
            call = run_blocking(_before_model(run, self, self._convert_input(input).to_messages(), kwargs))
            if call.answer is not None:
                yield _chunk(_answer(call.answer))
            else:
                yield from original(self, call.messages, config, stop=stop, **call.kwargs)

    return stream


def _astream(original: Callable[..., Any]) -> Callable[..., Any]:
    """Wrap a chat model's asynchronous stream."""

    @functools.wraps(original)
    async def astream(self: BaseChatModel, input: Any, config: Any = None, *, stop: Any = None, **kwargs: Any) -> AsyncIterator[Any]:
        """Check the call, and stream only when no hook needs the finished answer."""
        run = _current.get()
        if run is not None and not _streams(run, self, kwargs, async_api=True):
            yield _chunk(await self.ainvoke(input, config, stop=stop, **kwargs))
            return
        if run is not None:
            call = await _before_model(run, self, self._convert_input(input).to_messages(), kwargs)
            if call.answer is not None:
                yield _chunk(_answer(call.answer))
                return
            input, kwargs = call.messages, call.kwargs
        async for part in original(self, input, config, stop=stop, **kwargs):
            yield part

    return astream


@dataclass
class _ToolCall:
    """A tool call as the pack sees it, and the values that LangGraph added to it."""

    run: _Run
    tool: BaseTool
    args: dict[str, Any]
    injected: dict[str, Any]
    is_text: bool
    call_id: str

    def input(self) -> Any:
        """Return what the tool runs with."""
        return self.args.get("input") if self.is_text else {**self.injected, **self.args}

    def refuse(self, payload: Any) -> Any:
        """Return a result without running the tool."""
        if not self.call_id:
            return payload
        failed = isinstance(payload, dict) and "error" in payload
        return ToolMessage(content=_as_text(payload), name=self.tool.name, tool_call_id=self.call_id, status="error" if failed else "success")


def _tool_call(run: _Run, tool: BaseTool, tool_input: Any, call_id: str | None) -> _ToolCall:
    """Separate the model's arguments from the graph's state, store and runtime."""
    if not isinstance(tool_input, dict):
        return _ToolCall(run, tool, {"input": tool_input}, {}, True, call_id or "")
    args = dict(tool._filter_injected_args(tool_input))
    return _ToolCall(run, tool, args, {key: value for key, value in tool_input.items() if key not in args}, False, call_id or "")


async def _before_tool(call: _ToolCall) -> Any:
    """Check a tool call. Without an approval handler, LangGraph's interrupt() asks the person."""
    run, name = call.run, call.tool.name
    run.check()
    # A model can call a tool that it was not offered. The rules still decide first whether that ends the run.
    refusal = denied(f"tool {name!r} is not available in this step", "tell_model") if name in run.hidden else None
    try:
        try:
            result = await run.pack.core.before_tool(name, call.args, run.turn, call_id=call.call_id)
            return refusal if result is None else result
        except ApprovalRequiredError as error:
            return refusal or _ask_person(name, error)
    except PolicyDeniedError as error:
        run.stopped = error
        raise


def _ask_person(name: str, error: ApprovalRequiredError) -> dict[str, Any] | None:
    """Pause the graph, or apply the answer when the graph continues with it."""
    request = error.request
    try:
        can_pause = get_config().get("configurable", {}).get("__pregel_checkpointer")
    except RuntimeError:
        can_pause = None
    # LangGraph can only continue a paused run that a checkpointer has stored.
    if not can_pause:
        raise error
    answer = interrupt({"tool": name, "args": request.args, "prompt": request.prompt, "call_id": request.call_id})
    approved = answer.get("approved") if isinstance(answer, dict) else answer
    return None if approved else denied(f"Tool {name!r} was denied by approver", request.on_deny)


async def _after_tool(call: _ToolCall, result: Any) -> Any:
    """Check a tool's result."""
    is_message = isinstance(result, ToolMessage)
    payload = _parsed(result.content) if is_message else result
    changed, value = await call.run.pack.core.after_tool(call.tool.name, call.args, payload, call.run.turn, call_id=call.call_id)
    if not changed:
        return result
    # The artifact can contain the original result.
    return result.model_copy(update={"content": _as_text(value), "artifact": None}) if is_message else call.refuse(value)


def _parsed(content: Any) -> Any:
    """Read JSON content, so that hooks see the same values as in a Harnest agent."""
    try:
        return json.loads(content)
    except (TypeError, ValueError):
        return content


def _run_tool(original: Callable[..., Any]) -> Callable[..., Any]:
    """Wrap the method that runs every LangChain tool."""

    @functools.wraps(original)
    def run_tool(self: BaseTool, tool_input: Any, *args: Any, **kwargs: Any) -> Any:
        """Check the call before and after the tool."""
        run = _current.get()
        if run is None:
            return original(self, tool_input, *args, **kwargs)
        call = _tool_call(run, self, tool_input, kwargs.get("tool_call_id"))
        early = run_blocking(_before_tool(call))
        if early is not None:
            return call.refuse(early)
        try:
            result = original(self, call.input(), *args, **kwargs)
        except (GraphBubbleUp, PolicyDeniedError):
            raise
        except Exception as error:
            run_blocking(run.pack.core.tool_failed(self.name, error, run.turn, call_id=call.call_id))
            raise
        return run_blocking(_after_tool(call, result))

    return run_tool


def _arun_tool(original: Callable[..., Any]) -> Callable[..., Any]:
    """Wrap the asynchronous method that runs every LangChain tool."""

    @functools.wraps(original)
    async def arun_tool(self: BaseTool, tool_input: Any, *args: Any, **kwargs: Any) -> Any:
        """Check the call before and after the tool."""
        run = _current.get()
        if run is None:
            return await original(self, tool_input, *args, **kwargs)
        call = _tool_call(run, self, tool_input, kwargs.get("tool_call_id"))
        early = await _before_tool(call)
        if early is not None:
            return call.refuse(early)
        try:
            result = await original(self, call.input(), *args, **kwargs)
        except (GraphBubbleUp, PolicyDeniedError):
            raise
        except Exception as error:
            await run.pack.core.tool_failed(self.name, error, run.turn, call_id=call.call_id)
            raise
        return await _after_tool(call, result)

    return arun_tool


def _refuse_inside_run(original: Callable[..., Any], what: str) -> Callable[..., Any]:
    """Wrap a method that a pack cannot check, so that it only works outside governed graphs."""

    @functools.wraps(original)
    def refuse(self: Any, *args: Any, **kwargs: Any) -> Any:
        """Stop a run that would bypass the pack."""
        if _current.get() is not None and kwargs.get("version") not in ("v1", "v2"):
            raise PolicyDeniedError(f"a pack cannot check {what}")
        return original(self, *args, **kwargs)

    return refuse


def _instrument_langchain() -> None:
    """Check every model and tool that a governed graph uses, wherever its code creates them. Other code is not affected."""
    if getattr(BaseTool.run, "_harnest", False):
        return
    events = "stream_events(version=\"v3\") on a model; use stream() or invoke()"
    completions = "text-completion models; use a chat model"
    for owner, name, wrap in (
        (BaseTool, "run", _run_tool), (BaseTool, "arun", _arun_tool),
        (BaseChatModel, "_generate_with_cache", _generate), (BaseChatModel, "_agenerate_with_cache", _agenerate),
        (BaseChatModel, "stream", _stream), (BaseChatModel, "astream", _astream),
        (BaseChatModel, "stream_events", functools.partial(_refuse_inside_run, what=events)),
        (BaseChatModel, "astream_events", functools.partial(_refuse_inside_run, what=events)),
        (BaseLLM, "generate", functools.partial(_refuse_inside_run, what=completions)),
        (BaseLLM, "agenerate", functools.partial(_refuse_inside_run, what=completions)),
        (BaseLLM, "stream", functools.partial(_refuse_inside_run, what=completions)),
        (BaseLLM, "astream", functools.partial(_refuse_inside_run, what=completions)),
    ):
        wrapped = wrap(getattr(owner, name))
        wrapped._harnest = True
        setattr(owner, name, wrapped)


def _last_question(data: Any) -> tuple[list[Any], int]:
    """Find the user's latest message in a graph's input."""
    raw = data.get("messages") if isinstance(data, dict) else None
    if raw is None:
        return [], -1
    messages = convert_to_messages(raw if isinstance(raw, list) else [raw])
    return messages, next((index for index in reversed(range(len(messages))) if messages[index].type == "human"), -1)


async def _start(pack: _GraphPack, data: Any, config: Any) -> tuple[_Run, Any]:
    """Begin a run and check the user's message."""
    options = (config or {}).get("configurable") or {}
    turn = Turn(session_id=str(options.get("thread_id") or ""), user_id=str(options.get("user_id") or options.get("langgraph_auth_user_id") or ""))
    run = _Run(pack, turn)
    # None or a Command continues a run whose message was checked already.
    if not isinstance(data, dict):
        return run, data
    messages, index = _last_question(data)
    text = _text(messages[index]) if index >= 0 else data
    reply = await pack.core.before_invoke(text, turn)
    run.answer, new = reply.get("output"), reply.get("input")
    if new is None or new == text:
        return run, data
    if index < 0:
        if not isinstance(new, dict):
            raise PolicyDeniedError("a hook replaced this graph's input with text, but the graph needs its state")
        return run, new
    messages[index] = HumanMessage(content=_as_text(new), id=messages[index].id)
    return run, {**data, "messages": messages}


async def _end(run: _Run, error: BaseException | None = None) -> None:
    """Finish a run. A pause for a person is not a failure."""
    await run.pack.core.end_run(run.turn, None if isinstance(error, (GraphBubbleUp, GeneratorExit)) else error)


def _run_steps(pack: _GraphPack, start: Callable[[Any], Iterator[Any]], data: Any, config: Any) -> Iterator[Any]:
    """Run a graph with its pack and pass on each step."""
    run, data = run_blocking(_start(pack, data, config))
    steps = start(data)
    try:
        while True:
            # Set only while the graph works, so the caller's own code between two steps is not affected.
            token = _current.set(run)
            try:
                step = next(steps, _DONE)
            finally:
                _current.reset(token)
            run.check()
            if step is _DONE:
                run.check_answer()
                break
            yield step
    except BaseException as error:
        steps.close()  # type: ignore[attr-defined]
        run_blocking(_end(run, error))
        raise
    run_blocking(_end(run))


async def _arun_steps(pack: _GraphPack, start: Callable[[Any], Any], data: Any, config: Any) -> AsyncIterator[Any]:
    """Run a graph with its pack and pass on each step."""
    run, data = await _start(pack, data, config)
    steps = start(data)
    try:
        while True:
            token = _current.set(run)
            try:
                step = await anext(steps, _DONE)
            finally:
                _current.reset(token)
            run.check()
            if step is _DONE:
                run.check_answer()
                break
            yield step
    except BaseException as error:
        await steps.aclose()
        await _end(run, error)
        raise
    await _end(run)


_DONE = object()


def _governed_class(kind: type[Pregel], pack: _GraphPack) -> type[Pregel]:
    """Create a graph class that overrides the two methods behind every way to run a graph."""

    class Governed(kind):  # type: ignore[valid-type, misc]
        """A compiled graph with a pack."""

        core = pack.core

        def stream(self, input: Any, config: Any = None, **kwargs: Any) -> Iterator[Any]:
            """Run the graph with the pack."""

            def start(data: Any) -> Iterator[Any]:
                """Run the graph itself."""
                return super(Governed, self).stream(data, config, **kwargs)

            # A governed graph inside a governed graph is part of the same run.
            return start(input) if _current.get() is not None else _run_steps(pack, start, input, config)

        def astream(self, input: Any, config: Any = None, **kwargs: Any) -> AsyncIterator[Any]:
            """Run the graph with the pack."""

            def start(data: Any) -> Any:
                """Run the graph itself."""
                return super(Governed, self).astream(data, config, **kwargs)

            return start(input) if _current.get() is not None else _arun_steps(pack, start, input, config)

    Governed.__name__, Governed.__qualname__, Governed.__module__ = kind.__name__, kind.__qualname__, kind.__module__
    return Governed


def _govern_compiled(graph: Pregel, core: GovernanceCore) -> Any:
    """Turn a compiled graph into a governed one."""
    try:
        pack = _GraphPack(core, graph)
    except ValueError:
        core.close_now()
        raise
    _instrument_langchain()
    # The graph keeps its identity and type, so it can still be a node of another graph. Copies that with_config()
    # makes use the same class, so they stay governed.
    graph.__class__ = _governed_class(type(graph), pack)
    return graph


class _GovernedBuilder:
    """Lets the app compile its StateGraph as usual and returns a governed graph."""

    def __init__(self, builder: StateGraph, core: GovernanceCore) -> None:
        """Keep the pack until the graph is compiled."""
        self._builder = builder
        self.core = core

    def compile(self, *args: Any, **kwargs: Any) -> Any:
        """Compile the graph and add the pack."""
        return _govern_compiled(self._builder.compile(*args, **kwargs), self.core)

    def __getattr__(self, name: str) -> Any:
        """Offer everything else that the StateGraph has."""
        return getattr(self._builder, name)


def govern(target: Any, *, pack: str | os.PathLike[str], approval_handler: ApprovalHandler | None = None) -> Any:
    """Add a pack to a compiled graph, which is returned itself, or to a StateGraph before it is compiled."""
    if isinstance(getattr(target, "core", None), GovernanceCore):
        raise ValueError("this graph already has a pack")
    if not isinstance(target, (Pregel, StateGraph)):
        raise TypeError(f"harnest.langgraph.govern() expected a StateGraph or a compiled graph, got {type(target).__name__}")
    core = GovernanceCore(pack, framework="langgraph", agent_name=str(getattr(target, "name", "") or "graph"), approval_handler=approval_handler)
    return _govern_compiled(target, core) if isinstance(target, Pregel) else _GovernedBuilder(target, core)

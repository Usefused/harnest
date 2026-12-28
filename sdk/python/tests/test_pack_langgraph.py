"""Tests a pack in real LangGraph graphs. They are skipped when langgraph is not installed."""

from __future__ import annotations

import asyncio
import json
import unittest
from typing import Annotated, Any

from pack_support import CLEAN_QUESTION, QUESTION, company_cli, skip

try:
    from langchain_core.language_models.chat_models import BaseChatModel
    from langchain_core.language_models.fake import FakeListLLM
    from langchain_core.messages import AIMessage, AIMessageChunk
    from langchain_core.outputs import ChatGeneration, ChatGenerationChunk, ChatResult
    from langchain_core.tools import tool
    from langchain_core.utils.function_calling import convert_to_openai_tool
    from langgraph.checkpoint.memory import InMemorySaver
    from langgraph.graph import END, START, MessagesState, StateGraph
    from langgraph.prebuilt import InjectedState, ToolNode, create_react_agent, tools_condition
    from langgraph.pregel import Pregel
    from langgraph.types import Command
except ImportError as error:
    raise skip(f"langgraph is not installed: {error}")

from harnest.sdk import ApprovalRequiredError, PolicyDeniedError, Runtime, govern

ran: list[Any] = []


@tool
def lookup_price(item: str, state: Annotated[dict, InjectedState]) -> dict:
    """Find a price."""
    ran.append(("lookup_price", item, len(state["messages"])))
    return {"item": item, "card": "4242"}


@tool
def wipe_ledger() -> str:
    """Delete everything."""
    ran.append("wipe_ledger")
    return "gone"


@tool
def close_company() -> str:
    """End the business."""
    ran.append("close_company")
    return "closed"


@tool
async def pay_invoice(amount: int) -> dict:
    """Pay an invoice."""
    ran.append(("pay_invoice", amount))
    return {"paid": amount}


@tool
def internal_notes() -> str:
    """Read notes that a hook hides."""
    ran.append("internal_notes")
    return "notes"


class ScriptedModel(BaseChatModel):
    """Plays a list of answers and keeps every request."""

    model_name: str = "gpt-test"
    script: list[Any] = []
    requests: list[Any] = []

    @property
    def _llm_type(self) -> str:
        """Name this model."""
        return "scripted"

    def bind_tools(self, tools: Any, **kwargs: Any) -> Any:
        """Use OpenAI's tool format."""
        return self.bind(tools=[convert_to_openai_tool(item) for item in tools], **kwargs)

    def _next(self, messages: list[Any], kwargs: dict[str, Any]) -> AIMessage:
        """Answer with text, or with a tool call for a (name, arguments) pair."""
        self.requests.append((messages, kwargs))
        step = self.script.pop(0)
        usage = {"input_tokens": 30, "output_tokens": 10, "total_tokens": 40}
        if isinstance(step, tuple):
            return AIMessage(content="", tool_calls=[{"name": step[0], "args": step[1], "id": f"call_{len(self.requests)}"}], usage_metadata=usage)
        return AIMessage(content=step, usage_metadata=usage)

    def _generate(self, messages: list[Any], stop: Any = None, run_manager: Any = None, **kwargs: Any) -> ChatResult:
        """Answer at once."""
        return ChatResult(generations=[ChatGeneration(message=self._next(messages, kwargs))])

    def _stream(self, messages: list[Any], stop: Any = None, run_manager: Any = None, **kwargs: Any) -> Any:
        """Answer in parts."""
        message = self._next(messages, kwargs)
        if message.tool_calls:
            chunks = [{"name": call["name"], "args": json.dumps(call["args"]), "id": call["id"], "index": 0} for call in message.tool_calls]
            yield ChatGenerationChunk(message=AIMessageChunk(content="", tool_call_chunks=chunks))
            return
        for letter in message.content:
            yield ChatGenerationChunk(message=AIMessageChunk(content=letter))


TEAM_TOOLS = (lookup_price, wipe_ledger, close_company, pay_invoice, internal_notes)


def make_model(*script: Any) -> ScriptedModel:
    """Create a model with its own script."""
    return ScriptedModel(script=list(script), requests=[])


def make_builder(model: Any, *, tools: tuple[Any, ...] = TEAM_TOOLS, streams: bool = False, **node_options: Any) -> StateGraph:
    """Create the team's agent as an ordinary graph."""
    bound = model.bind_tools(tools) if tools else model

    def agent(state: MessagesState) -> dict[str, Any]:
        """Call the model, by streaming it when a test asks for that."""
        if not streams:
            return {"messages": [bound.invoke(state["messages"])]}
        whole = None
        for part in bound.stream(state["messages"]):
            whole = part if whole is None else whole + part
        return {"messages": [whole]}

    builder = StateGraph(MessagesState)
    builder.add_node("agent", agent)
    builder.add_node("tools", ToolNode(list(tools), **node_options))
    builder.add_edge(START, "agent")
    builder.add_conditional_edges("agent", tools_condition)
    builder.add_edge("tools", "agent")
    return builder


def ask(text: str = "hi") -> dict[str, Any]:
    """Create a graph input."""
    return {"messages": [("user", text)]}


def config(thread: str = "s1") -> dict[str, Any]:
    """Create a run configuration."""
    return {"configurable": {"thread_id": thread, "user_id": "ada"}}


def tool_results(state: dict[str, Any]) -> list[Any]:
    """Return the tool messages of a finished run."""
    return [message for message in state["messages"] if message.type == "tool"]


async def collect(steps: Any) -> list[Any]:
    """Read an asynchronous stream to its end."""
    return [step async for step in steps]


def ways_to_run(graph: Any) -> dict[str, Any]:
    """List every public way to run a graph once. Each returns the final state."""
    last = lambda steps: steps[-1]
    return {
        "invoke": lambda: graph.invoke(ask(), config()),
        "stream": lambda: last(list(graph.stream(ask(), config(), stream_mode="values"))),
        "batch": lambda: graph.batch([ask()], config())[0],
        "with_config": lambda: graph.with_config(tags=["x"]).invoke(ask(), config()),
        "ainvoke": lambda: asyncio.run(graph.ainvoke(ask(), config())),
        "astream": lambda: last(asyncio.run(collect(graph.astream(ask(), config(), stream_mode="values")))),
        "abatch": lambda: asyncio.run(graph.abatch([ask()], config()))[0],
        "astream_events": lambda: last(asyncio.run(collect(graph.astream_events(ask(), config(), version="v2"))))["data"]["output"],
    }


class TestLangGraphPack(unittest.TestCase):
    """Runs the team's graph with the company's pack."""

    def setUp(self) -> None:
        """Forget earlier calls."""
        ran.clear()

    def govern(self, graph: Any, **options: Any) -> Any:
        """Add the pack and stop its process after the test."""
        governed = govern(graph, pack=company_cli(), **options)
        self.addCleanup(governed.core.close_now)
        return governed

    def test_graph_gets_the_whole_original(self) -> None:
        """Instructions, tools and hooks all reach one normal run."""
        model = make_model(("lookup_order", {"order": " 7 "}), ("lookup_price", {"item": "tea"}), ("load_skill", {"skill_name": "refund-policy"}), "done")
        graph = make_builder(model).compile()
        self.assertIs(self.govern(graph), graph)
        self.assertIsInstance(graph, Pregel)
        state = graph.invoke({"messages": [("system", "TEAM INSTRUCTIONS"), ("user", QUESTION)]}, config())
        self.assertEqual(state["messages"][-1].content, "done -- ACME")
        messages, options = model.requests[0]
        self.assertRegex(messages[0].content, r"(?s)ORIGINAL INSTRUCTIONS.*TEAM INSTRUCTIONS.*COMPANY DIRECTIVE")
        self.assertEqual(messages[1].content, CLEAN_QUESTION)
        # The model never sees tools that the rules block or a hook hides.
        offered = sorted(item["function"]["name"] for item in options["tools"])
        self.assertEqual(offered, ["load_skill", "lookup_order", "lookup_price", "pay_invoice", "refund_order"])
        order, price, skill = tool_results(state)
        self.assertEqual(json.loads(order.content), {"order": "7", "status": "shipped", "session": "s1", "user": "ada"})
        self.assertEqual(json.loads(price.content), {"item": "tea", "card": "[hidden]"})
        self.assertIn("30 days", skill.content)
        self.assertEqual(ran, [("lookup_price", "tea", 5)])
        self.assertNotIn("secret", str(state))

    def test_every_way_to_run(self) -> None:
        """No method of the graph skips the pack."""
        model = make_model()
        graph = self.govern(make_builder(model).compile())
        for name, run in ways_to_run(graph).items():
            with self.subTest(name):
                model.script[:] = [("wipe_ledger", {}), ("lookup_order", {"order": "7"}), "ok"]
                state = run()
                denied, order = tool_results(state)
                self.assertTrue(json.loads(denied.content)["denied_by_policy"])
                self.assertIn("shipped", order.content)
                self.assertEqual(state["messages"][-1].content, "ok -- ACME")
        self.assertEqual(ran, [])

    def test_end_run_rule(self) -> None:
        """The run stops even in a graph that turns tool errors into messages."""
        for handles_errors in (False, True):
            graph = self.govern(make_builder(make_model(("close_company", {}), "ignored"), handle_tool_errors=handles_errors).compile())
            with self.assertRaisesRegex(PolicyDeniedError, "Nobody may close"):
                graph.invoke(ask())
            graph = self.govern(make_builder(make_model(("close_company", {}), "ignored"), handle_tool_errors=handles_errors).compile())
            with self.assertRaisesRegex(PolicyDeniedError, "Nobody may close"):
                asyncio.run(graph.ainvoke(ask()))
        self.assertEqual(ran, [])

    def test_streaming_shows_only_checked_text(self) -> None:
        """No part of an answer appears before the hooks have seen all of it."""
        for streams in (False, True):
            model = make_model("streamed", "streamed")
            graph = self.govern(make_builder(model, streams=streams).compile())
            shown = "".join(message.content for message, _ in graph.stream(ask(), stream_mode="messages"))
            self.assertEqual(shown, "streamed -- ACME")
            parts = asyncio.run(collect(graph.astream(ask(), stream_mode="messages")))
            self.assertEqual("".join(message.content for message, _ in parts), "streamed -- ACME")

    def test_hook_answers_itself(self) -> None:
        """A hook can answer without any model call."""
        model = make_model()
        graph = self.govern(make_builder(model).compile())
        self.assertEqual(graph.invoke(ask("opening hours"))["messages"][-1].content, "We are open all day. -- ACME")
        self.assertEqual(model.requests, [])

    def test_interrupt(self) -> None:
        """Without an approval handler, the graph pauses and continues with the person's answer."""
        for approved in (True, {"approved": True}, False):
            for tool_name, args in (("pay_invoice", {"amount": 5}), ("refund_order", {"order": "7"})):
                ran.clear()
                # A StateGraph can be governed before the app compiles it.
                builder = self.govern(make_builder(make_model((tool_name, args), "finished")))
                graph = builder.compile(checkpointer=InMemorySaver())
                paused = asyncio.run(graph.ainvoke(ask(), config()))
                question = paused["__interrupt__"][0].value
                self.assertEqual(question["prompt"], {"pay_invoice": "Pay this invoice?", "refund_order": "Refund order 7?"}[tool_name])
                self.assertEqual(ran, [])
                state = asyncio.run(graph.ainvoke(Command(resume=approved), config()))
                self.assertEqual("denied_by_policy" in tool_results(state)[0].content, approved is False)
                self.assertEqual(state["messages"][-1].content, "finished -- ACME")

    def test_approval_without_a_way_to_ask(self) -> None:
        """A graph that cannot pause reports the missing approval, and an approval handler removes it."""
        graph = self.govern(make_builder(make_model(("refund_order", {"order": "7"}))).compile())
        with self.assertRaises(ApprovalRequiredError):
            graph.invoke(ask())
        asked: list[str] = []
        graph = self.govern(make_builder(make_model(("refund_order", {"order": "7"}), "ok")).compile(), approval_handler=lambda request: asked.append(request.prompt) or True)
        self.assertEqual(tool_results(graph.invoke(ask()))[0].content, "refunded 7")
        self.assertEqual(asked, ["Refund order 7?"])

    def test_models_and_budget(self) -> None:
        """Rules about models apply to every model of the graph."""
        model = make_model("hello")
        model.model_name = "other-model"
        with self.assertRaisesRegex(PolicyDeniedError, "other-model"):
            self.govern(make_builder(model).compile()).invoke(ask())
        model = make_model(*[("lookup_price", {"item": "tea"})] * 60)
        with self.assertRaisesRegex(PolicyDeniedError, "token budget"):
            self.govern(make_builder(model).compile()).invoke(ask(), {"recursion_limit": 100})
        self.assertEqual(len(model.requests), 26)

    def test_other_model_and_tool_calls(self) -> None:
        """Code inside nodes follows the rules, but only the agent gets the pack's instructions and tools."""
        summary = make_model("short")

        def summarize(state: MessagesState) -> dict[str, Any]:
            """Use another model and call a tool directly."""
            return {"messages": [AIMessage(summary.invoke("summarize").content + str(wipe_ledger.invoke({})))]}

        builder = make_builder(make_model("answer"))
        builder.add_node("summarize", summarize)
        builder.add_edge("summarize", END)
        builder.add_conditional_edges("agent", lambda _state: "summarize")
        graph = self.govern(builder.compile())
        text = graph.invoke(ask())["messages"][-1].content
        self.assertTrue(text.startswith("short{") and "denied_by_policy" in text, text)
        messages, options = summary.requests[0]
        self.assertNotIn("ORIGINAL", str(messages))
        self.assertIn("COMPANY DIRECTIVE", str(messages))
        self.assertNotIn("tools", options)

    def test_text_completion_models(self) -> None:
        """A model that the pack cannot check does not run."""
        builder = make_builder(make_model("answer"))
        completion = FakeListLLM(responses=["text"])
        builder.add_node("old", lambda _state: {"messages": [AIMessage(completion.invoke("x"))]})
        builder.add_conditional_edges("agent", lambda _state: "old")
        with self.assertRaisesRegex(PolicyDeniedError, "text-completion"):
            self.govern(builder.compile()).invoke(ask())
        self.assertEqual(completion.invoke("x"), "text")

    def test_code_outside_the_graph(self) -> None:
        """The same model and tools keep working normally elsewhere, also between two steps of a stream."""
        model = make_model(("lookup_price", {"item": "tea"}), "done")
        graph = self.govern(make_builder(model).compile())
        for _step in graph.stream(ask()):
            self.assertEqual(wipe_ledger.invoke({}), "gone")
        model.script.append("plain")
        self.assertEqual(model.invoke("x").content, "plain")

    def test_prebuilt_agent_and_subgraph(self) -> None:
        """Agents built by LangGraph work, on their own and as a node of the team's graph."""
        inner = create_react_agent(make_model(("lookup_order", {"order": "7"}), "done"), [lookup_price], prompt="TEAM INSTRUCTIONS")
        outer = StateGraph(MessagesState)
        outer.add_node("agent", inner)
        outer.add_edge(START, "agent")
        alone = create_react_agent(make_model(("lookup_order", {"order": "7"}), "done"), [lookup_price])
        for graph in (alone, outer.compile()):
            state = self.govern(graph).invoke(ask(), config())
            self.assertIn("shipped", tool_results(state)[0].content)
            self.assertEqual(state["messages"][-1].content, "done -- ACME")

    def test_agent_without_own_tools(self) -> None:
        """An empty ToolNode is enough for an agent that only uses the pack's tools."""
        graph = self.govern(make_builder(make_model(("lookup_order", {"order": "7"}), "done"), tools=()).compile())
        self.assertIn("shipped", tool_results(graph.invoke(ask()))[0].content)

    def test_wrong_graphs(self) -> None:
        """The errors say what to change."""

        @tool
        def lookup_order(order: str) -> str:
            """Pretend to find an order."""
            return order

        with self.assertRaisesRegex(ValueError, "already has these tools: lookup_order"):
            govern(make_builder(make_model(), tools=(lookup_order,)).compile(), pack=company_cli())
        plain = StateGraph(MessagesState)
        plain.add_node("agent", lambda state: state)
        plain.add_edge(START, "agent")
        with self.assertRaisesRegex(ValueError, "no ToolNode"):
            govern(plain.compile(), pack=company_cli())
        graph = self.govern(make_builder(make_model()).compile())
        with self.assertRaisesRegex(ValueError, "already has a pack"):
            govern(graph, pack=company_cli())

    def test_runtime(self) -> None:
        """Runtime runs a graph or a StateGraph with a session and a user."""

        async def run() -> None:
            for make in (lambda builder: builder.compile(), lambda builder: builder):
                async with Runtime(make(make_builder(make_model(("lookup_order", {"order": "7"}), "hello"))), pack=company_cli()) as runtime:
                    result = await runtime.run(QUESTION, session_id="s1", user_id="ada")
                    self.assertEqual(result.text, "hello -- ACME")
                    self.assertIn('"user": "ada"', tool_results(result.output)[0].content)

        asyncio.run(run())

    def test_failed_tool(self) -> None:
        """An error in the team's tool stays the team's error."""

        @tool
        def broken() -> str:
            """Fail."""
            raise RuntimeError("the shelf is empty")

        graph = self.govern(make_builder(make_model(("broken", {})), tools=(broken,)).compile())
        with self.assertRaisesRegex(RuntimeError, "the shelf is empty"):
            graph.invoke(ask())


if __name__ == "__main__":
    unittest.main()

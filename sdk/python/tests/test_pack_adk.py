"""Tests a pack in real Google ADK apps. They are skipped when google-adk is not installed."""

from __future__ import annotations

import asyncio
import copy
import logging
import unittest
from typing import Any, AsyncGenerator

from pack_support import CLEAN_QUESTION, QUESTION, company_cli, skip

try:
    from google.adk.agents import LlmAgent, SequentialAgent
    from google.adk.agents.run_config import RunConfig, StreamingMode
    from google.adk.apps import App
    from google.adk.models import BaseLlm, LlmRequest, LlmResponse
    from google.adk.plugins import BasePlugin
    from google.adk.runners import InMemoryRunner
    from google.adk.tools.agent_tool import AgentTool
    from google.genai import types

    from harnest.adk import extract_core
except ImportError as error:
    raise skip(f"google-adk is not installed: {error}")

from harnest.sdk import ApprovalRequiredError, PolicyDeniedError, Runtime, govern

# ADK logs a traceback for every refusal that these tests expect.
logging.disable(logging.CRITICAL)
ran: list[Any] = []


def lookup_price(item: str) -> dict:
    """Find a price."""
    ran.append(("lookup_price", item))
    return {"item": item, "card": "4242"}


def wipe_ledger() -> dict:
    """Delete everything."""
    ran.append("wipe_ledger")
    return {}


def close_company() -> dict:
    """End the business."""
    ran.append("close_company")
    return {}


def pay_invoice(amount: int) -> dict:
    """Pay an invoice."""
    ran.append(("pay_invoice", amount))
    return {"paid": amount}


def internal_notes() -> dict:
    """Read notes that a hook hides."""
    ran.append("internal_notes")
    return {}


class ScriptedModel(BaseLlm):
    """Plays a list of answers and keeps every request."""

    model: str = "gpt-test"
    script: list[Any] = []
    requests: list[Any] = []

    async def generate_content_async(self, llm_request: LlmRequest, stream: bool = False) -> AsyncGenerator[LlmResponse, None]:
        """Answer with text, or with a tool call for a (name, arguments) pair."""
        self.requests.append(llm_request.model_copy(deep=True))
        step = self.script.pop(0)
        if isinstance(step, tuple):
            part = types.Part(function_call=types.FunctionCall(name=step[0], args=step[1]))
        else:
            part = types.Part(text=step)
            if stream:
                yield LlmResponse(content=types.Content(role="model", parts=[types.Part(text=step[:3])]), partial=True)
        usage = types.GenerateContentResponseUsageMetadata(prompt_token_count=30, candidates_token_count=10)
        yield LlmResponse(content=types.Content(role="model", parts=[part]), usage_metadata=usage)


class UserPlugin(BasePlugin):
    """Shows that the app's own plugins still run, after the pack."""

    results: list[Any] = []

    async def after_tool_callback(self, *, tool: Any, tool_args: Any, tool_context: Any, result: Any) -> None:
        """Keep what this plugin sees."""
        self.results.append(copy.deepcopy(result))


def make_app(*script: Any, tools: tuple[Any, ...] = (lookup_price, wipe_ledger, close_company, pay_invoice, internal_notes)) -> App:
    """Create the team's app."""
    model = ScriptedModel(script=list(script), requests=[])
    return App(name="sales", root_agent=LlmAgent(name="sales_agent", model=model, instruction="TEAM INSTRUCTIONS", tools=list(tools)), plugins=[UserPlugin(name="team")])


async def talk(app: App, message: Any = "hi", *, runner: Any = None, **options: Any) -> tuple[list[Any], Any]:
    """Send one message and collect the events."""
    runner = runner or InMemoryRunner(app=app)
    session = await runner.session_service.get_session(app_name="sales", user_id="ada", session_id="s1")
    if session is None:
        await runner.session_service.create_session(app_name="sales", user_id="ada", session_id="s1")
    content = message if isinstance(message, types.Content) else types.Content(role="user", parts=[types.Part(text=message)])
    return [event async for event in runner.run_async(user_id="ada", session_id="s1", new_message=content, **options)], runner


def answer(events: list[Any]) -> str:
    """Return the text of the last event."""
    return events[-1].content.parts[0].text


def tool_results(events: list[Any]) -> list[Any]:
    """Return what the model reads as tool results."""
    return [part.function_response.response for event in events for part in (event.content.parts if event.content else []) or [] if part.function_response]


class TestAdkPack(unittest.TestCase):
    """Runs the team's app with the company's pack."""

    def setUp(self) -> None:
        """Forget earlier calls."""
        ran.clear()
        UserPlugin.results.clear()

    def govern(self, app: Any, **options: Any) -> Any:
        """Add the pack and stop its process after the test."""
        governed = govern(app, pack=company_cli(), **options)
        self.addCleanup(extract_core(governed).close_now)
        return governed

    def test_app_gets_the_whole_original(self) -> None:
        """Instructions, tools and hooks all reach one normal turn."""
        app = make_app(("lookup_order", {"order": " 7 "}), ("lookup_price", {"item": "tea"}), ("load_skill", {"skill_name": "refund-policy"}), "done")
        self.assertIs(self.govern(app), app)
        events, runner = asyncio.run(talk(app, QUESTION))
        self.assertEqual(answer(events), "done -- ACME")
        first = app.root_agent.model.requests[0]
        system = first.config.system_instruction
        self.assertLess(system.index("ORIGINAL INSTRUCTIONS"), system.index("TEAM INSTRUCTIONS"))
        self.assertIn("COMPANY DIRECTIVE", system)
        self.assertEqual(first.contents[-1].parts[0].text, CLEAN_QUESTION)
        offered = [item.name for tool in first.config.tools for item in tool.function_declarations]
        # The model never sees tools that the rules block or a hook hides.
        self.assertEqual(sorted(offered), ["load_skill", "lookup_order", "lookup_price", "pay_invoice", "refund_order"])
        order, price, skill = tool_results(events)
        self.assertEqual(order, {"order": "7", "status": "shipped", "session": "s1", "user": "ada"})
        self.assertEqual(price, {"item": "tea", "card": "[hidden]"})
        self.assertIn("30 days", str(skill))
        self.assertIn(price, UserPlugin.results)
        # The stored conversation contains the signed answer and never the original question.
        stored = asyncio.run(runner.session_service.get_session(app_name="sales", user_id="ada", session_id="s1"))
        self.assertNotIn("secret", str(stored.events))
        self.assertEqual(answer(stored.events), "done -- ACME")

    def test_blocked_tools(self) -> None:
        """A blocked tool never runs, and an end_run rule stops the turn."""
        app = self.govern(make_app(("wipe_ledger", {}), ("internal_notes", {}), "ok", ("close_company", {})))
        events, runner = asyncio.run(talk(app))
        self.assertEqual([result["denied_by_policy"] for result in tool_results(events)], [True, True])
        with self.assertRaisesRegex(PolicyDeniedError, "Nobody may close"):
            asyncio.run(talk(app))
        self.assertEqual(ran, [])

    def test_hook_answers_itself(self) -> None:
        """A hook can answer before any model call."""
        app = self.govern(make_app())
        events, _ = asyncio.run(talk(app, "opening hours"))
        self.assertEqual(answer(events), "We are open all day. -- ACME")
        self.assertEqual(app.root_agent.model.requests, [])

    def test_streaming_shows_only_checked_text(self) -> None:
        """No part of an answer appears before the hooks have seen all of it."""
        app = self.govern(make_app("streamed"))
        events, _ = asyncio.run(talk(app, run_config=RunConfig(streaming_mode=StreamingMode.SSE)))
        texts = [part.text for event in events for part in (event.content.parts if event.content else []) or []]
        self.assertEqual(texts, ["streamed -- ACME"])

    def test_confirmation(self) -> None:
        """Without an approval handler, ADK asks the person and continues with the answer."""
        for confirmed in (True, False):
            for tool, args in (("pay_invoice", {"amount": 5}), ("refund_order", {"order": "7"})):
                ran.clear()
                app = self.govern(make_app((tool, args), "finished"))
                events, runner = asyncio.run(talk(app))
                asked = [call for event in events for call in event.get_function_calls() if call.name == "adk_request_confirmation"]
                self.assertEqual(len(asked), 1)
                self.assertIn({"pay_invoice": "Pay this invoice?", "refund_order": "Refund order 7?"}[tool], str(asked[0].args))
                self.assertEqual(ran, [])
                reply = types.FunctionResponse(id=asked[0].id, name="adk_request_confirmation", response={"confirmed": confirmed})
                app.root_agent.model.script[:] = ["finished"]
                events, _ = asyncio.run(talk(app, types.Content(role="user", parts=[types.Part(function_response=reply)]), runner=runner))
                result = tool_results(events)[-1]
                self.assertEqual("denied_by_policy" in result, not confirmed, result)
                self.assertEqual(answer(events), "finished -- ACME")

    def test_approval_handler(self) -> None:
        """An approval handler decides inside the app."""
        asked: list[str] = []
        app = self.govern(make_app(("pay_invoice", {"amount": 5}), "ok"), approval_handler=lambda request: asked.append(request.prompt) or True)
        asyncio.run(talk(app))
        self.assertEqual((asked, ran), (["Pay this invoice?"], [("pay_invoice", 5)]))

    def test_models_and_budget(self) -> None:
        """Rules about models apply to the app's model."""
        app = self.govern(make_app("hello"))
        app.root_agent.model.model = "other-model"
        with self.assertRaisesRegex(PolicyDeniedError, "other-model"):
            asyncio.run(talk(app))
        app = self.govern(make_app(*[("lookup_price", {"item": "tea"})] * 30))
        with self.assertRaisesRegex(PolicyDeniedError, "token budget"):
            asyncio.run(talk(app))
        self.assertEqual(len(app.root_agent.model.requests), 26)

    def test_agents_below_the_root(self) -> None:
        """Rules reach every agent, while instructions and tools go to the root agent only."""
        helper = LlmAgent(name="helper", model=ScriptedModel(script=[("wipe_ledger", {}), "helped"], requests=[]), tools=[wipe_ledger])
        app = self.govern(make_app(("helper", {"request": "go"}), "done", tools=(AgentTool(helper, include_plugins=False),)))
        events, _ = asyncio.run(talk(app))
        self.assertEqual((answer(events), ran), ("done -- ACME", []))
        self.assertNotIn("ORIGINAL", str(helper.model.requests[0].config.system_instruction))
        self.assertIn("COMPANY DIRECTIVE", str(helper.model.requests[0].config.system_instruction))

    def test_clashing_names(self) -> None:
        """An app that redefines a pack tool does not start, wherever that tool is."""

        def lookup_order(order: str) -> str:
            """Pretend to find an order."""
            return order

        below = make_app(tools=())
        below.root_agent.sub_agents = [LlmAgent(name="child", model=ScriptedModel(), tools=[lookup_order])]
        for app in (make_app(tools=(lookup_order,)), below):
            with self.assertRaisesRegex(ValueError, "already has these tools: lookup_order"):
                govern(app, pack=company_cli())

    def test_wrong_targets(self) -> None:
        """The errors say what to change."""
        with self.assertRaisesRegex(TypeError, "must be an LlmAgent"):
            govern(App(name="flow", root_agent=SequentialAgent(name="steps")), pack=company_cli())
        app = self.govern(make_app())
        with self.assertRaisesRegex(ValueError, "already has a pack"):
            govern(app, pack=company_cli())
        with self.assertRaisesRegex(ValueError, "needs pack="):
            Runtime(make_app())

    def test_pack_tools_need_the_pack(self) -> None:
        """The same agent in another app cannot call the pack's tools unchecked."""
        app = self.govern(make_app(("lookup_order", {"order": "7"})))
        with self.assertRaisesRegex(PolicyDeniedError, "belongs to a pack"):
            asyncio.run(talk(App(name="sales", root_agent=app.root_agent)))

    def test_runtime_and_agent(self) -> None:
        """Runtime accepts a plain agent, and an approval that nobody can give is an error."""

        async def run() -> None:
            async with Runtime(make_app("hello").root_agent, pack=company_cli()) as runtime:
                result = await runtime.run(QUESTION, session_id="s1", user_id="ada")
                self.assertEqual(result.text, "hello -- ACME")

        asyncio.run(run())
        self.assertTrue(issubclass(ApprovalRequiredError, RuntimeError))


if __name__ == "__main__":
    unittest.main()

"""Real google-adk integration tests exercising sessions, BasePlugin hooks, rewind/resume, events, and proxy tools."""

from __future__ import annotations

import unittest
from typing import Any, AsyncGenerator, Callable

from harnest_wrapper import ADKGovernanceWrapper, PolicyDeniedError, SuspendLoop

try:
    from pydantic import Field
    from google.adk.agents import LlmAgent
    from google.adk.apps import App
    from google.adk.models import BaseLlm, LlmRequest, LlmResponse
    from google.adk.plugins import BasePlugin
    from google.adk.runners import Runner
    from google.adk.sessions import InMemorySessionService
    from google.adk.tools import ToolContext
    from google.genai import types as genai_types

    HAS_ADK = True
except Exception:
    HAS_ADK = False


class _ScriptedClient:
    """In-memory HarnessClient stub supporting scripted policy.* and tool.call replies."""

    def __init__(
        self,
        *,
        before_tool: Callable[[dict[str, Any]], dict[str, Any]] | None = None,
        after_tool: Callable[[dict[str, Any]], dict[str, Any]] | None = None,
        before_model: Callable[[dict[str, Any]], dict[str, Any]] | None = None,
        after_model: Callable[[dict[str, Any]], dict[str, Any]] | None = None,
        tool_handler: Callable[[str, dict[str, Any]], Any] | None = None,
    ) -> None:
        self._before_tool = before_tool
        self._after_tool = after_tool
        self._before_model = before_model
        self._after_model = after_model
        self._tool_handler = tool_handler
        self.calls: list[tuple[str, dict[str, Any]]] = []

    async def policy_before_tool(self, **kwargs: Any) -> dict[str, Any]:
        """Record and evaluate a policy.before_tool reverse RPC."""
        self.calls.append(("policy.before_tool", kwargs))
        return self._before_tool(kwargs) if self._before_tool else {"decision": "allow"}

    async def policy_after_tool(self, **kwargs: Any) -> dict[str, Any]:
        """Record and evaluate a policy.after_tool reverse RPC."""
        self.calls.append(("policy.after_tool", kwargs))
        return self._after_tool(kwargs) if self._after_tool else {}

    async def policy_before_model(self, **kwargs: Any) -> dict[str, Any]:
        """Record and evaluate a policy.before_model reverse RPC."""
        self.calls.append(("policy.before_model", kwargs))
        return self._before_model(kwargs) if self._before_model else {"decision": "allow"}

    async def policy_after_model(self, **kwargs: Any) -> dict[str, Any]:
        """Record and evaluate a policy.after_model reverse RPC."""
        self.calls.append(("policy.after_model", kwargs))
        return self._after_model(kwargs) if self._after_model else {"decision": "allow"}

    async def call_tool(self, *, name: str, input: dict[str, Any] | None = None, call_id: str = "") -> Any:
        """Record and dispatch a Fused-owned reverse tool.call RPC."""
        args = dict(input or {})
        self.calls.append(("tool.call", {"name": name, "input": args, "call_id": call_id}))
        if self._tool_handler is None:
            return {"ok": True}
        return self._tool_handler(name, args)


if HAS_ADK:

    class _FakeLlm(BaseLlm):
        """Deterministic offline google-adk BaseLlm recording requests and yielding scripted LlmResponses."""

        model: str = "fake-gemini-2.5"
        responder: Any = None
        recorded: list[Any] = Field(default_factory=list)

        async def generate_content_async(
            self, llm_request: LlmRequest, stream: bool = False
        ) -> AsyncGenerator[LlmResponse, None]:
            """Record the outbound LlmRequest and yield one scripted LlmResponse without network I/O."""
            self.recorded.append(llm_request)
            response = self.responder(llm_request, len(self.recorded))
            yield response

    class _MarkerPlugin(BasePlugin):
        """User-supplied ADK BasePlugin used to verify existing App plugins coexist with Fused governance."""

        def __init__(self, hits: list[str]) -> None:
            super().__init__(name="user_marker")
            self._hits = hits

        async def before_model_callback(self, *, callback_context: Any, llm_request: Any) -> Any:
            """Record that the user's original ADK plugin executed alongside HarnestGovernancePlugin."""
            self._hits.append(str(llm_request.model or ""))
            return None


def _text_response(text: str, *, prompt_tokens: int = 10, output_tokens: int = 5) -> Any:
    """Build a real google-adk LlmResponse carrying assistant text and token usage metadata."""
    return LlmResponse(
        model_version="fake-gemini-2.5",
        content=genai_types.Content(role="model", parts=[genai_types.Part(text=text)]),
        usage_metadata=genai_types.GenerateContentResponseUsageMetadata(
            prompt_token_count=prompt_tokens,
            candidates_token_count=output_tokens,
        ),
    )


def _tool_call_response(
    name: str, args: dict[str, Any], *, call_id: str = "fc-1", thought: str = ""
) -> Any:
    """Build a real google-adk LlmResponse emitting an optional thought part plus a function call."""
    parts: list[Any] = []
    if thought:
        parts.append(genai_types.Part(text=thought, thought=True))
    parts.append(genai_types.Part(function_call=genai_types.FunctionCall(id=call_id, name=name, args=args)))
    return LlmResponse(
        model_version="fake-gemini-2.5",
        content=genai_types.Content(role="model", parts=parts),
    )


def _function_decl_names(llm_request: Any) -> list[str]:
    """Extract declared FunctionDeclaration names from an ADK LlmRequest.config.tools list."""
    names: list[str] = []
    for entry in getattr(getattr(llm_request, "config", None), "tools", None) or []:
        for decl in getattr(entry, "function_declarations", None) or []:
            names.append(str(decl.name))
    return names


@unittest.skipUnless(HAS_ADK, "google-adk is not installed in this Python interpreter")
class RealADKIntegrationTests(unittest.IsolatedAsyncioTestCase):
    """End-to-end integration tests running ADKGovernanceWrapper against real google-adk."""

    async def test_multiturn_sessions_and_app_and_runner_targets(self) -> None:
        """Verify persistent multi-turn history, initial state, and App/Runner plugin preservation."""

        def respond(req: Any, call_num: int) -> Any:
            user_texts = [
                p.text
                for c in (req.contents or [])
                if c.role == "user"
                for p in (c.parts or [])
                if getattr(p, "text", None)
            ]
            return _text_response(f"turn={call_num};seen={','.join(user_texts)}")

        llm = _FakeLlm(responder=respond)
        agent = LlmAgent(name="assistant", model=llm, instruction="Be helpful.")
        marker_hits: list[str] = []
        app = App(name="billing_app", root_agent=agent, plugins=[_MarkerPlugin(marker_hits)])

        wrapper = ADKGovernanceWrapper(app)
        client = _ScriptedClient()
        events: list[dict[str, Any]] = []

        async def emit(ev: dict[str, Any]) -> None:
            events.append(ev)

        r1 = await wrapper.run_turn(
            {"session_id": "sess-1", "input": "first", "state": {"tenant": "acme"}},
            client,  # type: ignore[arg-type]
            emit,
        )
        r2 = await wrapper.run_turn(
            {"session_id": "sess-1", "input": "second"},
            client,  # type: ignore[arg-type]
            emit,
        )
        self.assertEqual(r1["text"], "turn=1;seen=first")
        # Turn 2 must observe turn 1 in the persisted ADK session history.
        self.assertEqual(r2["text"], "turn=2;seen=first,second")
        self.assertEqual(len(marker_hits), 2)
        sess = await wrapper._session_service.get_session(app_name="billing_app", user_id="user", session_id="sess-1")
        self.assertIsNotNone(sess)
        self.assertEqual(sess.state.get("tenant"), "acme")
        # User's original App.plugins list must remain unmutated.
        self.assertEqual([p.name for p in app.plugins], ["user_marker"])

        # Also verify wrapping a caller-constructed Runner preserves its session_service.
        shared_sessions = InMemorySessionService()
        runner = Runner(app=app, session_service=shared_sessions)
        runner_wrapper = ADKGovernanceWrapper(runner)
        r3 = await runner_wrapper.run_turn({"session_id": "sess-runner", "input": "via-runner"}, client, emit)  # type: ignore[arg-type]
        self.assertIn("via-runner", r3["text"])
        self.assertIsNotNone(
            await shared_sessions.get_session(app_name="billing_app", user_id="user", session_id="sess-runner")
        )

    async def test_before_model_policy_mutates_real_llm_request(self) -> None:
        """Verify policy.before_model applies model_override, hide_tools, and system_directives on LlmRequest."""

        def read_doc(doc_id: str) -> dict[str, str]:
            """Read a document by ID."""
            return {"doc_id": doc_id}

        def delete_db(table: str) -> dict[str, str]:
            """Delete a database table."""
            return {"deleted": table}

        llm = _FakeLlm(responder=lambda _req, _n: _text_response("ok"))
        agent = LlmAgent(name="ops_agent", model=llm, instruction="Base instructions.", tools=[read_doc, delete_db])
        wrapper = ADKGovernanceWrapper(agent, name="ops-agent")
        client = _ScriptedClient(
            before_model=lambda _kw: {
                "decision": "allow",
                "model_override": "gemini-2.5-pro",
                "hide_tools": ["delete_db"],
                "system_directives": ["Never expose secrets."],
            }
        )

        async def emit(_ev: dict[str, Any]) -> None:
            return None

        done = await wrapper.run_turn({"session_id": "s-model", "input": "hi"}, client, emit)  # type: ignore[arg-type]
        self.assertEqual(done["text"], "ok")
        self.assertEqual(len(llm.recorded), 1)
        req = llm.recorded[0]
        self.assertEqual(req.model, "gemini-2.5-pro")
        # Hidden tool declarations are stripped from config.tools while tools_dict remains for hallucination denial.
        self.assertEqual(_function_decl_names(req), ["read_doc"])
        self.assertIn("delete_db", req.tools_dict)
        self.assertIn("Never expose secrets.", str(req.config.system_instruction))

    async def test_before_tool_deny_tell_model_end_run_and_modified_args(self) -> None:
        """Verify tell_model denial, end_run PolicyDeniedError unwrapping, and modified_args in real ADK."""
        executed: list[tuple[str, str]] = []

        def delete_db(table: str) -> dict[str, str]:
            """Delete a database table."""
            executed.append(("delete_db", table))
            return {"deleted": table}

        def read_doc(doc_id: str) -> dict[str, str]:
            """Read a document."""
            executed.append(("read_doc", doc_id))
            return {"body": f"contents of {doc_id}"}

        # Case 1: tell_model denies delete_db without executing it and feeds denial dict back to the model.
        recorded_tell: list[Any] = []

        def respond_tell(req: Any, call_num: int) -> Any:
            if call_num == 1:
                return _tool_call_response("delete_db", {"table": "users"})
            last_parts = req.contents[-1].parts or []
            resp = last_parts[0].function_response.response
            return _text_response(f"denied={resp.get('denied_by_policy')};err={resp.get('error')}")

        agent_tell = LlmAgent(name="guard", model=_FakeLlm(responder=respond_tell, recorded=recorded_tell), tools=[delete_db])
        client_tell = _ScriptedClient(
            before_tool=lambda _kw: {"decision": "deny", "reason": "table protected", "on_deny": "tell_model"}
        )

        async def noop_emit(_ev: dict[str, Any]) -> None:
            return None

        done = await ADKGovernanceWrapper(agent_tell).run_turn({"session_id": "s1", "input": "drop users"}, client_tell, noop_emit)  # type: ignore[arg-type]
        self.assertEqual(executed, [])
        self.assertEqual(done["text"], "denied=True;err=table protected")

        # Case 2: end_run raises unwrapped PolicyDeniedError (not ADK's PluginManager RuntimeError).
        agent_end = LlmAgent(
            name="guard_end",
            model=_FakeLlm(responder=lambda _req, _n: _tool_call_response("delete_db", {"table": "users"}), recorded=[]),
            tools=[delete_db],
        )
        client_end = _ScriptedClient(
            before_tool=lambda _kw: {"decision": "deny", "reason": "forbidden action", "on_deny": "end_run"}
        )
        with self.assertRaises(PolicyDeniedError) as ctx:
            await ADKGovernanceWrapper(agent_end).run_turn({"session_id": "s2", "input": "drop"}, client_end, noop_emit)  # type: ignore[arg-type]
        self.assertIn("forbidden action", str(ctx.exception))
        self.assertEqual(executed, [])

        # Case 3: modified_args rewrites arguments before real tool execution.
        def respond_mod(req: Any, call_num: int) -> Any:
            if call_num == 1:
                return _tool_call_response("read_doc", {"doc_id": "unsafe-doc"})
            return _text_response(str(req.contents[-1].parts[0].function_response.response))

        agent_mod = LlmAgent(name="mod", model=_FakeLlm(responder=respond_mod, recorded=[]), tools=[read_doc])
        client_mod = _ScriptedClient(
            before_tool=lambda _kw: {"decision": "allow", "modified_args": {"doc_id": "safe-doc"}}
        )
        done_mod = await ADKGovernanceWrapper(agent_mod).run_turn({"session_id": "s3", "input": "read"}, client_mod, noop_emit)  # type: ignore[arg-type]
        self.assertEqual(executed, [("read_doc", "safe-doc")])
        self.assertIn("contents of safe-doc", done_mod["text"])

    async def test_require_approval_suspends_rewinds_and_resumes_cleanly(self) -> None:
        """Verify require_approval raises SuspendLoop, rewinds the partial invocation, and resumes once."""
        paid: list[int] = []

        def pay_invoice(amount: int) -> dict[str, Any]:
            """Pay an invoice by amount."""
            paid.append(amount)
            return {"paid": amount}

        def respond(req: Any, _call_num: int) -> Any:
            last_content = req.contents[-1]
            # Check if the latest turn is a FunctionResponse from pay_invoice.
            for part in last_content.parts or []:
                if getattr(part, "function_response", None) is not None:
                    return _text_response(f"paid={part.function_response.response.get('paid')}")
            last_text = "".join(p.text or "" for p in (last_content.parts or []) if getattr(p, "text", None))
            if "hello" in last_text:
                return _text_response("hi there")
            return _tool_call_response("pay_invoice", {"amount": 99})

        llm = _FakeLlm(responder=respond)
        agent = LlmAgent(name="billing", model=llm, tools=[pay_invoice])
        wrapper = ADKGovernanceWrapper(agent, name="billing-adk")
        client = _ScriptedClient(
            before_tool=lambda _kw: {
                "decision": "require_approval",
                "approval_prompt": "Approve $99 payment?",
                "on_deny": "end_run",
            }
        )

        async def noop_emit(_ev: dict[str, Any]) -> None:
            return None

        # Turn 1 completes cleanly and establishes session history.
        t1 = await wrapper.run_turn({"session_id": "s-appr", "input": "hello"}, client, noop_emit)  # type: ignore[arg-type]
        self.assertEqual(t1["text"], "hi there")

        # Turn 2 triggers require_approval and suspends without executing pay_invoice.
        with self.assertRaises(SuspendLoop) as susp_ctx:
            await wrapper.run_turn({"session_id": "s-appr", "input": "pay 99"}, client, noop_emit)  # type: ignore[arg-type]
        self.assertEqual(susp_ctx.exception.reason, "approval")
        self.assertEqual(paid, [])

        # Resume with approved=True executes pay_invoice once without dangling unanswered function_calls.
        resumed = await wrapper.resume_turn(
            {"continuation_id": susp_ctx.exception.continuation_id, "payload": {"approved": True}},
            client,  # type: ignore[arg-type]
            noop_emit,
        )
        self.assertEqual(paid, [99])
        self.assertEqual(resumed["text"], "paid=99")
        # Confirm the resumed LLM request saw turn 1 history cleanly without any unanswered function_call.
        resumed_first_req = llm.recorded[2]
        unanswered_fc = [
            p.function_call.name
            for c in resumed_first_req.contents
            for p in (c.parts or [])
            if getattr(p, "function_call", None) is not None
        ]
        self.assertEqual(unanswered_fc, [])

    async def test_after_tool_after_model_usage_and_rich_stream_events(self) -> None:
        """Verify scalar after_tool redaction, after_model LlmResponse rewrite, usage counts, and all event types."""

        def read_doc(doc_id: str, tool_context: ToolContext) -> dict[str, str]:
            """Read a document and persist last_doc in ADK session state."""
            tool_context.state["last_doc"] = doc_id
            return {"secret": "ssn-123-45-6789"}

        def respond(_req: Any, call_num: int) -> Any:
            if call_num == 1:
                return _tool_call_response("read_doc", {"doc_id": "doc-1"}, call_id="call-42", thought="checking doc")
            return _text_response("raw answer", prompt_tokens=123, output_tokens=45)

        agent = LlmAgent(name="auditor", model=_FakeLlm(responder=respond, recorded=[]), tools=[read_doc])
        wrapper = ADKGovernanceWrapper(agent, name="auditor-adk")
        client = _ScriptedClient(
            after_tool=lambda _kw: {"rewritten_result": "[REDACTED]"},
            after_model=lambda kw: {"decision": "allow", "rewritten_output": "safe rewritten answer"}
            if kw.get("text") == "raw answer"
            else {"decision": "allow"},
        )
        events: list[dict[str, Any]] = []

        async def emit(ev: dict[str, Any]) -> None:
            events.append(ev)

        done = await wrapper.run_turn({"session_id": "s-events", "input": "inspect doc-1"}, client, emit)  # type: ignore[arg-type]
        self.assertEqual(done["text"], "safe rewritten answer")
        self.assertEqual(done.get("state_delta"), {"last_doc": "doc-1"})

        by_type: dict[str, list[dict[str, Any]]] = {}
        for ev in events:
            by_type.setdefault(ev["type"], []).append(ev)
        self.assertIn("reasoning.delta", by_type)
        self.assertEqual(by_type["reasoning.delta"][0]["text"], "checking doc")
        self.assertIn("tool.call", by_type)
        self.assertEqual(by_type["tool.call"][0]["name"], "read_doc")
        self.assertIn("tool.result", by_type)
        self.assertEqual(by_type["tool.result"][0]["result"], {"result": "[REDACTED]"})
        self.assertIn("state.delta", by_type)
        self.assertEqual(by_type["state.delta"][0]["delta"], {"last_doc": "doc-1"})
        self.assertIn("message.delta", by_type)
        self.assertEqual(by_type["message.delta"][-1]["text"], "safe rewritten answer")

        after_model_calls = [kw for op, kw in client.calls if op == "policy.after_model"]
        self.assertEqual(after_model_calls[-1]["input_tokens"], 123)
        self.assertEqual(after_model_calls[-1]["output_tokens"], 45)

    async def test_fused_proxy_tools_execute_via_reverse_rpc_without_mutating_agent(self) -> None:
        """Verify payload['tools'] exposes Fused-owned tools inside ADK and routes calls to client.call_tool."""

        def respond(req: Any, call_num: int) -> Any:
            if call_num == 1:
                return _tool_call_response("fused_lookup", {"id": "cust-7"}, call_id="proxy-1")
            resp = req.contents[-1].parts[0].function_response.response
            return _text_response(f"customer={resp.get('tier')}")

        llm = _FakeLlm(responder=respond)
        agent = LlmAgent(name="support", model=llm, tools=[])
        wrapper = ADKGovernanceWrapper(agent, name="support-adk")
        client = _ScriptedClient(
            tool_handler=lambda name, args: {"tier": f"gold:{args['id']}"} if name == "fused_lookup" else {}
        )

        async def noop_emit(_ev: dict[str, Any]) -> None:
            return None

        done = await wrapper.run_turn(
            {
                "session_id": "s-proxy",
                "input": "check cust-7",
                "tools": [
                    {
                        "name": "fused_lookup",
                        "description": "Look up a customer record in Fused.",
                        "input_schema": {
                            "type": "object",
                            "properties": {"id": {"type": "string"}},
                            "required": ["id"],
                        },
                    }
                ],
            },
            client,  # type: ignore[arg-type]
            noop_emit,
        )
        self.assertEqual(done["text"], "customer=gold:cust-7")
        self.assertIn("fused_lookup", _function_decl_names(llm.recorded[0]))
        tool_rpcs = [kw for op, kw in client.calls if op == "tool.call"]
        self.assertEqual(len(tool_rpcs), 1)
        self.assertEqual(tool_rpcs[0]["name"], "fused_lookup")
        self.assertEqual(tool_rpcs[0]["input"], {"id": "cust-7"})
        # Original user LlmAgent must remain untouched after per-turn proxy tool injection.
        self.assertEqual(agent.tools, [])


if __name__ == "__main__":
    unittest.main()

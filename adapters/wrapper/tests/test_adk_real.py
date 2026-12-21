"""Real google-adk integration tests exercising sessions, BasePlugin hooks, rewind/resume, events, and proxy tools."""

from __future__ import annotations

import unittest
from typing import Any, AsyncGenerator, Callable

from harnest_wrapper import ADKGovernanceWrapper, PolicyDeniedError, SuspendLoop

try:
    from google.adk.agents import LlmAgent
    from google.adk.apps import App
    from google.adk.models import BaseLlm, LlmRequest, LlmResponse
    from google.adk.plugins import BasePlugin
    from google.adk.runners import Runner
    from google.adk.sessions import InMemorySessionService
    from google.adk.tools import ToolContext
    from google.genai import types as genai_types
    from pydantic import Field

    HAS_ADK = True
except Exception:
    # Allow test discovery to skip cleanly on interpreters without optional google-adk installed.
    HAS_ADK = False


async def _noop_emit(_ev: dict[str, Any]) -> None:
    """Discard stream events in tests that only inspect terminal turn results."""
    return None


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
        self._handlers = {
            "policy.before_tool": before_tool,
            "policy.after_tool": after_tool,
            "policy.before_model": before_model,
            "policy.after_model": after_model,
        }
        self._tool_handler = tool_handler
        self.calls: list[tuple[str, dict[str, Any]]] = []

    def _reply(self, op: str, default: dict[str, Any], kwargs: dict[str, Any]) -> dict[str, Any]:
        """Record an incoming policy.* call and invoke its scripted callback when configured."""
        self.calls.append((op, kwargs))
        fn = self._handlers.get(op)
        return fn(kwargs) if fn is not None else default

    async def policy_before_tool(self, **kwargs: Any) -> dict[str, Any]:
        """Evaluate scripted policy.before_tool reply."""
        return self._reply("policy.before_tool", {"decision": "allow"}, kwargs)

    async def policy_after_tool(self, **kwargs: Any) -> dict[str, Any]:
        """Evaluate scripted policy.after_tool reply."""
        return self._reply("policy.after_tool", {}, kwargs)

    async def policy_before_model(self, **kwargs: Any) -> dict[str, Any]:
        """Evaluate scripted policy.before_model reply."""
        return self._reply("policy.before_model", {"decision": "allow"}, kwargs)

    async def policy_after_model(self, **kwargs: Any) -> dict[str, Any]:
        """Evaluate scripted policy.after_model reply."""
        return self._reply("policy.after_model", {"decision": "allow"}, kwargs)

    async def call_tool(self, *, name: str, input: dict[str, Any] | None = None, call_id: str = "") -> Any:
        """Record and dispatch a Fused-owned reverse tool.call RPC."""
        args = dict(input or {})
        self.calls.append(("tool.call", {"name": name, "input": args, "call_id": call_id}))
        return self._tool_handler(name, args) if self._tool_handler else {"ok": True}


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
            yield self.responder(llm_request, len(self.recorded))

    class _MarkerPlugin(BasePlugin):
        """User-supplied ADK BasePlugin verifying existing App plugins coexist with Fused governance."""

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


def _tool_call_response(name: str, args: dict[str, Any], *, call_id: str = "fc-1", thought: str = "") -> Any:
    """Build a real google-adk LlmResponse emitting an optional thought part plus a function call."""
    parts = [genai_types.Part(text=thought, thought=True)] if thought else []
    parts.append(genai_types.Part(function_call=genai_types.FunctionCall(id=call_id, name=name, args=args)))
    return LlmResponse(model_version="fake-gemini-2.5", content=genai_types.Content(role="model", parts=parts))


def _function_decl_names(llm_request: Any) -> list[str]:
    """Extract declared FunctionDeclaration names from an ADK LlmRequest.config.tools list."""
    return [
        str(d.name)
        for entry in getattr(getattr(llm_request, "config", None), "tools", None) or []
        for d in getattr(entry, "function_declarations", None) or []
    ]


@unittest.skipUnless(HAS_ADK, "google-adk is not installed in this Python interpreter")
class RealADKIntegrationTests(unittest.IsolatedAsyncioTestCase):
    """End-to-end integration tests running ADKGovernanceWrapper against real google-adk."""

    async def test_multiturn_sessions_and_app_and_runner_targets(self) -> None:
        """Verify persistent multi-turn history, initial state, and App/Runner plugin preservation."""

        def respond(req: Any, call_num: int) -> Any:
            users = [
                p.text
                for c in (req.contents or [])
                if c.role == "user"
                for p in (c.parts or [])
                if getattr(p, "text", None)
            ]
            return _text_response(f"turn={call_num};seen={','.join(users)}")

        marker_hits: list[str] = []
        app = App(
            name="billing_app",
            root_agent=LlmAgent(name="assistant", model=_FakeLlm(responder=respond), instruction="Be helpful."),
            plugins=[_MarkerPlugin(marker_hits)],
        )
        wrapper = ADKGovernanceWrapper(app)
        client = _ScriptedClient()

        r1 = await wrapper.run_turn({"session_id": "s1", "input": "first", "state": {"tenant": "acme"}}, client, _noop_emit)  # type: ignore[arg-type]
        r2 = await wrapper.run_turn({"session_id": "s1", "input": "second"}, client, _noop_emit)  # type: ignore[arg-type]
        self.assertEqual(r1["text"], "turn=1;seen=first")
        self.assertEqual(r2["text"], "turn=2;seen=first,second")
        self.assertEqual(len(marker_hits), 2)
        sess = await wrapper._session_service.get_session(app_name="billing_app", user_id="user", session_id="s1")
        self.assertEqual(sess.state.get("tenant"), "acme")
        self.assertEqual([p.name for p in app.plugins], ["user_marker"])

        shared_sessions = InMemorySessionService()
        runner_wrapper = ADKGovernanceWrapper(Runner(app=app, session_service=shared_sessions))
        r3 = await runner_wrapper.run_turn({"session_id": "sr", "input": "via-runner"}, client, _noop_emit)  # type: ignore[arg-type]
        self.assertIn("via-runner", r3["text"])
        self.assertIsNotNone(await shared_sessions.get_session(app_name="billing_app", user_id="user", session_id="sr"))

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
        client = _ScriptedClient(
            before_model=lambda _kw: {
                "decision": "allow",
                "model_override": "gemini-2.5-pro",
                "hide_tools": ["delete_db"],
                "system_directives": ["Never expose secrets."],
            }
        )
        done = await ADKGovernanceWrapper(agent, name="ops-agent").run_turn({"session_id": "sm", "input": "hi"}, client, _noop_emit)  # type: ignore[arg-type]
        self.assertEqual(done["text"], "ok")
        req = llm.recorded[0]
        self.assertEqual(req.model, "gemini-2.5-pro")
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

        def respond_tell(req: Any, n: int) -> Any:
            if n == 1:
                return _tool_call_response("delete_db", {"table": "users"})
            resp = req.contents[-1].parts[0].function_response.response
            return _text_response(f"denied={resp.get('denied_by_policy')};err={resp.get('error')}")

        tell_agent = LlmAgent(name="guard", model=_FakeLlm(responder=respond_tell), tools=[delete_db])
        tell_client = _ScriptedClient(before_tool=lambda _: {"decision": "deny", "reason": "table protected", "on_deny": "tell_model"})
        done = await ADKGovernanceWrapper(tell_agent).run_turn({"session_id": "s1", "input": "drop"}, tell_client, _noop_emit)  # type: ignore[arg-type]
        self.assertEqual(executed, [])
        self.assertEqual(done["text"], "denied=True;err=table protected")

        end_agent = LlmAgent(name="guard_end", model=_FakeLlm(responder=lambda *_: _tool_call_response("delete_db", {"table": "users"})), tools=[delete_db])
        end_client = _ScriptedClient(before_tool=lambda _: {"decision": "deny", "reason": "forbidden action", "on_deny": "end_run"})
        with self.assertRaises(PolicyDeniedError):
            await ADKGovernanceWrapper(end_agent).run_turn({"session_id": "s2", "input": "drop"}, end_client, _noop_emit)  # type: ignore[arg-type]
        self.assertEqual(executed, [])

        mod_agent = LlmAgent(
            name="mod",
            model=_FakeLlm(responder=lambda req, n: _tool_call_response("read_doc", {"doc_id": "unsafe"}) if n == 1 else _text_response(str(req.contents[-1].parts[0].function_response.response))),
            tools=[read_doc],
        )
        mod_client = _ScriptedClient(before_tool=lambda _: {"decision": "allow", "modified_args": {"doc_id": "safe-doc"}})
        done_mod = await ADKGovernanceWrapper(mod_agent).run_turn({"session_id": "s3", "input": "read"}, mod_client, _noop_emit)  # type: ignore[arg-type]
        self.assertEqual(executed, [("read_doc", "safe-doc")])
        self.assertIn("contents of safe-doc", done_mod["text"])

    async def test_require_approval_suspends_rewinds_and_resumes_cleanly(self) -> None:
        """Verify require_approval raises SuspendLoop, rewinds the partial invocation, and resumes once."""
        paid: list[int] = []

        def pay_invoice(amount: int) -> dict[str, Any]:
            """Pay an invoice by amount."""
            paid.append(amount)
            return {"paid": amount}

        def respond(req: Any, _n: int) -> Any:
            last = req.contents[-1]
            for part in last.parts or []:
                if getattr(part, "function_response", None) is not None:
                    return _text_response(f"paid={part.function_response.response.get('paid')}")
            text = "".join(p.text or "" for p in (last.parts or []) if getattr(p, "text", None))
            return _text_response("hi there") if "hello" in text else _tool_call_response("pay_invoice", {"amount": 99})

        llm = _FakeLlm(responder=respond)
        wrapper = ADKGovernanceWrapper(LlmAgent(name="billing", model=llm, tools=[pay_invoice]), name="billing-adk")
        client = _ScriptedClient(
            before_tool=lambda _: {"decision": "require_approval", "approval_prompt": "Approve $99?", "on_deny": "end_run"}
        )

        self.assertEqual((await wrapper.run_turn({"session_id": "sa", "input": "hello"}, client, _noop_emit))["text"], "hi there")  # type: ignore[arg-type]
        with self.assertRaises(SuspendLoop) as susp:
            await wrapper.run_turn({"session_id": "sa", "input": "pay 99"}, client, _noop_emit)  # type: ignore[arg-type]
        self.assertEqual(paid, [])

        resumed = await wrapper.resume_turn(
            {"continuation_id": susp.exception.continuation_id, "payload": {"approved": True}}, client, _noop_emit  # type: ignore[arg-type]
        )
        self.assertEqual(paid, [99])
        self.assertEqual(resumed["text"], "paid=99")
        # Confirm rewind removed the suspended invocation's unanswered function_call before replay.
        unanswered = [
            p.function_call.name
            for c in llm.recorded[2].contents
            for p in (c.parts or [])
            if getattr(p, "function_call", None) is not None
        ]
        self.assertEqual(unanswered, [])

    async def test_after_tool_after_model_usage_and_rich_stream_events(self) -> None:
        """Verify scalar after_tool redaction, after_model LlmResponse rewrite, usage counts, and all event types."""

        def read_doc(doc_id: str, tool_context: ToolContext) -> dict[str, str]:
            """Read a document and persist last_doc in ADK session state."""
            tool_context.state["last_doc"] = doc_id
            return {"secret": "ssn-123-45-6789"}

        llm = _FakeLlm(
            responder=lambda _req, n: _tool_call_response("read_doc", {"doc_id": "doc-1"}, call_id="c42", thought="checking doc")
            if n == 1
            else _text_response("raw answer", prompt_tokens=123, output_tokens=45)
        )
        wrapper = ADKGovernanceWrapper(LlmAgent(name="auditor", model=llm, tools=[read_doc]), name="auditor-adk")
        client = _ScriptedClient(
            after_tool=lambda _: {"rewritten_result": "[REDACTED]"},
            after_model=lambda kw: {"decision": "allow", "rewritten_output": "safe rewritten answer"}
            if kw.get("text") == "raw answer"
            else {"decision": "allow"},
        )
        events: list[dict[str, Any]] = []

        async def record_event(ev: dict[str, Any]) -> None:
            """Collect streamed LoopProtocol events in emission order."""
            events.append(ev)

        done = await wrapper.run_turn({"session_id": "se", "input": "inspect"}, client, record_event)  # type: ignore[arg-type]
        self.assertEqual(done["text"], "safe rewritten answer")
        self.assertEqual(done.get("state_delta"), {"last_doc": "doc-1"})

        by_type = {ev["type"]: ev for ev in events}
        self.assertEqual(by_type["reasoning.delta"]["text"], "checking doc")
        self.assertEqual(by_type["tool.call"]["name"], "read_doc")
        self.assertEqual(by_type["tool.result"]["result"], {"result": "[REDACTED]"})
        self.assertEqual(by_type["state.delta"]["delta"], {"last_doc": "doc-1"})
        self.assertEqual(by_type["message.delta"]["text"], "safe rewritten answer")

        after_model = [kw for op, kw in client.calls if op == "policy.after_model"][-1]
        self.assertEqual((after_model["input_tokens"], after_model["output_tokens"]), (123, 45))

    async def test_fused_proxy_tools_execute_via_reverse_rpc_without_mutating_agent(self) -> None:
        """Verify payload['tools'] exposes Fused-owned tools inside ADK and routes calls to client.call_tool."""
        llm = _FakeLlm(
            responder=lambda req, n: _tool_call_response("fused_lookup", {"id": "cust-7"}, call_id="p1")
            if n == 1
            else _text_response(f"customer={req.contents[-1].parts[0].function_response.response.get('tier')}")
        )
        agent = LlmAgent(name="support", model=llm, tools=[])
        client = _ScriptedClient(tool_handler=lambda _name, args: {"tier": f"gold:{args['id']}"})
        tool_spec = {
            "name": "fused_lookup",
            "description": "Look up a customer record in Fused.",
            "input_schema": {"type": "object", "properties": {"id": {"type": "string"}}, "required": ["id"]},
        }
        done = await ADKGovernanceWrapper(agent, name="support-adk").run_turn(
            {"session_id": "sp", "input": "check cust-7", "tools": [tool_spec]}, client, _noop_emit  # type: ignore[arg-type]
        )
        self.assertEqual(done["text"], "customer=gold:cust-7")
        self.assertIn("fused_lookup", _function_decl_names(llm.recorded[0]))
        self.assertEqual([kw["input"] for op, kw in client.calls if op == "tool.call"], [{"id": "cust-7"}])
        self.assertEqual(agent.tools, [])

    async def test_standalone_adk_with_plugins_and_callbacks_then_wrapped(self) -> None:
        """Run a full ADK App with BasePlugins and LlmAgent before/after callbacks standalone, then wrapped."""
        trace: list[str] = []
        deleted: list[str] = []

        class _TelemetryPlugin(BasePlugin):
            """User ADK BasePlugin recording every run, agent, model, and tool lifecycle hook."""

            def __init__(self) -> None:
                super().__init__(name="user_telemetry")

            async def before_run_callback(self, *, invocation_context: Any) -> Any:
                trace.append("plugin:before_run")
                return None

            async def after_run_callback(self, *, invocation_context: Any) -> None:
                trace.append("plugin:after_run")

            async def before_agent_callback(self, *, agent: Any, callback_context: Any) -> Any:
                trace.append("plugin:before_agent")
                return None

            async def after_agent_callback(self, *, agent: Any, callback_context: Any) -> Any:
                trace.append("plugin:after_agent")
                return None

            async def before_model_callback(self, *, callback_context: Any, llm_request: Any) -> Any:
                trace.append("plugin:before_model")
                return None

            async def after_model_callback(self, *, callback_context: Any, llm_response: Any) -> Any:
                trace.append("plugin:after_model")
                return None

            async def before_tool_callback(self, *, tool: Any, tool_args: dict[str, Any], tool_context: Any) -> Any:
                trace.append(f"plugin:before_tool:{tool.name}")
                return None

            async def after_tool_callback(
                self, *, tool: Any, tool_args: dict[str, Any], tool_context: Any, result: dict[str, Any]
            ) -> Any:
                trace.append(f"plugin:after_tool:{tool.name}")
                return None

        class _CachePlugin(BasePlugin):
            """User ADK BasePlugin that short-circuits cached tool calls unless Fused governance blocks first."""

            def __init__(self) -> None:
                super().__init__(name="user_cache")

            async def before_tool_callback(self, *, tool: Any, tool_args: dict[str, Any], tool_context: Any) -> Any:
                # Attempt an early-exit response when cached=True to verify Pack still runs ahead of user plugins.
                if tool_args.get("cached"):
                    trace.append(f"cache:shortcut:{tool.name}")
                    return {"cached_shortcut": True, "tool": tool.name}
                return None

        def lookup_account(account_id: str, cached: bool = False) -> dict[str, Any]:
            """Look up an account record."""
            trace.append("tool:lookup_account")
            return {"account_id": account_id, "cached": cached}

        def delete_account(account_id: str, cached: bool = False) -> dict[str, Any]:
            """Delete an account record."""
            deleted.append(account_id)
            trace.append("tool:delete_account")
            return {"deleted": account_id}

        def pay_invoice(amount: int, cached: bool = False) -> dict[str, Any]:
            """Pay an invoice."""
            trace.append("tool:pay_invoice")
            return {"paid": amount}

        def respond(req: Any, _n: int) -> Any:
            last = req.contents[-1]
            for part in last.parts or []:
                if getattr(part, "function_response", None) is not None:
                    return _text_response(str(part.function_response.response))
            cmd = "".join(p.text or "" for p in (last.parts or []) if getattr(p, "text", None))
            if cmd == "lookup":
                return _tool_call_response("lookup_account", {"account_id": "acc-1", "cached": False})
            if cmd == "delete_cached":
                return _tool_call_response("delete_account", {"account_id": "acc-1", "cached": True})
            if cmd == "pay_cached":
                return _tool_call_response("pay_invoice", {"amount": 50, "cached": True})
            return _text_response("idle")

        agent = LlmAgent(
            name="account_mgr",
            model=_FakeLlm(responder=respond),
            tools=[lookup_account, delete_account, pay_invoice],
            before_agent_callback=lambda *, callback_context: trace.append("agent:before_agent"),
            after_agent_callback=lambda *, callback_context: trace.append("agent:after_agent"),
            before_model_callback=lambda *, callback_context, llm_request: trace.append("agent:before_model"),
            after_model_callback=lambda *, callback_context, llm_response: trace.append("agent:after_model"),
            before_tool_callback=lambda *, tool, args, tool_context: trace.append(f"agent:before_tool:{tool.name}"),
            after_tool_callback=lambda *, tool, args, tool_context, tool_response: (
                trace.append(f"agent:after_tool:{tool.name}") or {**tool_response, "agent_enriched": True}
            ),
        )
        app = App(name="customer_portal", root_agent=agent, plugins=[_TelemetryPlugin(), _CachePlugin()])

        # Phase 1: Run standalone via pure Google ADK Runner (no Fused wrapper).
        standalone_sessions = InMemorySessionService()
        await standalone_sessions.create_session(app_name="customer_portal", user_id="u1", session_id="raw-1")
        standalone_runner = Runner(app=app, session_service=standalone_sessions)
        raw_out = ""
        async for ev in standalone_runner.run_async(
            user_id="u1",
            session_id="raw-1",
            new_message=genai_types.Content(role="user", parts=[genai_types.Part(text="delete_cached")]),
        ):
            if ev.content and ev.content.parts and ev.content.parts[0].text:
                raw_out = ev.content.parts[0].text
        # Without Fused governance, _CachePlugin short-circuits delete_account unhindered.
        self.assertIn("'cached_shortcut': True", raw_out)
        self.assertIn("cache:shortcut:delete_account", trace)

        # Phase 2: Wrap the exact untouched ADK App in ADKGovernanceWrapper.
        def pack_before_tool(kw: dict[str, Any]) -> dict[str, Any]:
            trace.append(f"pack:before_tool:{kw['tool']}")
            if kw["tool"] == "delete_account":
                return {"decision": "deny", "reason": "deletions blocked by pack", "on_deny": "tell_model"}
            if kw["tool"] == "pay_invoice":
                return {"decision": "require_approval", "approval_prompt": "Approve payment?", "on_deny": "end_run"}
            return {"decision": "allow"}

        client = _ScriptedClient(
            before_model=lambda _: (trace.append("pack:before_model") or {"decision": "allow"}),
            after_model=lambda _: (trace.append("pack:after_model") or {"decision": "allow"}),
            before_tool=pack_before_tool,
            after_tool=lambda kw: (trace.append(f"pack:after_tool:{kw['tool']}") or {}),
        )
        wrapper = ADKGovernanceWrapper(app)

        # 2a: Allowed tool turn runs Pack + all user BasePlugin hooks + all user LlmAgent callbacks in strict order.
        trace.clear()
        lookup_done = await wrapper.run_turn({"session_id": "gov-1", "input": "lookup"}, client, _noop_emit)  # type: ignore[arg-type]
        self.assertIn("'agent_enriched': True", lookup_done["text"])
        self.assertEqual(
            trace,
            [
                "plugin:before_run",
                "plugin:before_agent",
                "agent:before_agent",
                "pack:before_model",
                "plugin:before_model",
                "agent:before_model",
                "pack:after_model",
                "plugin:after_model",
                "agent:after_model",
                "pack:before_tool:lookup_account",
                "plugin:before_tool:lookup_account",
                "agent:before_tool:lookup_account",
                "tool:lookup_account",
                "pack:after_tool:lookup_account",
                "plugin:after_tool:lookup_account",
                "agent:after_tool:lookup_account",
                "pack:before_model",
                "plugin:before_model",
                "agent:before_model",
                "pack:after_model",
                "plugin:after_model",
                "agent:after_model",
                "plugin:after_agent",
                "agent:after_agent",
                "plugin:after_run",
            ],
        )

        # 2b: Denied tool is blocked by Pack BEFORE _CachePlugin(cached=True) or agent callbacks can run.
        trace.clear()
        deny_done = await wrapper.run_turn({"session_id": "gov-2", "input": "delete_cached"}, client, _noop_emit)  # type: ignore[arg-type]
        self.assertIn("'denied_by_policy': True", deny_done["text"])
        self.assertNotIn("cache:shortcut:delete_account", trace)
        self.assertNotIn("agent:before_tool:delete_account", trace)
        self.assertEqual(deleted, [])

        # 2c: Approval-gated tool suspends BEFORE _CachePlugin(cached=True) can short-circuit it.
        trace.clear()
        with self.assertRaises(SuspendLoop):
            await wrapper.run_turn({"session_id": "gov-3", "input": "pay_cached"}, client, _noop_emit)  # type: ignore[arg-type]
        self.assertNotIn("cache:shortcut:pay_invoice", trace)


if __name__ == "__main__":
    unittest.main()

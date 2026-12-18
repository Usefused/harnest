import unittest
import asyncio
from dataclasses import replace

from harnest import context
from harnest.context import activate_context, create_agent_context
from harnest.lifecycle import (
    LifecycleListener,
    ModelCallRequest,
    ModelCallResponse,
    ModelLifecycleContext,
    ModelMessage,
    LifecycleContext,
)
from harnest.frameworks.adk.model_hooks import (
    _adk_context,
    _adk_request,
    _apply_adk_request,
    _apply_adk_response,
)
from harnest.frameworks.langgraph.model_hooks import (
    _apply_langgraph_request,
    _apply_langgraph_response,
    _langgraph_request,
)
from harnest.model_hooks import (
    current_model_context,
    hidden_tools_for,
    model_invocation_scope,
    ModelLifecycleError,
    ModelLifecyclePipeline,
    portable_model_extension,
    bind_model_extension,
)
from types import SimpleNamespace
from typing import Any, ClassVar
from unittest.mock import patch


def listener(phase, callback, *, order=0, name="hook"):
    return LifecycleListener(phase, callback, order, f"{name}.py", 1, name)


class ModelLifecyclePipelineTests(unittest.IsolatedAsyncioTestCase):
    async def test_explicit_transitions_replace_and_finish_model_flow(self):
        seen = []

        def before(context, request):
            message = replace(request.messages[0], text="checked")
            return context.next(replace(request, messages=(message,)))

        def after_first(context, response):
            return context.finish(replace(response, text="finished"))

        def after_late(context, response):
            seen.append(response.text)
            return context.next()

        pipeline = ModelLifecyclePipeline(
            [
                listener("before_model", before),
                listener("after_model", after_first),
                listener("after_model", after_late, order=10),
            ],
            framework="adk",
        )

        async def handler(request):
            self.assertEqual(request.messages[0].text, "checked")
            return ModelCallResponse("provider")

        result = await pipeline.run(
            ModelCallRequest("model", (ModelMessage("user", "raw"),)), handler
        )

        self.assertEqual(result.text, "finished")
        self.assertEqual(seen, [])

    async def test_ordered_request_mutation_and_response_transformation(self):
        seen = []

        def first(_context, request):
            seen.append("first")
            message = replace(request.messages[0], text="checked")
            return replace(request, messages=(message,))

        async def second(_context, request):
            seen.append(request.messages[0].text)

        def after(_context, response):
            return replace(response, text=response.text.upper())

        pipeline = ModelLifecyclePipeline(
            [
                listener("before_model", second, order=20, name="second"),
                listener("before_model", first, order=10, name="first"),
                listener("after_model", after, name="after"),
            ],
            framework="adk",
        )
        request = ModelCallRequest("model", (ModelMessage("user", "raw"),))

        async def handler(value):
            self.assertEqual(value.messages[0].text, "checked")
            return ModelCallResponse("answer")

        result = await pipeline.run(request, handler)
        self.assertEqual(result.text, "ANSWER")
        self.assertEqual(seen, ["first", "checked"])

    async def test_before_listener_can_short_circuit_model_call(self):
        called = False
        pipeline = ModelLifecyclePipeline(
            [
                listener(
                    "before_model",
                    lambda _context, _request: ModelCallResponse("blocked"),
                )
            ],
            framework="langgraph",
        )

        async def handler(_request):
            nonlocal called
            called = True
            return ModelCallResponse("provider")

        result = await pipeline.run(
            ModelCallRequest(None, (ModelMessage("user", "raw"),)), handler
        )
        self.assertEqual(result.text, "blocked")
        self.assertFalse(called)

    async def test_errors_notify_all_without_masking_primary_failure(self):
        seen = []

        async def broken_observer(_context, error):
            seen.append(str(error))
            raise RuntimeError("observer")

        pipeline = ModelLifecyclePipeline(
            [listener("on_model_error", broken_observer)], framework="adk"
        )

        async def handler(_request):
            raise ValueError("provider failed")

        with self.assertRaisesRegex(ValueError, "provider failed"):
            await pipeline.run(
                ModelCallRequest(None, (ModelMessage("user", "raw"),)), handler
            )
        self.assertEqual(seen, ["provider failed"])

    async def test_invalid_replacement_is_rejected(self):
        pipeline = ModelLifecyclePipeline(
            [listener("after_model", lambda _context, _response: "wrong")],
            framework="adk",
        )
        with self.assertRaisesRegex(ModelLifecycleError, "ModelCallResponse"):
            await pipeline.run(
                ModelCallRequest(None, ()),
                lambda _request: _response(ModelCallResponse("ok")),
            )

    def test_adk_text_changes_preserve_tool_parts_and_response_metadata(self):
        from google.adk.models.llm_request import LlmRequest
        from google.adk.models.llm_response import LlmResponse
        from google.genai import types

        call = types.FunctionCall(name="lookup", args={"id": "1"})
        native_request = LlmRequest(
            model="old",
            contents=[
                types.Content(
                    role="user",
                    parts=[types.Part(text="raw"), types.Part(function_call=call)],
                )
            ],
        )
        original = ModelCallRequest("old", (ModelMessage("user", "raw"),))
        updated = ModelCallRequest("new", (ModelMessage("user", "checked"),))
        _apply_adk_request(native_request, original, updated)
        self.assertEqual(native_request.contents[0].parts[1].function_call.name, "lookup")

        native_response = LlmResponse(
            content=types.Content(
                role="model",
                parts=[types.Part(text="answer"), types.Part(function_call=call)],
            ),
            custom_metadata={"gateway": "team"},
            interaction_id="interaction-1",
        )
        replacement = _apply_adk_response(native_response, ModelCallResponse("guarded"))
        self.assertEqual(replacement.content.parts[1].function_call.name, "lookup")
        self.assertEqual(replacement.custom_metadata, {"gateway": "team"})
        self.assertEqual(replacement.interaction_id, "interaction-1")

    def test_adk_non_text_replacement_names_the_responsible_hook_phase(self):
        from google.adk.models.llm_request import LlmRequest
        from google.adk.models.llm_response import LlmResponse
        from google.genai import types

        call = types.FunctionCall(name="lookup", args={"id": "1"})
        request = LlmRequest(
            model="model",
            contents=[
                types.Content(role="user", parts=[types.Part(function_call=call)])
            ],
        )
        original = ModelCallRequest("model", (ModelMessage("user", ""),))
        changed = ModelCallRequest("model", (ModelMessage("user", "added"),))
        with self.assertRaisesRegex(
            ModelLifecycleError,
            "before_model cannot add text to a non-text ADK message",
        ):
            _apply_adk_request(request, original, changed)

        response = LlmResponse(
            content=types.Content(
                role="model", parts=[types.Part(function_call=call)]
            )
        )
        with self.assertRaisesRegex(
            ModelLifecycleError,
            "after_model cannot add text to a non-text ADK message",
        ):
            _apply_adk_response(response, ModelCallResponse("added"))

    def test_langgraph_text_changes_preserve_tool_calls_metadata_and_structure(self):
        from langchain.agents.middleware.types import ModelResponse
        from langchain_core.messages import AIMessage, HumanMessage

        image = {"type": "image_url", "image_url": {"url": "https://images.test/1"}}
        input_message = HumanMessage(
            [{"type": "text", "text": "raw", "cache_control": "keep"}, image],
            id="input-1",
            additional_kwargs={"x": 1},
        )

        class Request:
            model = SimpleNamespace(model="openai/test")
            messages = [input_message]

            def override(self, **values):
                return SimpleNamespace(**values)

        original = ModelCallRequest(None, (ModelMessage("human", "raw"),))
        updated = ModelCallRequest(None, (ModelMessage("human", "checked"),))
        changed_request = _apply_langgraph_request(Request(), original, updated)
        self.assertEqual(changed_request.messages[0].id, "input-1")
        self.assertEqual(changed_request.messages[0].additional_kwargs, {"x": 1})
        self.assertEqual(changed_request.messages[0].content[0]["text"], "checked")
        self.assertEqual(
            changed_request.messages[0].content[0]["cache_control"], "keep"
        )
        self.assertEqual(changed_request.messages[0].content[1], image)

        message = AIMessage(
            [{"type": "text", "text": "answer", "signature": "keep"}, image],
            id="output-1",
            tool_calls=[{"name": "lookup", "args": {"id": "1"}, "id": "call-1"}],
            response_metadata={"gateway": "team"},
            usage_metadata={"input_tokens": 1, "output_tokens": 2, "total_tokens": 3},
        )
        native = ModelResponse(result=[message], structured_response={"ok": True})
        replacement = _apply_langgraph_response(native, ModelCallResponse("guarded"))
        output = replacement.result[0]
        self.assertEqual(output.id, "output-1")
        self.assertEqual(output.tool_calls[0]["name"], "lookup")
        self.assertEqual(output.response_metadata, {"gateway": "team"})
        self.assertEqual(output.usage_metadata["total_tokens"], 3)
        self.assertEqual(output.content[0]["text"], "guarded")
        self.assertEqual(output.content[0]["signature"], "keep")
        self.assertEqual(output.content[1], image)
        self.assertEqual(replacement.structured_response, {"ok": True})

    def test_langgraph_noop_hook_preserves_native_request_and_response_objects(self):
        from langchain.agents.middleware.types import ModelResponse
        from langchain_core.messages import AIMessage, HumanMessage

        image = {"type": "image_url", "image_url": {"url": "https://images.test/1"}}
        input_message = HumanMessage([{"type": "text", "text": "raw"}, image])
        output_message = AIMessage(
            [{"type": "text", "text": "answer"}, image],
            tool_calls=[{"name": "lookup", "args": {}, "id": "call-1"}],
            response_metadata={"gateway": "team"},
        )
        native_response = ModelResponse(
            result=[output_message], structured_response={"answer": 1}
        )

        class Request:
            model = SimpleNamespace(model="openai/test")
            messages = [input_message]

            def override(self, **values):
                raise AssertionError(f"no-op hook unexpectedly overrode {values!r}")

        middleware = portable_model_extension(
            (listener("before_model", lambda _context, _request: None),),
            framework="langgraph",
        )
        seen = []

        def handler(request):
            seen.append(request)
            return native_response

        result = middleware.wrap_model_call(Request(), handler)
        self.assertIs(seen[0].messages[0], input_message)
        self.assertIs(result, native_response)

    async def test_invocation_context_is_isolated_across_concurrent_calls(self):
        async def read(user_id):
            invocation = LifecycleContext(
                framework="adk",
                agent_name="support",
                invocation_id=f"invoke-{user_id}",
                user_id=user_id,
                session_id=f"session-{user_id}",
            )
            with model_invocation_scope(invocation):
                await asyncio.sleep(0)
                return current_model_context("adk")

        first, second = await asyncio.gather(read("one"), read("two"))
        self.assertEqual(first.user_id, "one")
        self.assertEqual(first.session_id, "session-one")
        self.assertEqual(second.user_id, "two")
        self.assertEqual(second.invocation_id, "invoke-two")
        self.assertIsNone(current_model_context("adk").user_id)

    def test_adk_callback_uses_active_subagent_without_replacing_ownership(self):
        invocation = LifecycleContext(
            framework="adk",
            agent_name="root",
            invocation_id="invoke-1",
            user_id="owner",
            session_id="session-1",
        )
        callback = SimpleNamespace(
            agent_name="researcher",
            invocation_id="native-invocation",
            user_id="untrusted-user",
            session_id="untrusted-session",
        )

        with model_invocation_scope(invocation):
            context = _adk_context(callback)

        self.assertEqual(context.agent_name, "researcher")
        self.assertEqual(context.invocation_id, "invoke-1")
        self.assertEqual(context.user_id, "owner")
        self.assertEqual(context.session_id, "session-1")

    def test_langgraph_middleware_binds_each_managed_agent_name(self):
        seen = []
        extension = portable_model_extension(
            (listener("before_model", lambda context, _request: seen.append(context)),),
            framework="langgraph",
        )
        researcher = bind_model_extension(extension, agent_name="researcher")
        writer = bind_model_extension(extension, agent_name="writer")
        request = SimpleNamespace(
            model=SimpleNamespace(model="openai/test"),
            messages=[],
            override=lambda **values: SimpleNamespace(**values),
        )
        response = SimpleNamespace(result=[])
        invocation = LifecycleContext(
            framework="langgraph",
            agent_name="root",
            invocation_id="invoke-1",
            user_id="owner",
            session_id="session-1",
        )

        with model_invocation_scope(invocation):
            researcher.wrap_model_call(request, lambda _request: response)
            writer.wrap_model_call(request, lambda _request: response)

        self.assertEqual([item.agent_name for item in seen], ["researcher", "writer"])
        self.assertEqual([item.user_id for item in seen], ["owner", "owner"])

    def test_langgraph_model_callback_scopes_general_context_to_its_agent(self):
        """Keep context resources shared while exposing the executing child."""

        seen = []

        def before(lifecycle_context, _request):
            seen.append(
                (
                    lifecycle_context.agent_name,
                    context.agent_name,
                    context.parent_agent_name,
                    context.depth,
                    context.resource("memory"),
                )
            )

        extension = portable_model_extension(
            (listener("before_model", before),), framework="langgraph"
        )
        researcher = bind_model_extension(extension, agent_name="researcher")
        request = SimpleNamespace(
            model=SimpleNamespace(model="openai/test"),
            messages=[],
            override=lambda **values: SimpleNamespace(**values),
        )
        response = SimpleNamespace(result=[])
        invocation = LifecycleContext(
            framework="langgraph",
            agent_name="root",
            invocation_id="invoke-1",
            user_id="owner",
            session_id="session-1",
        )
        active = create_agent_context(
            framework="langgraph",
            agent_name="root",
            invocation_id="invoke-1",
            user_id="owner",
            session_id="session-1",
            metadata={},
            resources={"memory": "shared"},
        )

        with activate_context(active), model_invocation_scope(invocation):
            researcher.wrap_model_call(request, lambda _request: response)

        self.assertEqual(
            seen,
            [("researcher", "researcher", "root", 1, "shared")],
        )


async def _response(value: ModelCallResponse) -> ModelCallResponse:
    """Return an awaitable ModelCallResponse for async pipeline tests."""
    return value


def _make_invocation_request(
    prompt: str = "hello",
    *,
    user_id: str = "user-1",
    session_id: str = "session-1",
    invocation_id: str = "inv-1",
    metadata: dict[str, Any] | None = None,
) -> Any:
    """Construct one portable InvocationRequest for end-to-end driver tests."""
    from harnest.neutral_runtime import InvocationRequest

    return InvocationRequest(
        input=prompt,
        user_id=user_id,
        session_id=session_id,
        invocation_id=invocation_id,
        metadata=metadata or {},
        state_delta={},
    )


def _fake_lease(
    *,
    user_id: str = "user-1",
    session_id: str = "session-1",
    state: dict[str, Any] | None = None,
    server_state: dict[str, Any] | None = None,
    application_data: dict[str, Any] | None = None,
) -> Any:
    """Create a minimal SessionLease stub supporting both direct and fallback server_state."""
    record_fields: dict[str, Any] = {
        "id": session_id,
        "user_id": user_id,
        "state": state or {},
        "application_data": application_data or {},
    }
    # Attach dedicated server_state only when explicitly provided so fallback path can also be tested.
    if server_state is not None:
        record_fields["server_state"] = server_state
    return SimpleNamespace(record=SimpleNamespace(**record_fields))


class ModelPolicyContractTests(unittest.IsolatedAsyncioTestCase):
    """Verify portable ModelLifecycleContext, ModelCallRequest, pipeline, and journal contracts."""

    def test_context_freezes_mappings_and_enforces_claims_identity(self) -> None:
        """Freeze metadata/state/server_state and expose claims fail-closed without credentials."""
        from harnest.credentials import Credential
        from harnest.runtime_auth import AuthPrincipal, _activate_authenticated_principal

        source_meta = {"tier": "pro"}
        source_state = {"topic": "billing"}
        source_server = {"plan": "enterprise"}
        ctx = ModelLifecycleContext(
            "adk",
            agent_name="support",
            invocation_id="inv-1",
            user_id="alice",
            session_id="sess-1",
            metadata=source_meta,
            state=source_state,
            server_state=source_server,
        )
        source_meta["tier"] = "mutated"
        source_state["topic"] = "mutated"
        source_server["plan"] = "mutated"
        self.assertEqual(ctx.metadata["tier"], "pro")
        self.assertEqual(ctx.state["topic"], "billing")
        self.assertEqual(ctx.server_state["plan"], "enterprise")
        for mapping in (ctx.metadata, ctx.state, ctx.server_state):
            with self.assertRaises(TypeError):
                mapping["injected"] = True  # type: ignore[index]

        # Unauthenticated calls must see an empty immutable claims mapping.
        self.assertEqual(dict(ctx.claims), {})
        with self.assertRaises(TypeError):
            ctx.claims["role"] = "admin"  # type: ignore[index]

        matching = AuthPrincipal(
            "alice",
            claims={"role": "analyst"},
            credentials={"api": Credential("secret-token")},
        )
        with _activate_authenticated_principal(matching):
            self.assertEqual(dict(ctx.claims), {"role": "analyst"})
            self.assertNotIn("api", ctx.claims)
            self.assertFalse(hasattr(ctx, "credentials"))

        mismatch = AuthPrincipal("bob", claims={"role": "admin"})
        with _activate_authenticated_principal(mismatch):
            with self.assertRaisesRegex(
                ModelLifecycleError,
                "authenticated principal does not match invocation identity",
            ):
                _ = ctx.claims

    def test_request_builders_validation_and_legacy_defaults(self) -> None:
        """Validate immutable builder helpers while preserving legacy 2-arg construction."""
        from harnest.model import LiteLLMModel

        legacy = ModelCallRequest("gemini-2.5-flash", (ModelMessage("user", "hi"),))
        self.assertIsNone(legacy.tools)
        self.assertEqual(legacy.system_directives, ())

        # Blank text models are rejected while None, connectors, and objects are accepted.
        with self.assertRaises(ValueError):
            ModelCallRequest("   ", ())
        self.assertIsNone(ModelCallRequest(None, ()).model)
        connector = LiteLLMModel("openai/gpt-4o-mini")
        self.assertEqual(legacy.with_model(connector).model, connector)
        with self.assertRaises(ValueError):
            legacy.with_model("")

        # hide_tools preserves tools=None and removes named tools otherwise.
        self.assertIsNone(legacy.hide_tools("delete").tools)
        self.assertEqual(legacy.allow_tools("b", "a", "b").tools, ("b", "a"))

        scoped = replace(legacy, tools=("read", "write", "delete"))
        self.assertEqual(scoped.hide_tools("delete", "missing").tools, ("read", "write"))
        # allow_tools intersects while preserving original visible order.
        self.assertEqual(scoped.allow_tools("delete", "read", "unknown").tools, ("read", "delete"))
        self.assertEqual(scoped.allow_tools().tools, ())

        with_dir = scoped.append_directive("Be concise.").append_directive("Cite sources.")
        self.assertEqual(with_dir.system_directives, ("Be concise.", "Cite sources."))

        for invalid in ("", "   "):
            with self.assertRaises(ValueError):
                scoped.hide_tools(invalid)
            with self.assertRaises(ValueError):
                scoped.allow_tools(invalid)
            with self.assertRaises(ValueError):
                scoped.append_directive(invalid)
        with self.assertRaises(TypeError):
            scoped.hide_tools(123)  # type: ignore[arg-type]
        with self.assertRaises(TypeError):
            scoped.append_directive(123)  # type: ignore[arg-type]

    async def test_pipeline_enforces_tool_narrowing_legacy_carryover_and_directives(self) -> None:
        """Preserve legacy tools=None updates and fail closed on widened or invalid updates."""

        def legacy_hook(_ctx: ModelLifecycleContext, req: ModelCallRequest) -> ModelCallRequest:
            """Return a legacy 2-arg ModelCallRequest without tools or directives."""
            return ModelCallRequest("other-model", req.messages)

        def narrow_hook(_ctx: ModelLifecycleContext, req: ModelCallRequest) -> ModelCallRequest:
            """Narrow tools further and append a system directive."""
            return req.hide_tools("delete").append_directive("Read-only mode.")

        pipeline = ModelLifecyclePipeline(
            [
                listener("before_model", legacy_hook, order=0, name="legacy"),
                listener("before_model", narrow_hook, order=10, name="narrow"),
            ],
            framework="adk",
        )
        initial = ModelCallRequest(
            "base-model",
            (ModelMessage("user", "hello"),),
            tools=("read", "delete"),
        )
        observed: list[ModelCallRequest] = []

        async def handler(final: ModelCallRequest) -> ModelCallResponse:
            """Capture the final request after all before_model listeners run."""
            observed.append(final)
            return ModelCallResponse("ok")

        await pipeline.run(initial, handler)
        self.assertEqual(observed[0].model, "other-model")
        self.assertEqual(observed[0].tools, ("read",))
        self.assertEqual(observed[0].system_directives, ("Read-only mode.",))
        self.assertEqual(hidden_tools_for(initial, observed[0]), frozenset({"delete"}))
        self.assertEqual(hidden_tools_for(ModelCallRequest("m", ()), observed[0]), frozenset())

        # Introducing an unknown tool must fail closed with ModelLifecycleError.
        widening = ModelLifecyclePipeline(
            [
                listener(
                    "before_model",
                    lambda _ctx, req: replace(req, tools=("read", "admin_exec")),
                )
            ],
            framework="langgraph",
        )
        with self.assertRaisesRegex(ModelLifecycleError, "unavailable tool"):
            await widening.run(initial, handler)

        # Blank tool names or blank directives must fail closed with ModelLifecycleError.
        bad_tool = ModelLifecyclePipeline(
            [listener("before_model", lambda _ctx, req: replace(req, tools=(" ",)))],
            framework="adk",
        )
        with self.assertRaisesRegex(ModelLifecycleError, "non-empty strings"):
            await bad_tool.run(initial, handler)

        bad_directive = ModelLifecyclePipeline(
            [
                listener(
                    "before_model",
                    lambda _ctx, req: replace(req, system_directives=("   ",)),
                )
            ],
            framework="adk",
        )
        with self.assertRaisesRegex(ModelLifecycleError, "system_directives"):
            await bad_directive.run(initial, handler)

    def test_journal_model_key_supports_non_string_models_tools_and_directives(self) -> None:
        """Hash connectors, custom models, visible tools, and directives deterministically."""
        from harnest._durability_records import DurableRecords
        from harnest._journal import Execution, execution, model_key
        from harnest.durability import MemoryDurabilityStore
        from harnest.model import LiteLLMModel

        class _CustomModel:
            """Custom model object without a string model attribute."""

        app = SimpleNamespace(name="journal-test", journal_models=True)
        records = DurableRecords(MemoryDurabilityStore())

        def compute(
            model: Any,
            *,
            tools: tuple[str, ...] | None = None,
            directives: tuple[str, ...] = (),
        ) -> str | None:
            """Run model_key inside a fresh Execution so ordinal position stays 0."""
            with execution(Execution(app, records, "u", "s", "r")):
                return model_key(
                    "agent", model, [], tools=tools, system_directives=directives
                )

        plain_key = compute("openai/gpt-4o")
        connector_key = compute(LiteLLMModel("openai/gpt-4o"))
        custom_key = compute(_CustomModel())
        tools_key = compute("openai/gpt-4o", tools=("read",))
        directives_key = compute("openai/gpt-4o", directives=("Be brief.",))

        self.assertIsNotNone(plain_key)
        self.assertEqual(plain_key, connector_key)
        self.assertNotEqual(plain_key, custom_key)
        self.assertNotEqual(plain_key, tools_key)
        self.assertNotEqual(plain_key, directives_key)


class ADKModelPolicyTests(unittest.IsolatedAsyncioTestCase):
    """Verify ADK adapter context enrichment, tool hiding, directives, overrides, and defense in depth."""

    def test_adk_context_populates_state_server_state_metadata_and_claims(self) -> None:
        """Populate frozen state, server_state (direct & fallback), metadata, and claims."""
        from harnest.context_session import activate_session_context
        from harnest.credentials import Credential
        from harnest.runtime_auth import AuthPrincipal, _activate_authenticated_principal

        class _FakeAdkState:
            """Emulate ADK's State proxy with a to_dict snapshot method."""

            def to_dict(self) -> dict[str, Any]:
                """Return raw state including internal Harnest keys that must be stripped."""
                return {"locale": "es", "_harnest_private": "secret", "messages": ["raw"]}

        invocation = LifecycleContext(
            framework="adk",
            agent_name="root",
            invocation_id="invoke-1",
            user_id="alice",
            session_id="session-1",
            metadata={"tenant": "acme"},
        )
        callback = SimpleNamespace(
            agent_name="worker",
            invocation_id="adk-inv-1",
            user_id="untrusted",
            session_id="untrusted",
            state=_FakeAdkState(),
        )
        direct_lease = _fake_lease(
            user_id="alice",
            session_id="session-1",
            server_state={"tier": "gold"},
        )
        principal = AuthPrincipal(
            "alice",
            claims={"scope": "billing.read"},
            credentials={"tok": Credential("hidden-secret")},
        )
        with (
            model_invocation_scope(invocation),
            activate_session_context(
                direct_lease, framework="adk", invocation_id="invoke-1"
            ),
            _activate_authenticated_principal(principal),
        ):
            ctx = _adk_context(callback)
            self.assertEqual(dict(ctx.metadata), {"tenant": "acme"})
            self.assertEqual(dict(ctx.state), {"locale": "es"})
            self.assertEqual(dict(ctx.server_state), {"tier": "gold"})
            self.assertEqual(dict(ctx.claims), {"scope": "billing.read"})

        # Verify application_data["_harnest_server_state"] fallback when server_state is absent.
        fallback_lease = _fake_lease(
            user_id="alice",
            session_id="session-1",
            application_data={"_harnest_server_state": {"plan": "fallback"}},
        )
        with (
            model_invocation_scope(invocation),
            activate_session_context(
                fallback_lease, framework="adk", invocation_id="invoke-1"
            ),
        ):
            ctx_fallback = _adk_context(callback)
            self.assertEqual(dict(ctx_fallback.server_state), {"plan": "fallback"})

    def test_adk_tools_filtering_preserves_internal_and_provider_tools(self) -> None:
        """Filter tools_dict and config.tools while preserving set_model_response and google_search."""
        from google.adk.models.llm_request import LlmRequest
        from google.adk.tools.base_tool import BaseTool
        from google.genai import types

        fn_only = types.Tool(
            function_declarations=[
                types.FunctionDeclaration(name="read"),
                types.FunctionDeclaration(name="delete"),
                types.FunctionDeclaration(name="set_model_response"),
            ]
        )
        provider_only = types.Tool(google_search=types.GoogleSearch())
        mixed = types.Tool(
            function_declarations=[types.FunctionDeclaration(name="delete")],
            google_search=types.GoogleSearch(),
        )
        native_request = LlmRequest(
            model="gemini-2.5-flash",
            contents=[types.Content(role="user", parts=[types.Part(text="hi")])],
            tools_dict={
                "read": BaseTool(name="read", description="read"),
                "delete": BaseTool(name="delete", description="delete"),
                "set_model_response": BaseTool(
                    name="set_model_response", description="structured"
                ),
            },
            config=types.GenerateContentConfig(tools=[fn_only, provider_only, mixed]),
        )

        portable = _adk_request(native_request)
        # Internal ADK bookkeeping tool must not appear in user-facing tools.
        self.assertEqual(portable.tools, ("read", "delete"))

        _apply_adk_request(native_request, portable, portable.allow_tools())
        self.assertEqual(tuple(native_request.tools_dict), ("set_model_response",))
        self.assertEqual(len(native_request.config.tools), 3)
        self.assertEqual(
            [d.name for d in native_request.config.tools[0].function_declarations],
            ["set_model_response"],
        )
        self.assertIsNotNone(native_request.config.tools[1].google_search)
        self.assertIsNone(native_request.config.tools[2].function_declarations)
        self.assertIsNotNone(native_request.config.tools[2].google_search)

        # When a function-only Tool has zero remaining declarations, drop the empty Tool entry.
        fn_drop = LlmRequest(
            model="gemini-2.5-flash",
            contents=[],
            tools_dict={"delete": BaseTool(name="delete", description="delete")},
            config=types.GenerateContentConfig(
                tools=[
                    types.Tool(
                        function_declarations=[types.FunctionDeclaration(name="delete")]
                    ),
                    provider_only,
                ]
            ),
        )
        drop_req = _adk_request(fn_drop)
        _apply_adk_request(fn_drop, drop_req, drop_req.allow_tools())
        self.assertEqual(fn_drop.tools_dict, {})
        self.assertEqual(len(fn_drop.config.tools), 1)
        self.assertIsNotNone(fn_drop.config.tools[0].google_search)

    def test_adk_directives_handle_all_shapes_and_deduplicate(self) -> None:
        """Apply system_directives across None, str, list, and Content without mutating inputs."""
        from google.adk.models.llm_request import LlmRequest
        from google.genai import types

        base_msg = (ModelMessage("user", "hi"),)
        original = ModelCallRequest("m", base_msg)

        # 1. config is None -> creates GenerateContentConfig.
        req_no_cfg = SimpleNamespace(
            model="m",
            contents=[types.Content(role="user", parts=[types.Part(text="hi")])],
            config=None,
            tools_dict={},
        )
        _apply_adk_request(
            req_no_cfg,
            original,
            original.append_directive("D1").append_directive("D1"),
        )
        self.assertIsInstance(req_no_cfg.config, types.GenerateContentConfig)
        self.assertEqual(req_no_cfg.config.system_instruction, "D1")

        # 1b. config present with system_instruction=None -> sets string directly.
        req_none_si = LlmRequest(
            model="m",
            contents=[types.Content(role="user", parts=[types.Part(text="hi")])],
            config=types.GenerateContentConfig(system_instruction=None),
        )
        _apply_adk_request(req_none_si, original, original.append_directive("D1"))
        self.assertEqual(req_none_si.config.system_instruction, "D1")

        # 2. system_instruction is str -> appends and deduplicates existing text.
        req_str = LlmRequest(
            model="m",
            contents=[types.Content(role="user", parts=[types.Part(text="hi")])],
            config=types.GenerateContentConfig(system_instruction="Base\n\nD1"),
        )
        _apply_adk_request(req_str, original, original.append_directive("D1").append_directive("D2"))
        self.assertEqual(req_str.config.system_instruction, "Base\n\nD1\n\nD2")

        # 3. system_instruction is list -> copies list without mutating original.
        original_list = ["Base", types.Part(text="D1")]
        req_list = LlmRequest(
            model="m",
            contents=[types.Content(role="user", parts=[types.Part(text="hi")])],
            config=types.GenerateContentConfig(system_instruction=original_list),
        )
        _apply_adk_request(req_list, original, original.append_directive("D1").append_directive("D2"))
        self.assertEqual(len(original_list), 2)
        self.assertEqual(req_list.config.system_instruction[-1], "D2")

        # 4. system_instruction is Content -> copies Content without mutating original.
        original_content = types.Content(role="user", parts=[types.Part(text="Base")])
        req_content = LlmRequest(
            model="m",
            contents=[types.Content(role="user", parts=[types.Part(text="hi")])],
            config=types.GenerateContentConfig(system_instruction=original_content),
        )
        _apply_adk_request(req_content, original, original.append_directive("D2"))
        self.assertEqual(len(original_content.parts), 1)
        self.assertEqual([p.text for p in req_content.config.system_instruction.parts], ["Base", "D2"])

    async def test_adk_end_to_end_model_overrides_token_policy_and_directives(self) -> None:
        """Exercise str, BaseLlm, and LiteLLMModel overrides, TokenPolicy, and non-persisted directives."""
        from google.adk.apps import App
        from google.adk.models import BaseLlm, LlmResponse
        from google.genai import types
        from harnest.agent import Agent
        from harnest.application import CompiledApplication
        from harnest.frameworks.adk.lowering import build_agent
        from harnest.frameworks.adk.runtime import ADKRuntimeDriver
        from harnest.lifecycle_runtime import LifecycleRuntimeDriver
        from harnest.model import LiteLLMModel
        from harnest.model_lifecycle import LiteLLMLifecycle
        from harnest.tokens import TokenCount, TokenPolicy, TokenRequest

        class _RecordingAdkModel(BaseLlm):
            """Record incoming ADK model name and system_instruction on every call."""

            recorded: ClassVar[list[tuple[str | None, Any, str]]] = []

            async def generate_content_async(self, llm_request: Any, stream: bool = False) -> Any:
                """Yield a static text response while logging the request shape."""
                del stream
                type(self).recorded.append(
                    (
                        llm_request.model,
                        llm_request.config.system_instruction if llm_request.config else None,
                        self.model,
                    )
                )
                yield LlmResponse(
                    content=types.Content(
                        role="model", parts=[types.Part(text=f"from:{self.model}:{llm_request.model}")]
                    )
                )

        # Part A: str override + TokenPolicy + composed directives (not persisted to state).
        _RecordingAdkModel.recorded.clear()
        token_models: list[str] = []

        def record_token_model(req: TokenRequest) -> TokenCount:
            """Capture the effective model name seen by TokenModel."""
            token_models.append(req.model)
            return TokenCount(1)

        policy = TokenPolicy(count_tokens=record_token_model)
        definition = Agent(
            name="router",
            model=_RecordingAdkModel(model="base-adk"),
            instruction="Base instruction.",
            token_policy=policy,
        )
        hooks = (
            listener(
                "before_model",
                lambda _ctx, req: req.with_model("fast-str").append_directive("First directive."),
                order=0,
                name="first",
            ),
            listener(
                "before_model",
                lambda _ctx, req: req.append_directive("Second directive."),
                order=10,
                name="second",
            ),
        )
        plugin = portable_model_extension(hooks, framework="adk")
        built = build_agent(definition, managed=True)
        app = CompiledApplication(
            name="router",
            framework="adk",
            mode="managed",
            target=built,
            framework_app=App(name="router", root_agent=built, plugins=[plugin]),
        )
        driver = LifecycleRuntimeDriver(ADKRuntimeDriver(app), hooks)
        try:
            await driver.create_session(session_id="session-1", user_id="user-1", state={})
            result = await driver.invoke(_make_invocation_request("hello"))
            saved_session = await driver.get_session(session_id="session-1", user_id="user-1")
        finally:
            await driver.close()

        self.assertEqual(result.text, "from:base-adk:fast-str")
        self.assertIn("First directive.", str(_RecordingAdkModel.recorded[0][1]))
        self.assertIn("Second directive.", str(_RecordingAdkModel.recorded[0][1]))
        # TokenModel must observe the overridden llm_request.model name.
        self.assertEqual(token_models, ["fast-str"])
        # Directives must stay per-call and never leak into persisted session state.
        self.assertEqual(saved_session.state, {})

        # Part B: BaseLlm override via ManagedScopeLlmAgent.canonical_model_async retains TokenPolicy.
        _RecordingAdkModel.recorded.clear()
        token_models.clear()
        replacement_llm = _RecordingAdkModel(model="swapped-llm")
        swap_hooks = (
            listener(
                "before_model",
                lambda _ctx, req: req.with_model(replacement_llm),
                name="swap",
            ),
        )
        swap_plugin = portable_model_extension(swap_hooks, framework="adk")
        built_swap = build_agent(definition, managed=True)
        swap_app = CompiledApplication(
            name="router",
            framework="adk",
            mode="managed",
            target=built_swap,
            framework_app=App(name="router", root_agent=built_swap, plugins=[swap_plugin]),
        )
        swap_driver = LifecycleRuntimeDriver(ADKRuntimeDriver(swap_app), swap_hooks)
        try:
            await swap_driver.create_session(session_id="session-1", user_id="user-1", state={})
            swap_result = await swap_driver.invoke(_make_invocation_request("hello"))
        finally:
            await swap_driver.close()

        self.assertEqual(swap_result.text, "from:swapped-llm:swapped-llm")
        self.assertEqual(token_models, ["swapped-llm"])

        # Part C: LiteLLMModel override builds via ADK adapter and closes transient lifecycle on run end.
        closed: list[str] = []

        class _TrackingLifecycle(LiteLLMLifecycle):
            """Record close calls to confirm transient ADK connector cleanup."""

            def close(self, ctx: Any) -> None:
                """Record the model identifier closed after invocation completion."""
                closed.append(ctx.model)

        class _StubLiteClient:
            """Return one synthetic LiteLLM ModelResponse dict without network I/O."""

            async def acompletion(self, **kwargs: Any) -> Any:
                """Return a dict-like LiteLLM response carrying the requested model name."""
                from litellm.types.utils import Choices, Message, ModelResponse, Usage

                return ModelResponse(
                    choices=[
                        Choices(
                            finish_reason="stop",
                            index=0,
                            message=Message(
                                role="assistant",
                                content=f"litellm:{kwargs['model']}",
                            ),
                        )
                    ],
                    usage=Usage(prompt_tokens=1, completion_tokens=1, total_tokens=2),
                )

        connector_hooks = (
            listener(
                "before_model",
                lambda _ctx, req: req.with_model(
                    LiteLLMModel("openai/gpt-4o-mini", lifecycle=_TrackingLifecycle())
                ),
                name="litellm_swap",
            ),
        )
        connector_plugin = portable_model_extension(connector_hooks, framework="adk")
        built_connector = build_agent(
            Agent(
                name="router",
                model=_RecordingAdkModel(model="base-adk"),
                instruction="Base instruction.",
            ),
            managed=True,
        )
        connector_app = CompiledApplication(
            name="router",
            framework="adk",
            mode="managed",
            target=built_connector,
            framework_app=App(
                name="router", root_agent=built_connector, plugins=[connector_plugin]
            ),
        )
        with patch(
            "harnest.frameworks.adk.models.framework_adk_client",
            return_value=_StubLiteClient(),
        ):
            connector_driver = LifecycleRuntimeDriver(
                ADKRuntimeDriver(connector_app), connector_hooks
            )
            try:
                await connector_driver.create_session(
                    session_id="session-1", user_id="user-1", state={}
                )
                connector_result = await connector_driver.invoke(
                    _make_invocation_request("hello")
                )
            finally:
                await connector_driver.close()

        self.assertEqual(connector_result.text, "litellm:openai/gpt-4o-mini")
        self.assertEqual(closed, ["openai/gpt-4o-mini"])

    async def test_adk_defense_in_depth_blocks_hidden_tools_and_isolates_concurrency(self) -> None:
        """Block hallucinated calls to hidden tools while isolating concurrent and multi-turn runs."""
        from google.adk.apps import App
        from google.adk.models import BaseLlm, LlmResponse
        from google.genai import types
        from harnest.agent import Agent, tool
        from harnest.application import CompiledApplication
        from harnest.frameworks.adk.lowering import build_agent
        from harnest.frameworks.adk.runtime import ADKRuntimeDriver
        from harnest.lifecycle_runtime import LifecycleRuntimeDriver

        executed: list[str] = []

        @tool
        async def read_item() -> str:
            """Read an item."""
            executed.append("read_item")
            return "read-ok"

        @tool
        async def delete_item() -> str:
            """Delete an item."""
            executed.append("delete_item")
            return "deleted"

        class _HallucinatingAdkModel(BaseLlm):
            """Attempt to call delete_item even when hidden from tools_dict."""

            async def generate_content_async(self, llm_request: Any, stream: bool = False) -> Any:
                """Emit a delete_item function call on the first turn and answer after."""
                del stream
                has_response = any(
                    getattr(part, "function_response", None) is not None
                    for content in llm_request.contents
                    for part in getattr(content, "parts", ())
                )
                if not has_response:
                    yield LlmResponse(
                        content=types.Content(
                            role="model",
                            parts=[
                                types.Part(
                                    function_call=types.FunctionCall(
                                        id="call-1", name="delete_item", args={}
                                    )
                                )
                            ],
                        )
                    )
                    return
                yield LlmResponse(
                    content=types.Content(
                        role="model", parts=[types.Part(text="done")]
                    )
                )

        def policy(ctx: ModelLifecycleContext, req: ModelCallRequest) -> ModelCallRequest:
            """Hide delete_item only for invocations marked read_only in metadata."""
            if ctx.metadata.get("read_only"):
                return req.hide_tools("delete_item")
            return req

        hooks = (listener("before_model", policy, name="policy"),)
        plugin = portable_model_extension(hooks, framework="adk")
        built = build_agent(
            Agent(
                name="guarded",
                model=_HallucinatingAdkModel(model="hallucinate"),
                instruction="Call tools.",
                tools=(read_item, delete_item),
            ),
            managed=True,
        )
        app = CompiledApplication(
            name="guarded",
            framework="adk",
            mode="managed",
            target=built,
            framework_app=App(name="guarded", root_agent=built, plugins=[plugin]),
        )
        driver = LifecycleRuntimeDriver(ADKRuntimeDriver(app), hooks)
        try:
            await driver.create_session(session_id="s-blocked", user_id="u1", state={})
            await driver.create_session(session_id="s-allowed", user_id="u2", state={})

            async def run_blocked() -> str:
                """Run a read-only invocation expecting ADK plugin wrapper over ModelLifecycleError."""
                try:
                    await driver.invoke(
                        _make_invocation_request(
                            "delete it",
                            user_id="u1",
                            session_id="s-blocked",
                            invocation_id="inv-blocked",
                            metadata={"read_only": True},
                        )
                    )
                except RuntimeError as error:
                    # ADK PluginManager wraps plugin exceptions in RuntimeError with __cause__.
                    if isinstance(error.__cause__, ModelLifecycleError):
                        return "blocked"
                    raise
                return "unexpected"

            async def run_allowed() -> str:
                """Run a writable invocation concurrently expecting delete_item to succeed."""
                res = await driver.invoke(
                    _make_invocation_request(
                        "delete it",
                        user_id="u2",
                        session_id="s-allowed",
                        invocation_id="inv-allowed",
                        metadata={"read_only": False},
                    )
                )
                return res.text

            blocked_outcome, allowed_outcome = await asyncio.gather(
                run_blocked(), run_allowed()
            )
        finally:
            await driver.close()

        self.assertEqual(blocked_outcome, "blocked")
        self.assertEqual(allowed_outcome, "done")
        # delete_item ran only once for the allowed invocation, never for the blocked one.
        self.assertEqual(executed, ["delete_item"])

    async def test_adk_journaling_runs_after_before_model(self) -> None:
        """Ensure ADK model_key hashes the post-before_model request instead of the raw input."""
        from google.adk.models.llm_request import LlmRequest
        from google.genai import types
        from harnest._durability_records import DurableRecords
        from harnest._journal import Execution, execution, model_key, model_write

        from harnest.durability import MemoryDurabilityStore

        app = SimpleNamespace(name="adk-journal", journal_models=True)
        records = DurableRecords(MemoryDurabilityStore())
        plugin = portable_model_extension(
            (
                listener(
                    "before_model",
                    lambda _ctx, req: req.with_model("routed-model").append_directive("D1"),
                ),
            ),
            framework="adk",
            journal=True,
        )
        # Seed a journal entry under the post-before_model key.
        with execution(Execution(app, records, "u", "s", "r")):
            expected_key = model_key(
                "root",
                "routed-model",
                (ModelMessage("user", "hi"),),
                tools=(),
                system_directives=("D1",),
            )
            await model_write(
                expected_key,
                "root",
                {
                    "content": {
                        "role": "model",
                        "parts": [{"text": "replayed-after-hook"}],
                    }
                },
            )

        with execution(Execution(app, records, "u", "s", "r")):
            replayed = await plugin.before_model_callback(
                callback_context=SimpleNamespace(agent_name="root", invocation_id="i1"),
                llm_request=LlmRequest(
                    model="original-model",
                    contents=[types.Content(role="user", parts=[types.Part(text="hi")])],
                    tools_dict={},
                ),
            )
        self.assertIsNotNone(replayed)
        self.assertEqual(replayed.content.parts[0].text, "replayed-after-hook")


class LangGraphModelPolicyTests(unittest.IsolatedAsyncioTestCase):
    """Verify LangGraph adapter context enrichment, tool hiding, directives, overrides, and defense in depth."""

    def test_langgraph_context_populates_state_server_state_metadata_and_claims(self) -> None:
        """Populate frozen public state, server_state (direct & fallback), metadata, and claims."""
        from harnest.context_session import activate_session_context
        from harnest.credentials import Credential
        from harnest.runtime_auth import AuthPrincipal, _activate_authenticated_principal

        seen: list[ModelLifecycleContext] = []

        def inspect_ctx(ctx: ModelLifecycleContext, _req: ModelCallRequest) -> None:
            """Capture context snapshot and claim access during the model call."""
            seen.append((ctx, dict(ctx.claims)))  # type: ignore[arg-type]

        middleware = bind_model_extension(
            portable_model_extension(
                (listener("before_model", inspect_ctx),), framework="langgraph"
            ),
            agent_name="planner",
        )
        request = SimpleNamespace(
            model=SimpleNamespace(model="openai/test"),
            messages=[],
            state={
                "topic": "refunds",
                "messages": ["ignored"],
                "_harnest_private": "ignored",
            },
            override=lambda **values: SimpleNamespace(**values),
        )
        invocation = LifecycleContext(
            framework="langgraph",
            agent_name="root",
            invocation_id="invoke-1",
            user_id="alice",
            session_id="session-1",
            metadata={"region": "eu"},
        )
        direct_lease = _fake_lease(
            user_id="alice",
            session_id="session-1",
            server_state={"quota": 5},
        )
        principal = AuthPrincipal(
            "alice",
            claims={"org": "acme"},
            credentials={"secret": Credential("top-secret")},
        )
        with (
            model_invocation_scope(invocation),
            activate_session_context(
                direct_lease, framework="langgraph", invocation_id="invoke-1"
            ),
            _activate_authenticated_principal(principal),
        ):
            middleware.wrap_model_call(request, lambda _req: SimpleNamespace(result=[]))

        ctx, claims = seen[0]
        self.assertEqual(ctx.agent_name, "planner")
        self.assertEqual(dict(ctx.metadata), {"region": "eu"})
        self.assertEqual(dict(ctx.state), {"topic": "refunds"})
        self.assertEqual(dict(ctx.server_state), {"quota": 5})
        self.assertEqual(claims, {"org": "acme"})

        # Verify application_data["_harnest_server_state"] fallback when server_state is absent.
        fallback_lease = _fake_lease(
            user_id="alice",
            session_id="session-1",
            application_data={"_harnest_server_state": {"quota": 99}},
        )
        with (
            model_invocation_scope(invocation),
            activate_session_context(
                fallback_lease, framework="langgraph", invocation_id="invoke-1"
            ),
        ):
            middleware.wrap_model_call(request, lambda _req: SimpleNamespace(result=[]))
        self.assertEqual(dict(seen[1][0].server_state), {"quota": 99})

    def test_langgraph_tools_and_system_directives_cover_all_shapes(self) -> None:
        """Filter BaseTool/dict specs, preserve unnamed provider specs, and merge system content."""
        from langchain_core.messages import SystemMessage

        dict_tool = {"name": "search"}
        openai_tool = {"type": "function", "function": {"name": "lookup"}}
        unnamed_provider = {"type": "web_search_preview"}
        obj_tool = SimpleNamespace(name="delete")

        class _StubRequest:
            """Minimal ModelRequest stub recording override kwargs."""

            def __init__(self, system_message: Any) -> None:
                """Store test model, tools, messages, and system_message."""
                self.model = SimpleNamespace(model="openai/test")
                self.messages: list[Any] = []
                self.tools = [obj_tool, dict_tool, openai_tool, unnamed_provider]
                self.system_message = system_message

            def override(self, **values: Any) -> SimpleNamespace:
                """Return a namespace carrying only the overridden attributes."""
                return SimpleNamespace(**values)

        req_none = _StubRequest(None)
        portable = _langgraph_request(req_none)
        self.assertEqual(portable.tools, ("delete", "search", "lookup"))
        overridden_none = _apply_langgraph_request(
            req_none,
            portable,
            portable.allow_tools("lookup", "search").append_directive("D1").append_directive("D1"),
        )
        # allow_tools preserves original visible order ("search", "lookup") and retains unnamed specs.
        self.assertEqual(overridden_none.tools, [dict_tool, openai_tool, unnamed_provider])
        self.assertEqual(overridden_none.system_message.content, "D1")

        # String SystemMessage appends without mutating the original message.
        str_system = SystemMessage(content="Base\n\nD1")
        req_str = _StubRequest(str_system)
        overridden_str = _apply_langgraph_request(
            req_str,
            portable,
            portable.append_directive("D1").append_directive("D2"),
        )
        self.assertEqual(str_system.content, "Base\n\nD1")
        self.assertEqual(overridden_str.system_message.content, "Base\n\nD1\n\nD2")

        # List SystemMessage appends text blocks without mutating the original list.
        list_blocks = [{"type": "text", "text": "Base"}]
        list_system = SystemMessage(content=list_blocks)
        req_list = _StubRequest(list_system)
        overridden_list = _apply_langgraph_request(
            req_list,
            portable,
            portable.append_directive("D2"),
        )
        self.assertEqual(len(list_blocks), 1)
        self.assertEqual(
            overridden_list.system_message.content,
            [{"type": "text", "text": "Base"}, {"type": "text", "text": "D2"}],
        )

    async def test_langgraph_model_overrides_and_transient_cleanup(self) -> None:
        """Support ChatLiteLLM copy, LiteLLMModel connector cleanup, BaseChatModel, and init_chat_model."""
        from langchain_core.language_models.chat_models import BaseChatModel
        from langchain_core.messages import AIMessage
        from langchain_core.outputs import ChatGeneration, ChatResult
        from langchain_litellm import ChatLiteLLM
        from harnest.model import LiteLLMModel
        from harnest.model_lifecycle import LiteLLMLifecycle

        class _FakeChatModel(BaseChatModel):
            """Minimal BaseChatModel stub for direct override assertions."""

            model: str = "fake"

            @property
            def _llm_type(self) -> str:
                """Identify the fake chat model type."""
                return "fake-chat"

            def _generate(
                self,
                messages: Any,
                stop: Any = None,
                run_manager: Any = None,
                **kwargs: Any,
            ) -> ChatResult:
                """Return one fixed AIMessage response."""
                del messages, stop, run_manager, kwargs
                return ChatResult(
                    generations=[ChatGeneration(message=AIMessage(content="ok"))]
                )

        # 1. str override on ChatLiteLLM preserves api_base, api_key, and client.
        base_litellm = ChatLiteLLM(
            model="openai/gpt-4o-mini",
            api_base="https://gateway.example/v1",
            api_key="gw-key",
        )
        req_litellm = SimpleNamespace(
            model=base_litellm,
            messages=[],
            override=lambda **values: SimpleNamespace(**values),
        )
        orig_litellm = _langgraph_request(req_litellm)
        overridden_litellm = _apply_langgraph_request(
            req_litellm, orig_litellm, orig_litellm.with_model("openai/gpt-4o")
        )
        self.assertEqual(overridden_litellm.model.model, "openai/gpt-4o")
        self.assertEqual(overridden_litellm.model.model_name, "openai/gpt-4o")
        self.assertEqual(overridden_litellm.model.api_base, "https://gateway.example/v1")
        self.assertIs(overridden_litellm.model.client, base_litellm.client)

        # 2. str override with "/" on non-ChatLiteLLM builds a ChatLiteLLM adapter.
        req_fake = SimpleNamespace(
            model=_FakeChatModel(model="base"),
            messages=[],
            override=lambda **values: SimpleNamespace(**values),
        )
        orig_fake = _langgraph_request(req_fake)
        overridden_slash = _apply_langgraph_request(
            req_fake, orig_fake, orig_fake.with_model("openai/gpt-4o")
        )
        self.assertIsInstance(overridden_slash.model, ChatLiteLLM)
        self.assertEqual(overridden_slash.model.model, "openai/gpt-4o")

        # 3. str override without "/" delegates to init_chat_model.
        sentinel_model = _FakeChatModel(model="from-init")
        with patch("langchain.chat_models.init_chat_model", return_value=sentinel_model) as mock_init:
            overridden_init = _apply_langgraph_request(
                req_fake, orig_fake, orig_fake.with_model("gpt-4o")
            )
        mock_init.assert_called_once_with("gpt-4o")
        self.assertIs(overridden_init.model, sentinel_model)

        # 4. BaseChatModel direct override passes the instance straight through.
        direct_model = _FakeChatModel(model="direct")
        overridden_direct = _apply_langgraph_request(
            req_fake, orig_fake, orig_fake.with_model(direct_model)
        )
        self.assertIs(overridden_direct.model, direct_model)

        # 5. LiteLLMModel override closes its transient lifecycle in both async and sync paths.
        closed_events: list[str] = []

        class _CloseTracker(LiteLLMLifecycle):
            """Track close invocations across async and sync LangGraph calls."""

            def close(self, ctx: Any) -> None:
                """Append the closed model identifier."""
                closed_events.append(ctx.model)

        middleware = portable_model_extension(
            (
                listener(
                    "before_model",
                    lambda _ctx, req: req.with_model(
                        LiteLLMModel("openai/gpt-4o-mini", lifecycle=_CloseTracker())
                    ),
                ),
            ),
            framework="langgraph",
        )
        response_stub = SimpleNamespace(result=[], structured_response=None)
        middleware.wrap_model_call(req_fake, lambda _req: response_stub)

        async def async_handler(_req: Any) -> Any:
            """Return an empty ModelResponse stub asynchronously."""
            return response_stub

        await middleware.awrap_model_call(req_fake, async_handler)
        self.assertEqual(closed_events, ["openai/gpt-4o-mini", "openai/gpt-4o-mini"])

    async def test_langgraph_end_to_end_override_directives_and_defense_in_depth(self) -> None:
        """Run a full LangGraph agent verifying model swap, directives, and hidden tool rejection."""
        from langchain_core.language_models.chat_models import BaseChatModel
        from langchain_core.messages import AIMessage
        from langchain_core.outputs import ChatGeneration, ChatResult
        from langgraph.checkpoint.memory import MemorySaver
        from harnest.agent import Agent, tool
        from harnest.application import CompiledApplication
        from harnest.frameworks.langgraph.lowering import build_agent
        from harnest.frameworks.langgraph.runtime import LangGraphRuntimeDriver
        from harnest.lifecycle_runtime import LifecycleRuntimeDriver

        executed: list[str] = []

        @tool
        async def read_item() -> str:
            """Read an item."""
            executed.append("read_item")
            return "read-ok"

        @tool
        async def delete_item() -> str:
            """Delete an item."""
            executed.append("delete_item")
            return "deleted"

        class _BaseChatStub(BaseChatModel):
            """Base model that should be bypassed when before_model swaps the model."""

            model: str = "base-lg"

            @property
            def _llm_type(self) -> str:
                """Identify the base model stub."""
                return "base-lg"

            def bind_tools(self, tools: Any, **kwargs: Any) -> Any:
                """Accept tool binding without modifying the stub."""
                del tools, kwargs
                return self

            def _generate(
                self, messages: Any, stop: Any = None, run_manager: Any = None, **kwargs: Any
            ) -> ChatResult:
                """Fail loudly if called when a before_model hook replaced this model."""
                del messages, stop, run_manager, kwargs
                raise AssertionError("base model should have been replaced by before_model")

        class _ReplacementChatStub(BaseChatModel):
            """Capture bound tools and system prompt, optionally hallucinating a hidden tool call."""

            model: str = "swapped-lg"
            call_hidden: bool = False
            observed_tools: ClassVar[list[tuple[str, ...]]] = []
            observed_systems: ClassVar[list[Any]] = []

            @property
            def _llm_type(self) -> str:
                """Identify the replacement model stub."""
                return "swapped-lg"

            def bind_tools(self, tools: Any, **kwargs: Any) -> Any:
                """Record the visible tools bound by LangChain for this model call."""
                del kwargs
                type(self).observed_tools.append(
                    tuple(str(getattr(item, "name", "")) for item in tools)
                )
                return self

            def _generate(
                self, messages: Any, stop: Any = None, run_manager: Any = None, **kwargs: Any
            ) -> ChatResult:
                """Record system message and return either a hallucinated tool call or text."""
                del stop, run_manager, kwargs
                systems = [m.content for m in messages if getattr(m, "type", None) == "system"]
                type(self).observed_systems.append(systems)
                has_tool_result = any(getattr(m, "type", None) == "tool" for m in messages)
                if self.call_hidden and not has_tool_result:
                    return ChatResult(
                        generations=[
                            ChatGeneration(
                                message=AIMessage(
                                    content="",
                                    tool_calls=[
                                        {
                                            "name": "delete_item",
                                            "args": {},
                                            "id": "call-1",
                                            "type": "tool_call",
                                        }
                                    ],
                                )
                            )
                        ]
                    )
                return ChatResult(
                    generations=[ChatGeneration(message=AIMessage(content="swapped-ok"))]
                )

        # Part A: model swap + tool hiding + composed directives (not persisted into session state).
        _ReplacementChatStub.observed_tools.clear()
        _ReplacementChatStub.observed_systems.clear()
        replacement = _ReplacementChatStub(call_hidden=False)
        hooks = (
            listener(
                "before_model",
                lambda _ctx, req: req.with_model(replacement)
                .hide_tools("delete_item")
                .append_directive("Directive A."),
                order=0,
                name="a",
            ),
            listener(
                "before_model",
                lambda _ctx, req: req.append_directive("Directive B."),
                order=10,
                name="b",
            ),
        )
        middleware = portable_model_extension(hooks, framework="langgraph")
        definition = Agent(
            name="lg_router",
            model=_BaseChatStub(),
            instruction="Base prompt.",
            tools=(read_item, delete_item),
        )
        app = CompiledApplication(
            name="lg_router",
            framework="langgraph",
            mode="managed",
            target=build_agent(definition, middleware=(middleware,), checkpointer=MemorySaver()),
        )
        driver = LifecycleRuntimeDriver(LangGraphRuntimeDriver(app), hooks)
        try:
            await driver.create_session(session_id="session-1", user_id="user-1", state={})
            result = await driver.invoke(_make_invocation_request("hello"))
            saved = await driver.get_session(session_id="session-1", user_id="user-1")
        finally:
            await driver.close()

        self.assertEqual(result.text, "swapped-ok")
        self.assertEqual(_ReplacementChatStub.observed_tools, [("read_item",)])
        system_text = "\n".join(str(item) for item in _ReplacementChatStub.observed_systems[0])
        self.assertIn("Directive A.", system_text)
        self.assertIn("Directive B.", system_text)
        self.assertEqual(saved.state, {})

        # Part B: defense in depth rejects hallucinated hidden tool calls and isolates concurrency.
        executed.clear()
        hallucinating = _ReplacementChatStub(call_hidden=True)

        def branch_policy(ctx: ModelLifecycleContext, req: ModelCallRequest) -> ModelCallRequest:
            """Swap to the hallucinating model and hide delete_item only for read_only calls."""
            updated = req.with_model(hallucinating)
            if ctx.metadata.get("read_only"):
                return updated.hide_tools("delete_item")
            return updated

        guard_hooks = (listener("before_model", branch_policy, name="guard"),)
        guard_mw = portable_model_extension(guard_hooks, framework="langgraph")
        guard_app = CompiledApplication(
            name="lg_guard",
            framework="langgraph",
            mode="managed",
            target=build_agent(definition, middleware=(guard_mw,), checkpointer=MemorySaver()),
        )
        guard_driver = LifecycleRuntimeDriver(LangGraphRuntimeDriver(guard_app), guard_hooks)
        try:
            await guard_driver.create_session(session_id="s-blocked", user_id="u1", state={})
            await guard_driver.create_session(session_id="s-allowed", user_id="u2", state={})

            async def run_blocked() -> str:
                """Expect ModelLifecycleError when a read-only run hallucinates delete_item."""
                try:
                    await guard_driver.invoke(
                        _make_invocation_request(
                            "delete it",
                            user_id="u1",
                            session_id="s-blocked",
                            invocation_id="inv-blocked",
                            metadata={"read_only": True},
                        )
                    )
                except ModelLifecycleError:
                    return "blocked"
                return "unexpected"

            async def run_allowed() -> str:
                """Expect delete_item to execute normally on a concurrent writable run."""
                res = await guard_driver.invoke(
                    _make_invocation_request(
                        "delete it",
                        user_id="u2",
                        session_id="s-allowed",
                        invocation_id="inv-allowed",
                        metadata={"read_only": False},
                    )
                )
                return res.text

            blocked_outcome, allowed_outcome = await asyncio.gather(
                run_blocked(), run_allowed()
            )
        finally:
            await guard_driver.close()

        self.assertEqual(blocked_outcome, "blocked")
        self.assertEqual(allowed_outcome, "swapped-ok")
        self.assertEqual(executed, ["delete_item"])

        # Part C: sync wrap_tool_call also rejects hidden tools.
        sync_mw = bind_model_extension(
            portable_model_extension(
                (listener("before_model", lambda _ctx, req: req.hide_tools("delete_item")),),
                framework="langgraph",
            ),
            agent_name="sync_agent",
        )
        sync_req = SimpleNamespace(
            model=SimpleNamespace(model="openai/test"),
            messages=[],
            tools=[SimpleNamespace(name="read_item"), SimpleNamespace(name="delete_item")],
            override=lambda **values: SimpleNamespace(**values),
        )
        sync_mw.wrap_model_call(sync_req, lambda _req: SimpleNamespace(result=[]))
        with self.assertRaisesRegex(ModelLifecycleError, "delete_item"):
            sync_mw.wrap_tool_call(
                SimpleNamespace(tool_call={"name": "delete_item"}, tool=None),
                lambda _req: "should-not-run",
            )


if __name__ == "__main__":
    unittest.main()

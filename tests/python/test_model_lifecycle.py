
from _framework_testing import build_for_framework
import asyncio
import copy
from harnest.frameworks.adk.lowering import build_agent
import sys
import types
from typing import Any
import unittest
from unittest.mock import patch

from harnest.agent import Agent
from harnest.model import (
    DeferredModel,
    LiteLLMLifecycle,
    LiteLLMModel,
    _FailClosedCompileLifecycle,
    _LazyFactoryLifecycle,
)
from harnest.model_lifecycle import (
    _LifecycleLiteLLMClient,
    _annotate_anthropic_prompt_cache,
    _attach_lifecycle_resource,
    close_litellm_lifecycles,
)


class _Delegate:
    def __init__(self, *, error=None):
        self.calls = []
        self.error = error

    async def acompletion(self, **kwargs):
        self.calls.append(kwargs)
        if self.error is not None:
            raise self.error
        return {"answer": "raw"}

    def completion(self, **kwargs):
        self.calls.append(kwargs)
        if self.error is not None:
            raise self.error
        return {"answer": "raw"}


class _AsyncLifecycle(LiteLLMLifecycle):
    def __init__(self, name="transport"):
        self.events = []
        self.transport = types.SimpleNamespace(name=name, mtls=True)

    async def create_transport(self, context):
        self.events.append(("create", context.framework, context.transport))
        await asyncio.sleep(0)
        return self.transport

    async def before_request(self, request, context):
        self.events.append(("before", context.transport))
        request["extra_headers"] = {"X-Team": "platform"}
        return request

    async def after_response(self, response, context):
        self.events.append(("after", context.transport))
        return {"wrapped": response}

    async def on_error(self, error, context):
        self.events.append(("error", str(error), context.transport))

    async def close(self, context):
        self.events.append(("close", context.transport))


class _SyncLifecycle(LiteLLMLifecycle):
    def __init__(self):
        self.events = []

    def before_request(self, request, context):
        self.events.append("before")
        request["temperature"] = 0

    def after_response(self, response, context):
        self.events.append("after")
        return response

    def close(self, context):
        self.events.append("close")


class _StreamDelegate(_Delegate):
    def __init__(self, *, stream_error=None):
        super().__init__()
        self.stream_error = stream_error

    async def acompletion(self, **kwargs):
        self.calls.append(kwargs)

        async def generate():
            yield {"delta": "one"}
            if self.stream_error is not None:
                raise self.stream_error
            yield {"delta": "two"}

        return generate()

    def completion(self, **kwargs):
        self.calls.append(kwargs)

        def generate():
            yield {"delta": "one"}
            if self.stream_error is not None:
                raise self.stream_error
            yield {"delta": "two"}

        return generate()


class LiteLLMLifecycleTests(unittest.TestCase):
    def test_async_lifecycle_orders_hooks_injects_transport_and_closes(self):
        async def exercise():
            lifecycle = _AsyncLifecycle()
            delegate = _Delegate()
            client = _LifecycleLiteLLMClient(
                delegate,
                lifecycle,
                model="openai/gpt-test",
                framework="adk",
            )
            first, second = await asyncio.gather(
                client.acompletion(model="openai/gpt-test", messages=[]),
                client.acompletion(model="openai/gpt-test", messages=[]),
            )
            await client.aclose()
            await client.aclose()
            return lifecycle, delegate, first, second

        lifecycle, delegate, first, second = asyncio.run(exercise())
        self.assertEqual(first, {"wrapped": {"answer": "raw"}})
        self.assertEqual(second, first)
        self.assertEqual(lifecycle.events[0], ("create", "adk", None))
        self.assertEqual([event[0] for event in lifecycle.events].count("create"), 1)
        self.assertEqual([event[0] for event in lifecycle.events].count("before"), 2)
        self.assertEqual([event[0] for event in lifecycle.events].count("after"), 2)
        self.assertEqual([event[0] for event in lifecycle.events].count("close"), 1)
        for call in delegate.calls:
            self.assertIs(call["client"], lifecycle.transport)
            self.assertEqual(call["extra_headers"], {"X-Team": "platform"})
        self.assertTrue(
            all(
                event[1] is lifecycle.transport
                for event in lifecycle.events
                if event[0] in {"before", "after", "close"}
            )
        )

    def test_error_hook_observes_delegate_failure(self):
        async def exercise():
            lifecycle = _AsyncLifecycle()
            client = _LifecycleLiteLLMClient(
                _Delegate(error=ValueError("gateway failed")),
                lifecycle,
                model="openai/gpt-test",
                framework="langgraph",
            )
            with self.assertRaisesRegex(ValueError, "gateway failed"):
                await client.acompletion(messages=[])
            return lifecycle

        lifecycle = asyncio.run(exercise())
        self.assertEqual([event[0] for event in lifecycle.events], ["create", "before", "error"])

    def test_async_stream_finishes_lifecycle_only_after_exhaustion(self):
        async def exercise():
            lifecycle = _AsyncLifecycle()
            client = _LifecycleLiteLLMClient(
                _StreamDelegate(),
                lifecycle,
                model="openai/gpt-test",
                framework="langgraph",
            )
            stream = await client.acompletion(messages=[], stream=True)
            self.assertNotIn("after", [event[0] for event in lifecycle.events])
            chunks = [chunk async for chunk in stream]
            self.assertEqual([event[0] for event in lifecycle.events][-1], "after")
            await client.aclose()
            return chunks, lifecycle

        chunks, lifecycle = asyncio.run(exercise())
        self.assertEqual(chunks, [{"delta": "one"}, {"delta": "two"}])
        self.assertEqual(
            [event[0] for event in lifecycle.events],
            ["create", "before", "after", "close"],
        )

    def test_async_stream_iteration_failure_notifies_error_without_after(self):
        async def exercise():
            lifecycle = _AsyncLifecycle()
            client = _LifecycleLiteLLMClient(
                _StreamDelegate(stream_error=ValueError("stream failed")),
                lifecycle,
                model="openai/gpt-test",
                framework="adk",
            )
            stream = await client.acompletion(messages=[], stream=True)
            with self.assertRaisesRegex(ValueError, "stream failed"):
                _ = [chunk async for chunk in stream]
            await client.aclose()
            return lifecycle

        lifecycle = asyncio.run(exercise())
        self.assertEqual(
            [event[0] for event in lifecycle.events],
            ["create", "before", "error", "close"],
        )

    def test_async_stream_cancellation_is_observed_and_propagated(self):
        class CancellationDelegate(_Delegate):
            async def acompletion(self, **kwargs):
                async def generate():
                    await asyncio.Event().wait()
                    yield None

                return generate()

        async def exercise():
            lifecycle = _AsyncLifecycle()
            client = _LifecycleLiteLLMClient(
                CancellationDelegate(),
                lifecycle,
                model="openai/gpt-test",
                framework="langgraph",
            )
            stream = await client.acompletion(messages=[], stream=True)
            reading = asyncio.create_task(stream.__anext__())
            await asyncio.sleep(0)
            reading.cancel()
            with self.assertRaises(asyncio.CancelledError):
                await reading
            await client.aclose()
            return lifecycle

        lifecycle = asyncio.run(exercise())
        self.assertEqual(
            [event[0] for event in lifecycle.events],
            ["create", "before", "error", "close"],
        )

    def test_sync_stream_success_and_failure_have_terminal_hooks(self):
        success_lifecycle = _SyncLifecycle()
        success = _LifecycleLiteLLMClient(
            _StreamDelegate(),
            success_lifecycle,
            model="openai/gpt-test",
            framework="langgraph",
        )
        self.assertEqual(
            list(success.completion(messages=[], stream=True)),
            [{"delta": "one"}, {"delta": "two"}],
        )
        self.assertEqual(success_lifecycle.events, ["before", "after"])

        failure_lifecycle = _SyncLifecycle()
        failure = _LifecycleLiteLLMClient(
            _StreamDelegate(stream_error=ValueError("stream failed")),
            failure_lifecycle,
            model="openai/gpt-test",
            framework="langgraph",
        )
        with self.assertRaisesRegex(ValueError, "stream failed"):
            list(failure.completion(messages=[], stream=True))
        self.assertEqual(failure_lifecycle.events, ["before"])

    def test_sync_hooks_are_supported_without_hidden_event_loop(self):
        lifecycle = _SyncLifecycle()
        delegate = _Delegate()
        client = _LifecycleLiteLLMClient(
            delegate,
            lifecycle,
            model="openai/gpt-test",
            framework="langgraph",
        )

        self.assertEqual(client.completion(messages=[]), {"answer": "raw"})
        client.close()

        self.assertEqual(delegate.calls[0]["temperature"], 0)
        self.assertEqual(lifecycle.events, ["before", "after", "close"])

    def test_async_hook_rejects_sync_execution_and_mixed_modes(self):
        async_client = _LifecycleLiteLLMClient(
            _Delegate(),
            _AsyncLifecycle(),
            model="openai/gpt-test",
            framework="langgraph",
        )
        with self.assertRaisesRegex(RuntimeError, "create_transport is async"):
            async_client.completion(messages=[])

        sync_client = _LifecycleLiteLLMClient(
            _Delegate(),
            _SyncLifecycle(),
            model="openai/gpt-test",
            framework="langgraph",
        )
        sync_client.completion(messages=[])
        with self.assertRaisesRegex(RuntimeError, "cannot mix"):
            asyncio.run(sync_client.acompletion(messages=[]))

    def test_async_close_can_retry_after_sync_rejection(self):
        class AsyncCloseLifecycle(_SyncLifecycle):
            async def close(self, context):
                self.events.append("close")

        lifecycle = AsyncCloseLifecycle()
        client = _LifecycleLiteLLMClient(
            _Delegate(),
            lifecycle,
            model="openai/gpt-test",
            framework="langgraph",
        )
        with self.assertRaisesRegex(RuntimeError, "close is async"):
            client.close()
        asyncio.run(client.aclose())
        asyncio.run(client.aclose())
        self.assertEqual(lifecycle.events, ["close"])

    def test_failed_async_close_is_retryable_and_success_is_idempotent(self):
        class RetryLifecycle(_SyncLifecycle):
            def __init__(self):
                super().__init__()
                self.close_calls = 0

            async def close(self, context):
                self.close_calls += 1
                if self.close_calls == 1:
                    raise ValueError("cleanup failed")

        async def exercise():
            lifecycle = RetryLifecycle()
            client = _LifecycleLiteLLMClient(
                _Delegate(),
                lifecycle,
                model="openai/gpt-test",
                framework="adk",
            )
            with self.assertRaisesRegex(ValueError, "cleanup failed"):
                await client.aclose()
            await client.aclose()
            await client.aclose()
            return lifecycle

        lifecycle = asyncio.run(exercise())
        self.assertEqual(lifecycle.close_calls, 2)

    def test_async_close_waits_for_transport_initialization_and_call(self):
        class BlockingLifecycle(_AsyncLifecycle):
            def __init__(self):
                super().__init__()
                self.started = asyncio.Event()
                self.release = asyncio.Event()

            async def create_transport(self, context):
                self.started.set()
                await self.release.wait()
                return await super().create_transport(context)

        async def exercise():
            lifecycle = BlockingLifecycle()
            client = _LifecycleLiteLLMClient(
                _Delegate(),
                lifecycle,
                model="openai/gpt-test",
                framework="adk",
            )
            call = asyncio.create_task(client.acompletion(messages=[]))
            await lifecycle.started.wait()
            closing = asyncio.create_task(client.aclose())
            await asyncio.sleep(0)
            self.assertFalse(closing.done())
            lifecycle.release.set()
            await call
            await closing
            return lifecycle

        lifecycle = asyncio.run(exercise())
        self.assertEqual([event[0] for event in lifecycle.events][-1], "close")

    def test_failed_transport_initialization_can_retry_without_leaking_state(self):
        class RetryTransportLifecycle(_AsyncLifecycle):
            def __init__(self):
                super().__init__()
                self.attempts = 0

            async def create_transport(self, context):
                self.attempts += 1
                if self.attempts == 1:
                    raise ValueError("transport unavailable")
                return await super().create_transport(context)

        async def exercise():
            lifecycle = RetryTransportLifecycle()
            client = _LifecycleLiteLLMClient(
                _Delegate(),
                lifecycle,
                model="openai/gpt-test",
                framework="langgraph",
            )
            with self.assertRaisesRegex(ValueError, "transport unavailable"):
                await client.acompletion(messages=[])
            result = await client.acompletion(messages=[])
            await client.aclose()
            return lifecycle, result

        lifecycle, result = asyncio.run(exercise())
        self.assertEqual(result, {"wrapped": {"answer": "raw"}})
        self.assertEqual(lifecycle.attempts, 2)

    def test_close_waits_until_returned_stream_is_released(self):
        async def exercise():
            lifecycle = _AsyncLifecycle()
            client = _LifecycleLiteLLMClient(
                _StreamDelegate(),
                lifecycle,
                model="openai/gpt-test",
                framework="langgraph",
            )
            stream = await client.acompletion(messages=[], stream=True)
            closing = asyncio.create_task(client.aclose())
            await asyncio.sleep(0)
            self.assertFalse(closing.done())
            await stream.aclose()
            await closing
            return lifecycle

        lifecycle = asyncio.run(exercise())
        self.assertEqual([event[0] for event in lifecycle.events][-1], "close")

    def test_transport_and_cleanup_are_isolated_per_built_adk_model(self):
        called_transports = []

        class FakeADKClient(_Delegate):
            async def acompletion(self, **kwargs):
                called_transports.append(kwargs["client"])
                return await super().acompletion(**kwargs)

        class FakeLiteLlm:
            def __init__(self, **kwargs):
                self.__dict__.update(kwargs)

        lite_llm = types.ModuleType("google.adk.models.lite_llm")
        lite_llm.LiteLlm = FakeLiteLlm
        lite_llm.LiteLLMClient = FakeADKClient
        modules = {"google.adk.models.lite_llm": lite_llm}
        first_lifecycle = _AsyncLifecycle("first")
        second_lifecycle = _AsyncLifecycle("second")

        with patch.dict(sys.modules, modules):
            first = build_for_framework(LiteLLMModel(
                "openai/gpt-test", lifecycle=first_lifecycle
            ), "adk")
            second = build_for_framework(LiteLLMModel(
                "openai/gpt-test", lifecycle=second_lifecycle
            ), "adk")

        async def exercise():
            await first.llm_client.acompletion(
                model="openai/gpt-test", messages=[], tools=[]
            )
            await second.llm_client.acompletion(
                model="openai/gpt-test", messages=[], tools=[]
            )
            await close_litellm_lifecycles(first)

        asyncio.run(exercise())
        self.assertEqual(called_transports, [first_lifecycle.transport, second_lifecycle.transport])
        self.assertEqual([event[0] for event in first_lifecycle.events][-1], "close")
        self.assertNotIn("close", [event[0] for event in second_lifecycle.events])

    def test_lifecycle_rejects_ambiguous_client_configuration(self):
        with self.assertRaisesRegex(ValueError, "cannot be configured together"):
            LiteLLMModel(
                "openai/gpt-test",
                lifecycle=_SyncLifecycle(),
                client=object(),
            )

    def test_request_hook_cannot_replace_owned_transport(self):
        class ReplacingLifecycle(_SyncLifecycle):
            def create_transport(self, context):
                return object()

            def before_request(self, request, context):
                request["client"] = object()
                return request

        client = _LifecycleLiteLLMClient(
            _Delegate(),
            ReplacingLifecycle(),
            model="openai/gpt-test",
            framework="langgraph",
        )
        with self.assertRaisesRegex(ValueError, "cannot replace"):
            client.completion(messages=[])

    def test_agent_owns_model_lifecycle_until_runtime_cleanup(self):
        class FakeADKClient(_Delegate):
            pass

        class Recording:
            def __init__(self, **kwargs):
                self.__dict__.update(kwargs)

        agents = types.ModuleType("google.adk.agents")
        agents.LlmAgent = Recording
        lite_llm = types.ModuleType("google.adk.models.lite_llm")
        lite_llm.LiteLlm = Recording
        lite_llm.LiteLLMClient = FakeADKClient
        lifecycle = _AsyncLifecycle()
        modules = {
            "google.adk.agents": agents,
            "google.adk.models.lite_llm": lite_llm,
        }

        with patch.dict(sys.modules, modules):
            built = build_agent(Agent(
                name="support",
                model=LiteLLMModel("openai/gpt-test", lifecycle=lifecycle),
                instruction="Help.",
            ))

        asyncio.run(close_litellm_lifecycles(built))
        self.assertEqual([event[0] for event in lifecycle.events], ["close"])

    def test_cleanup_continues_after_failure_and_surfaces_primary_error(self):
        calls = []

        class Resource:
            def __init__(self, name, error=None):
                self.name = name
                self.error = error

            async def aclose(self):
                calls.append(self.name)
                if self.error is not None:
                    raise self.error

        owner = types.SimpleNamespace()
        _attach_lifecycle_resource(owner, Resource("first", ValueError("first")))
        _attach_lifecycle_resource(owner, Resource("second", RuntimeError("second")))
        with self.assertRaisesRegex(RuntimeError, "second") as caught:
            asyncio.run(close_litellm_lifecycles(owner))
        self.assertEqual(calls, ["second", "first"])
        notes = getattr(caught.exception, "__notes__", ())
        if notes:
            self.assertIn("ValueError", notes[0])
            self.assertNotIn("first", notes[0])


class PromptCacheTransformerTests(unittest.TestCase):
    def test_annotates_system_and_final_messages(self):
        request = {
            "model": "anthropic/claude-3-5-sonnet",
            "messages": [
                {"role": "system", "content": "be helpful"},
                {"role": "user", "content": "hello"},
            ],
        }
        authored_messages = request["messages"]
        original = copy.deepcopy(authored_messages)
        messages = _annotate_anthropic_prompt_cache(request)["messages"]
        self.assertEqual(authored_messages, original)
        self.assertEqual(
            messages[0]["content"],
            [
                {
                    "type": "text",
                    "text": "be helpful",
                    "cache_control": {"type": "ephemeral"},
                }
            ],
        )
        self.assertEqual(
            messages[1]["content"],
            [
                {
                    "type": "text",
                    "text": "hello",
                    "cache_control": {"type": "ephemeral"},
                }
            ],
        )

    def test_annotates_blocks_without_duplicating_existing_breakpoint(self):
        request = {
            "model": "anthropic/claude-3-5-sonnet",
            "messages": [
                {
                    "role": "system",
                    "content": [
                        {
                            "type": "text",
                            "text": "sys",
                            "cache_control": {"type": "ephemeral"},
                        }
                    ],
                },
                {"role": "user", "content": [{"type": "text", "text": "hello"}]},
            ],
        }
        messages = _annotate_anthropic_prompt_cache(request)["messages"]
        self.assertEqual(
            messages[0]["content"],
            [
                {
                    "type": "text",
                    "text": "sys",
                    "cache_control": {"type": "ephemeral"},
                }
            ],
        )
        self.assertEqual(
            messages[1]["content"],
            [
                {
                    "type": "text",
                    "text": "hello",
                    "cache_control": {"type": "ephemeral"},
                }
            ],
        )

    def test_ignores_missing_or_empty_messages(self):
        self.assertEqual(
            _annotate_anthropic_prompt_cache({"model": "anthropic/x"}),
            {"model": "anthropic/x"},
        )
        self.assertEqual(
            _annotate_anthropic_prompt_cache(
                {"model": "anthropic/x", "messages": []}
            ),
            {"model": "anthropic/x", "messages": []},
        )

class PromptCacheControllerTests(unittest.TestCase):
    def test_transformers_run_before_authored_hook(self):
        class HookLifecycle(LiteLLMLifecycle):
            def before_request(self, request, context):
                request["messages"].append(
                    {"role": "user", "content": "from-hook"}
                )
                return request

        def transformer(request):
            request["messages"] = [{"role": "user", "content": "transformed"}]
            return request

        async def exercise():
            delegate = _Delegate()
            client = _LifecycleLiteLLMClient(
                delegate,
                HookLifecycle(),
                model="anthropic/x",
                framework="adk",
                request_transformers=(transformer,),
            )
            await client.acompletion(model="anthropic/x", messages=[])
            await client.aclose()
            return delegate

        delegate = asyncio.run(exercise())
        self.assertEqual(
            delegate.calls[0]["messages"],
            [
                {"role": "user", "content": "transformed"},
                {"role": "user", "content": "from-hook"},
            ],
        )


class DeferredModelLifecycleTests(unittest.TestCase):
    """Verify compile-time fail-closed and lazy-factory LiteLLM lifecycle contracts."""

    def test_fail_closed_compile_lifecycle_rejects_sync_and_async_inference(self) -> None:
        """Compile placeholders must fail before touching any delegate or transport."""

        sync_delegate = _Delegate()
        sync_client = _LifecycleLiteLLMClient(
            sync_delegate,
            _FailClosedCompileLifecycle(),
            model="openai/deferred",
            framework="adk",
        )
        with self.assertRaisesRegex(RuntimeError, "compile-time placeholder"):
            sync_client.completion(model="openai/deferred", messages=[])
        sync_client.close()
        self.assertEqual(sync_delegate.calls, [])

        async_delegate = _Delegate()
        async_client = _LifecycleLiteLLMClient(
            async_delegate,
            _FailClosedCompileLifecycle(),
            model="openai/deferred",
            framework="langgraph",
        )
        with self.assertRaisesRegex(RuntimeError, "compile-time placeholder"):
            asyncio.run(async_client.acompletion(model="openai/deferred", messages=[]))
        # Closing a compile placeholder without ever invoking it must remain a clean no-op.
        asyncio.run(async_client.aclose())
        self.assertEqual(async_delegate.calls, [])

    def test_lazy_lifecycle_close_before_inference_never_calls_factory(self) -> None:
        """Startup followed by shutdown without inference must never invoke the factory."""

        calls = 0

        def factory() -> LiteLLMModel:
            """Count factory calls to confirm shutdown stays lazy."""

            nonlocal calls
            calls += 1
            return LiteLLMModel("openai/real", api_key="secret")

        client = _LifecycleLiteLLMClient(
            _Delegate(),
            _LazyFactoryLifecycle(factory, placeholder="openai/deferred"),
            model="openai/deferred",
            framework="langgraph",
        )
        asyncio.run(client.aclose())
        self.assertEqual(calls, 0)

    def test_lazy_lifecycle_delegates_async_inner_lifecycle_and_rewrites_request(self) -> None:
        """Lazy resolution must adopt model, endpoint, key, options, and inner hooks."""

        inner = _AsyncLifecycle("gateway-transport")
        factory_calls = 0

        def factory() -> LiteLLMModel:
            """Build a gateway-configured LiteLLMModel with an async lifecycle."""

            nonlocal factory_calls
            factory_calls += 1
            return LiteLLMModel(
                "openai/team/real",
                api_base="https://gw.invalid/v1",
                api_key="gw-key",
                temperature=0.2,
                extra_headers={"X-App": "demo"},
                lifecycle=inner,
            )

        async def exercise() -> tuple[_Delegate, Any, Any]:
            """Run two concurrent completions and close the lazy lifecycle client."""

            delegate = _Delegate()
            client = _LifecycleLiteLLMClient(
                delegate,
                _LazyFactoryLifecycle(factory, placeholder="openai/deferred"),
                model="openai/deferred",
                framework="adk",
            )
            first, second = await asyncio.gather(
                client.acompletion(
                    model="openai/deferred",
                    api_key="unused",
                    temperature=None,
                    messages=[{"role": "user", "content": "hi"}],
                ),
                client.acompletion(
                    model="openai/deferred",
                    api_key="unused",
                    temperature=None,
                    messages=[{"role": "user", "content": "hi"}],
                ),
            )
            await client.aclose()
            return delegate, first, second

        delegate, first, second = asyncio.run(exercise())
        self.assertEqual(factory_calls, 1)
        self.assertEqual(first, {"wrapped": {"answer": "raw"}})
        self.assertEqual(second, first)
        self.assertEqual([event[0] for event in inner.events], ["create", "before", "after", "before", "after", "close"])
        for call in delegate.calls:
            self.assertEqual(call["model"], "openai/team/real")
            self.assertEqual(call["api_base"], "https://gw.invalid/v1")
            self.assertEqual(call["api_key"], "gw-key")
            self.assertEqual(call["temperature"], 0.2)
            self.assertIs(call["client"], inner.transport)
            self.assertEqual(call["extra_headers"], {"X-Team": "platform"})

    def test_lazy_lifecycle_supports_sync_in_place_hooks_and_anthropic_prompt_cache(self) -> None:
        """Sync inner hooks returning None must keep rewritten request and prompt-cache edits."""

        inner = _SyncLifecycle()
        delegate = _Delegate()
        client = _LifecycleLiteLLMClient(
            delegate,
            _LazyFactoryLifecycle(
                lambda: DeferredModel(
                    lambda: LiteLLMModel(
                        "anthropic/claude-sonnet-4-20250514",
                        api_base="https://gw.invalid/v1",
                        lifecycle=inner,
                    )
                ),
                placeholder="openai/deferred",
            ),
            model="openai/deferred",
            framework="langgraph",
        )
        result = client.completion(
            model="openai/deferred",
            api_key="unused",
            messages=[
                {"role": "system", "content": "be helpful"},
                {"role": "user", "content": "hello"},
            ],
        )
        client.close()
        self.assertEqual(result, {"answer": "raw"})
        self.assertEqual(inner.events, ["before", "after", "close"])
        sent = delegate.calls[0]
        self.assertEqual(sent["model"], "anthropic/claude-sonnet-4-20250514")
        self.assertEqual(sent["api_base"], "https://gw.invalid/v1")
        # The synthetic placeholder key must not leak when the resolved model omits api_key.
        self.assertNotIn("api_key", sent)
        self.assertEqual(sent["temperature"], 0)
        self.assertEqual(sent["messages"][0]["content"][0]["cache_control"], {"type": "ephemeral"})

    def test_lazy_lifecycle_supports_explicit_client_and_retries_after_factory_failure(self) -> None:
        """Factory failures fail closed without poisoning state; explicit client is preserved."""

        attempts = 0
        explicit_client = object()

        def flaky_factory() -> LiteLLMModel:
            """Fail on the first attempt and return a model with an explicit client on retry."""

            nonlocal attempts
            attempts += 1
            # Simulate missing runtime configuration on the first inference call.
            if attempts == 1:
                raise ValueError("missing GATEWAY_URL")
            return LiteLLMModel("openai/real", client=explicit_client)

        delegate = _Delegate()
        client = _LifecycleLiteLLMClient(
            delegate,
            _LazyFactoryLifecycle(flaky_factory, placeholder="openai/deferred"),
            model="openai/deferred",
            framework="adk",
        )
        with self.assertRaisesRegex(ValueError, "missing GATEWAY_URL"):
            asyncio.run(client.acompletion(model="openai/deferred", api_key="unused", messages=[]))
        self.assertEqual(delegate.calls, [])

        result = asyncio.run(client.acompletion(model="openai/deferred", api_key="unused", messages=[]))
        self.assertEqual(result, {"answer": "raw"})
        self.assertEqual(attempts, 2)
        self.assertIs(delegate.calls[0]["client"], explicit_client)
        self.assertEqual(delegate.calls[0]["model"], "openai/real")

    def test_lazy_lifecycle_rejects_non_litellm_factory_return_value(self) -> None:
        """Lazy mode rejects arbitrary non-LiteLLM objects with a clear TypeError."""

        client = _LifecycleLiteLLMClient(
            _Delegate(),
            _LazyFactoryLifecycle(lambda: 123, placeholder="openai/deferred"),
            model="openai/deferred",
            framework="adk",
        )
        with self.assertRaisesRegex(TypeError, "LiteLLMModel or model name"):
            asyncio.run(client.acompletion(model="openai/deferred", messages=[]))


if __name__ == "__main__":
    unittest.main()

"""Verify graceful degradation, BYO-OTel support, and actionable errors for optional extras."""

from __future__ import annotations

import os
from pathlib import Path
import subprocess
import sys
import textwrap
import unittest


_REPO_ROOT = Path(__file__).resolve().parents[2]
_SRC_ROOT = _REPO_ROOT / "src"
_TESTS_ROOT = _REPO_ROOT / "tests" / "python"


def _run_with_blocked_imports(
    blocked_prefixes: tuple[str, ...],
    script: str,
    *,
    extra_env: dict[str, str] | None = None,
) -> subprocess.CompletedProcess[str]:
    """Run one Python verification script in a clean subprocess blocking selected import roots."""

    # Wrap existing meta_path finders so blocked prefixes return None from find_spec,
    # matching Python's exact behavior when a distribution is not installed (including
    # libraries like FastAPI that probe availability via importlib.util.find_spec).
    bootstrap = textwrap.dedent(
        f"""
        import sys

        _BLOCKED = {blocked_prefixes!r}

        def _is_blocked(fullname):
            return any(
                fullname == prefix or fullname.startswith(prefix + ".")
                for prefix in _BLOCKED
            )

        class _FilteringFinder:
            def __init__(self, wrapped):
                self._wrapped = wrapped

            def find_spec(self, fullname, path=None, target=None):
                if _is_blocked(fullname):
                    return None
                return self._wrapped.find_spec(fullname, path, target)

            def __getattr__(self, name):
                return getattr(self._wrapped, name)

        sys.meta_path[:] = [_FilteringFinder(finder) for finder in sys.meta_path]
        """
    )
    env = os.environ.copy()
    env["PYTHONPATH"] = os.pathsep.join((str(_SRC_ROOT), str(_TESTS_ROOT)))
    # Strip ambient OTel variables so each test controls its exact environment.
    for key in list(env):
        if key.startswith(("OTEL_", "HARNEST_OTEL_")):
            env.pop(key, None)
    if extra_env:
        env.update(extra_env)
    return subprocess.run(
        [sys.executable, "-c", bootstrap + "\n" + textwrap.dedent(script)],
        cwd=str(_REPO_ROOT),
        env=env,
        text=True,
        capture_output=True,
        check=False,
    )


class OptionalDependencyTests(unittest.TestCase):
    """Exercise runtime behavior when optional telemetry, A2A, and cron extras are absent."""

    def _assert_script_passes(
        self,
        blocked: tuple[str, ...],
        script: str,
        *,
        extra_env: dict[str, str] | None = None,
    ) -> None:
        """Fail with full subprocess stdout/stderr if an isolated import scenario fails."""

        result = _run_with_blocked_imports(blocked, script, extra_env=extra_env)
        if result.returncode != 0:
            self.fail(
                f"subprocess failed (exit {result.returncode}):\n"
                f"STDOUT:\n{result.stdout}\nSTDERR:\n{result.stderr}"
            )

    def test_noop_telemetry_and_tracing_without_opentelemetry(self) -> None:
        """Telemetry, tracing, logging, and eval exports work cleanly without opentelemetry."""

        self._assert_script_passes(
            ("opentelemetry",),
            """
            import asyncio
            from contextlib import redirect_stderr
            from io import StringIO
            import json
            from types import SimpleNamespace

            from harnest._eval_exports import trace_ids
            from harnest.decision_runtime import StatusCode
            from harnest.logging import get_logger
            from harnest.telemetry import configure_observability, instrument_fastapi
            from harnest.tracing import current_trace_ids, get_tracer, span, traced

            with StringIO() as buf, redirect_stderr(buf):
                state = configure_observability("minimal", framework="adk")
                assert state.enabled is False
                assert state.tracer_provider is None
                # Use a lightweight app stub so this test isolates Harnest even on FastAPI builds
                # that depend on opentelemetry-api directly.
                instrument_fastapi(SimpleNamespace(router=SimpleNamespace(lifespan_context=None)), state)

                with span("work.item", component="test") as current:
                    assert current.is_recording() is False
                    current.set_attribute("k", "v")
                    current.set_status(StatusCode.ERROR)
                    assert current_trace_ids() == (None, None)
                    assert trace_ids() == (None, None)
                    get_logger("demo").info("hello.world")

                payload = json.loads(buf.getvalue().strip())
                assert payload["event"] == "hello.world"
                assert "traceId" not in payload

            @traced("sync.op")
            def double(value: int) -> int:
                return value * 2

            @traced("async.op")
            async def triple(value: int) -> int:
                return value * 3

            assert double(4) == 8
            assert asyncio.run(triple(4)) == 12
            assert get_tracer("custom").start_span("s").is_recording() is False
            """,
            extra_env={"HARNEST_LOG_CONSOLE": "true"},
        )

    def test_explicit_telemetry_export_without_otel_raises_actionable_error(self) -> None:
        """Requesting Harnest OTel export without opentelemetry directs users to harnest[telemetry]."""

        self._assert_script_passes(
            ("opentelemetry",),
            """
            from types import SimpleNamespace
            from harnest.telemetry import TelemetryExporterError, configure_observability

            try:
                configure_observability("demo", framework="adk")
            except TelemetryExporterError as exc:
                assert isinstance(exc, RuntimeError)
                assert "harnest[telemetry]" in str(exc), str(exc)
            else:
                raise AssertionError("expected TelemetryExporterError for OTLP env without OTel")

            def missing_sdk_factory():
                from opentelemetry.sdk.trace.export import ConsoleSpanExporter
                return ConsoleSpanExporter()

            try:
                configure_observability(
                    "demo",
                    framework="adk",
                    exporter_factories=(SimpleNamespace(callback=missing_sdk_factory, identity="t.py:1"),),
                )
            except TelemetryExporterError as exc:
                assert "harnest[telemetry]" in str(exc), str(exc)
            else:
                raise AssertionError("expected TelemetryExporterError for factory missing OTel")
            """,
            extra_env={"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:4318"},
        )

    def test_byo_otel_preserves_user_provider_without_harnest_sdk_or_fastapi_instrumentor(
        self,
    ) -> None:
        """A team-owned TracerProvider works when only opentelemetry-api is installed."""

        self._assert_script_passes(
            (
                "opentelemetry.sdk",
                "opentelemetry.exporter",
                "opentelemetry.instrumentation",
            ),
            """
            from contextlib import contextmanager
            from fastapi import FastAPI
            from opentelemetry import trace

            from harnest.telemetry import configure_observability, instrument_fastapi
            from harnest.tracing import span

            recorded = []

            class _TeamSpan:
                def is_recording(self):
                    return True

            class _TeamTracer:
                def __init__(self, name):
                    self.name = name

                @contextmanager
                def start_as_current_span(self, name, **kwargs):
                    recorded.append((self.name, name, kwargs.get("attributes")))
                    yield _TeamSpan()

            class _TeamTracerProvider(trace.TracerProvider):
                def get_tracer(self, instrumenting_module_name, *args, **kwargs):
                    return _TeamTracer(instrumenting_module_name)

            team_provider = _TeamTracerProvider()
            trace.set_tracer_provider(team_provider)

            state = configure_observability(
                "byo-agent",
                framework="adk",
                set_global_providers=True,
            )
            # Harnest must preserve the team's provider and skip absent FastAPI instrumentation.
            assert trace.get_tracer_provider() is team_provider
            assert state.tracer_provider is team_provider
            assert state.owns_tracer_provider is False
            instrument_fastapi(FastAPI(), state)

            with span("team.work", owner="platform"):
                pass

            assert recorded == [("harnest.agent", "team.work", {"owner": "platform"})], recorded
            """,
            extra_env={"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:4318"},
        )

    def test_byo_otel_emits_spans_even_when_harnest_telemetry_disabled(self) -> None:
        """Without Harnest OTLP config, spans still flow to a team's active TracerProvider."""

        self._assert_script_passes(
            (
                "opentelemetry.sdk",
                "opentelemetry.exporter",
                "opentelemetry.instrumentation",
            ),
            """
            from contextlib import contextmanager
            from opentelemetry import trace

            from harnest.telemetry import configure_observability
            from harnest.tracing import span

            recorded = []

            class _TeamTracer:
                @contextmanager
                def start_as_current_span(self, name, **kwargs):
                    recorded.append(name)
                    yield object()

            class _TeamTracerProvider(trace.TracerProvider):
                def get_tracer(self, *args, **kwargs):
                    return _TeamTracer()

            state = configure_observability("byo-late", framework="adk")
            assert state.enabled is False
            trace.set_tracer_provider(_TeamTracerProvider())

            with span("late.registered"):
                pass

            assert recorded == ["late.registered"], recorded
            """,
        )

    def test_a2a_disabled_by_default_and_clear_error_when_enabled_without_sdk(
        self,
    ) -> None:
        """Minimal HTTP apps work without a2a-sdk, while enabling A2A gives a clear install hint."""

        self._assert_script_passes(
            ("a2a",),
            """
            import asyncio
            from harnest.a2a import A2AClient, A2AClientError, RemoteAgent
            from harnest.neutral_runtime import create_neutral_app
            from test_neutral_runtime import FakeDriver

            # Default server creation must never require a2a-sdk.
            app = create_neutral_app(FakeDriver())
            assert app is not None

            # Enabling A2A routes without a2a-sdk fails with an actionable RuntimeError.
            try:
                create_neutral_app(FakeDriver(), a2a_enabled=True)
            except RuntimeError as exc:
                message = str(exc)
                assert "harnest[a2a]" in message and "a2a-sdk" in message, message
            else:
                raise AssertionError("expected RuntimeError when a2a_enabled=True without a2a-sdk")

            # Importing harnest.a2a works, while connecting raises A2AClientError (RuntimeError).
            remote = RemoteAgent(name="partner", card_url="http://localhost:9000/card.json")
            assert remote.name == "partner"
            client = A2AClient("http://localhost:9000/card.json")
            try:
                asyncio.run(client.connect())
            except A2AClientError as exc:
                message = str(exc)
                assert "harnest[a2a]" in message and "a2a-sdk" in message, message
            else:
                raise AssertionError("expected A2AClientError when connecting without a2a-sdk")
            finally:
                asyncio.run(client.close())

            # Task-store adapter import also surfaces the optional extra requirement clearly.
            try:
                import harnest.runtime_a2a_store  # noqa: F401
            except RuntimeError as exc:
                message = str(exc)
                assert "harnest[a2a]" in message and "a2a-sdk" in message, message
            else:
                raise AssertionError("expected RuntimeError for runtime_a2a_store without a2a-sdk")
            """,
        )

    def test_cron_evaluation_without_croniter_raises_actionable_error(self) -> None:
        """Authoring cron declarations works without croniter, while evaluation hints harnest[cron]."""

        self._assert_script_passes(
            ("croniter",),
            """
            from harnest.cron import Cron, CronUnavailableError, _matches_schedule
            from harnest.runtime_cron_store import next_occurrence
            from harnest.task import task

            @task
            def digest() -> str:
                '''Return a deterministic scheduled digest.'''
                return "ok"

            declared = Cron("0 9 * * *", task=digest)
            assert declared.schedule == "0 9 * * *"

            for call in (
                lambda: _matches_schedule("0 9 * * *", 0),
                lambda: next_occurrence("0 9 * * *", 0.0),
            ):
                try:
                    call()
                except CronUnavailableError as exc:
                    assert isinstance(exc, RuntimeError)
                    message = str(exc)
                    assert "harnest[cron]" in message and "croniter" in message, message
                else:
                    raise AssertionError("expected CronUnavailableError without croniter")
            """,
        )


if __name__ == "__main__":
    unittest.main()

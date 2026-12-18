"""Exercise reusable judges across typed routing, custom providers and retained scores."""

from __future__ import annotations

import asyncio
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import AsyncMock, patch

from harnest import decisions as d, evals, judges
from harnest.evals import CaptureRecord
from harnest.evals import metric


TRIAGE = d.DecisionDefinition(
    "triage",
    "2",
    (
        d.Choice(
            "team",
            "Choose a team for input.",
            {"billing": "Invoices", "other": "Other"},
        ),
        d.Score("quality", "Rate answer.", ("wrong", "partial", "correct")),
        d.Predicate("ready", "Can we proceed?"),
    ),
)
ROUTES = d.ChoicePolicy(
    "team",
    {
        "billing": d.DecisionOutcome(d.DecisionAction.ROUTE, "invoice_agent"),
        "other": d.DecisionOutcome(d.DecisionAction.REVIEW),
    },
)
ENV = {"OPENAI_MODEL": "team/small", "OPENAI_BASE_URL": "https://gateway.invalid/v1"}


def registry(provider):
    """Use a single versioned binding for both routing and evaluation."""
    return d.Decisions(
        providers={"local": provider},
        bindings=(
            d.DecisionBinding(
                TRIAGE,
                "local",
                ROUTES,
                on_error=d.DecisionOutcome(d.DecisionAction.REVIEW),
            ),
        ),
    )


def response(text):
    return SimpleNamespace(
        choices=[SimpleNamespace(message=SimpleNamespace(content=text))]
    )


class BoundJudgeTests(unittest.IsolatedAsyncioTestCase):
    """Keep checks reusable without a registry, provider credentials or scoring infrastructure."""

    async def test_rule_and_retained_turn_share_only_approved_state(self):
        seen = []

        @judges.Judge.function("steps", version="v2", metered=False)
        def steps(state):
            seen.append(state)
            return "billing" in state["answer"]

        state = {"input": "invoice", "answer": "billing"}
        with patch.dict(os.environ, {}, clear=True):
            self.assertEqual(await steps.evaluate(state), judges.Judgment(True, 1))
            self.assertEqual(await steps.score(state), 1)
            turn = CaptureRecord("row", datetime.now(timezone.utc).isoformat(), "agent", "turn", ("rule",),
                                 "completed", "private", "private", content="redacted")
            metrics = [evals.Metric.from_judge(steps), evals.Metric("alias", steps)]
            results = await evals.evaluate_capture(
                turn, metrics=metrics, project=lambda e: evals.Evidence("invoice", "billing")
            )
            self.assertEqual([result.score for result in results], [1, 1])
            self.assertEqual(results[0].version, "v2")
            hidden = await evals.evaluate_capture(turn, metrics=metrics, project=lambda e: None)
            self.assertEqual(hidden[0].status, "missing_evidence")
        self.assertEqual(seen, [state] * 4)

    async def test_async_check_preserves_native_values_and_abstention(self):
        answer = judges.Judgment("review", 0.3, 0.99)
        check = AsyncMock(side_effect=[answer, None, 0.8])
        judge = judges.Judge.function("routing", check)
        self.assertTrue(judge.metered)
        self.assertEqual(await judge.evaluate({}), answer)
        self.assertIsNone(await judge.score({}))
        self.assertEqual(await judge.score({}), 0.8)
        self.assertEqual(check.await_count, 3)

    async def test_exhausted_metered_budget_keeps_local_scores(self):
        """Both metric declarations honor projection and the same per-judge cost policy."""
        turn = CaptureRecord("row", datetime.now(timezone.utc).isoformat(), "agent", "turn", ("rule",),
                             "completed", "question", "reply", content="redacted")
        local = judges.Judge.function("steps", lambda state: 0.4, metered=False)
        remote = AsyncMock(return_value=1)
        store = SimpleNamespace(reserve_call=AsyncMock(return_value=False))
        metrics = [evals.Metric("remote", judges.Judge.function("service", remote)),
                   evals.Metric.from_judge(local)]
        blocked, scored = await evals.evaluate_capture(
            turn, metrics=metrics, project=lambda text: text, store=store, max_calls_per_day=1
        )
        self.assertEqual((blocked.status, scored.score), ("budget", 0.4))
        store.reserve_call.assert_awaited_once()
        remote.assert_not_awaited()

    async def test_invalid_values_errors_and_cancellation(self):
        for value in ("private", float("inf"), float("nan"), 1.1, -1):
            with self.subTest(value=value), self.assertRaises(judges.JudgeError):
                await judges.Judge.function("quality", lambda state: value).evaluate({})
        for error in (RuntimeError("private"), TimeoutError("private")):
            with self.assertRaises(judges.JudgeError) as raised:
                await judges.Judge.function("quality", AsyncMock(side_effect=error)).score({})
            self.assertNotIn("private", str(raised.exception))
        with self.assertRaises(asyncio.CancelledError):
            await judges.Judge.function("quality", AsyncMock(side_effect=asyncio.CancelledError)).score({})

    async def test_llm_resolves_configuration_lazily(self):
        with patch.dict(os.environ, {}, clear=True):
            judge = judges.Judge.llm("quality", rubric="Rate the answer.", version="v2")
            os.environ.update(ENV)
            with patch.object(judges.Judge, "_request", return_value="0.7") as request:
                self.assertEqual(await judge.score({"answer": "ok"}), 0.7)
                request.assert_awaited_once()

    async def test_typed_adapters_keep_confidence_separate_and_require_scoring_target(self):
        provider = d.FixtureDecisionProvider({
            ("team", "1"): d.DecisionResponse({"team": d.ChoiceResult("billing", confidence=0.7)}),
            ("quality", "1"): d.DecisionResponse({"quality": d.ScoreResult(1, confidence=0.6)}),
            ("ready", "1"): d.DecisionResponse({"ready": d.PredicateResult(0.8)}),
        }, capabilities=d.DecisionCapabilities(frozenset(d.QuestionKind), confidence=True))
        args = dict(provider=provider, instructions="Check the answer.")
        options = {"billing": "Billing", "other": "Other"}
        route = judges.Judge.choice("team", options=options, **args)
        self.assertEqual(await route.evaluate({}), judges.Judgment("billing", None, 0.7))
        for register in (metric, evals.Metric.from_judge):
            with self.assertRaisesRegex(ValueError, "expected"):
                register(route)
        scored = judges.Judge.choice("team", options=options, expected="other", **args)
        self.assertEqual(await scored.evaluate({}), judges.Judgment("billing", 0, 0.7))
        levels = judges.Judge.levels("quality", levels=("missing", "partial", "complete"), **args)
        self.assertEqual(await levels.evaluate({}), judges.Judgment(1, 0.5, 0.6))
        self.assertEqual(await judges.Judge.predicate("ready", **args).score({}), 0.8)


class JudgeTests(unittest.IsolatedAsyncioTestCase):
    def test_openai_configuration_is_required_and_model_override_keeps_endpoint(self):
        self.assertIs(evals.Judge, judges.Judge)
        with patch.dict(os.environ, {}, clear=True):
            with self.assertRaisesRegex(ValueError, "OPENAI_MODEL"):
                judges.Judge(rubric="Rate")
            with self.assertRaisesRegex(ValueError, "OPENAI_BASE_URL"):
                judges.Judge("team/large", "Rate")
            os.environ.update(ENV)
            self.assertEqual(judges.Judge().model, "openai/team/small")
            self.assertEqual(
                judges.Judge("openai/team/large", "Rate").model, "openai/team/large"
            )
            with self.assertRaisesRegex(ValueError, "rubric"):
                evals.Metric("quality", judges.Judge())

    async def test_one_shared_provider_supports_typed_routing_and_rubric_scoring(self):
        with patch.dict(os.environ, ENV, clear=True):
            judge = judges.Judge(rubric="Check usefulness.", version="3")
        client = AsyncMock(
            side_effect=[
                response('{"team":"billing","quality":1,"ready":0.7}'),
                response("0.8"),
                response("null"),
            ]
        )
        with patch.dict(sys.modules, {"litellm": SimpleNamespace(acompletion=client)}):
            result = await registry(judge).evaluate(
                "triage", {"input": [{"message": "Invoice"}]}
            )
            self.assertEqual(result.outcome.route, "invoice_agent")
            self.assertEqual(result.provider_version, "3")
            self.assertEqual(result.response.answers["quality"], d.ScoreResult(1))
            self.assertEqual(result.response.answers["ready"], d.PredicateResult(0.7))
            self.assertEqual(await judge.score({"answer": "example"}), 0.8)
            self.assertIsNone(await judge.score({"answer": ""}))
        options = client.await_args_list[0].kwargs
        self.assertEqual(options["api_key"], "not-required")
        self.assertEqual(options["api_base"], ENV["OPENAI_BASE_URL"])
        self.assertNotIn("tools", options)
        self.assertNotIn("invoice_agent", str(options))
        self.assertEqual(
            json.loads(options["messages"][1]["content"]),
            {"input": [{"message": "Invoice"}]},
        )

    async def test_default_token_limit_grows_with_the_questions(self):
        questions = tuple(d.Predicate(f"skill_{index}", "Needed?") for index in range(30))
        definition = d.DecisionDefinition("many", "1", questions)
        answers = json.dumps({question.name: 0.5 for question in questions})
        limits = []
        for judge_options in ({}, {"max_tokens": 200}):
            with patch.dict(os.environ, ENV, clear=True):
                judge = judges.Judge(rubric="Rate", **judge_options)
            client = AsyncMock(side_effect=[response(answers), response("0.8")])
            with patch.dict(sys.modules, {"litellm": SimpleNamespace(acompletion=client)}):
                await judge.evaluate(d.DecisionRequest(definition, {"input": "x"}))
                await judge.score({"answer": "x"})
            limits.append([call.kwargs["max_tokens"] for call in client.await_args_list])
        self.assertGreater(limits[0][0], 1000)
        self.assertEqual(limits[0][1], 64)
        self.assertEqual(limits[1], [200, 200])

    async def test_reject_invalid_answers_without_leaking_content_or_routing(self):
        with patch.dict(os.environ, ENV):
            judge = judges.Judge(rubric="Score")
        decisions = registry(judge)
        for raw in (
            '{"team":"billing"}',
            '{"team":"private","ready":0.5,"quality":1}',
            '{"team":"billing","team":"other","ready":0.3,"quality":1}',
            '{"team":"billing","ready":true,"quality":1}',
            '{"team":"billing","quality":3,"ready":0.5}',
            '{"team":"billing","quality":1,"ready":0.5,"extra":"private"}',
        ):
            with (
                self.subTest(raw=raw),
                patch.object(judge, "_request", return_value=raw),
            ):
                result = await decisions.evaluate("triage", {"input": "private"})
                self.assertEqual(result.error, "invalid_response")
                self.assertEqual(result.outcome.action, d.DecisionAction.REVIEW)
                self.assertIsNone(result.response)
        for raw in ("true", "NaN", "1.1", "-1", '"0.3"', '{"value":1}', "private"):
            with (
                self.subTest(raw=raw),
                patch.object(judge, "_request", return_value=raw),
            ):
                with self.assertRaises(d.DecisionValidationError) as raised:
                    await judge.score({"answer": "private"})
                self.assertNotIn("private", str(raised.exception))

    async def test_provider_failures_timeout_and_cancellation_are_distinct(self):
        with patch.dict(os.environ, ENV):
            judge = judges.Judge(rubric="Score")
        with patch.object(judge, "_request", side_effect=RuntimeError("private")):
            with self.assertRaises(d.DecisionProviderError) as raised:
                await judge.score({"input": "private"})
            self.assertNotIn("private", str(raised.exception))
            with self.assertRaises(d.DecisionProviderError):
                await judges.DecisionJudge(registry(judge), "triage", "quality").score(
                    {}
                )
        with patch.object(judge, "_request", side_effect=asyncio.TimeoutError):
            with self.assertRaises(d.DecisionTimeoutError):
                await judges.DecisionJudge(registry(judge), "triage", "ready").score({})
        with patch.object(judge, "_request", side_effect=asyncio.CancelledError):
            with self.assertRaises(asyncio.CancelledError):
                await registry(judge).evaluate("triage", {})

    async def test_custom_decision_provider_is_reusable_without_openai_credentials(
        self,
    ):
        provider = d.FixtureDecisionProvider(
            {
                ("triage", "2"): d.DecisionResponse(
                    {
                        "team": d.ChoiceResult("billing"),
                        "ready": d.PredicateResult(0.9),
                        "quality": d.ScoreResult(1),
                    }
                )
            },
            capabilities=d.DecisionCapabilities(
                frozenset(d.QuestionKind), batching=True
            ),
        )
        decisions = registry(provider)
        with patch.dict(os.environ, {}, clear=True):
            team = judges.DecisionJudge(decisions, "triage", "team", expected="billing")
            self.assertEqual((await team.evaluate({})).outcome.route, "invoice_agent")
            self.assertEqual(await team.score({}), 1)
            self.assertEqual(
                await judges.DecisionJudge(decisions, "triage", "quality").score({}),
                0.5,
            )
            self.assertEqual(
                await judges.DecisionJudge(decisions, "triage", "ready").score({}), 0.9
            )
            for question, expected in (
                ("unknown", None),
                ("quality", "wrong"),
                ("team", None),
                ("team", "bad"),
            ):
                with self.assertRaises(ValueError):
                    judges.DecisionJudge(
                        decisions, "triage", question, expected=expected
                    )

    async def test_decision_metrics_only_see_projected_evidence_and_share_budget(self):
        with patch.dict(os.environ, ENV):
            judge = judges.Judge()
        metric = evals.Metric(
            "quality", judges.DecisionJudge(registry(judge), "triage", "quality")
        )
        turn = CaptureRecord(
            id="row",
            captured_at=datetime.now(timezone.utc).isoformat(),
            agent_name="agent",
            invocation_id="turn",
            reasons=("rule",),
            status="completed",
            input_text="private",
            output_text="private",
            content="redacted",
        )
        with tempfile.TemporaryDirectory() as tmp:
            store = evals.SQLiteEvalStore(Path(tmp) / "test.db", namespace="test")
            await store.start()
            try:
                options = dict(store=store, max_calls_per_day=1, metrics=[metric])
                with self.assertRaises(ValueError):
                    await evals.evaluate_capture(turn, **options)
                options["project"] = lambda e: evals.Evidence("safe", "approved")
                with patch.object(
                    judge,
                    "_request",
                    return_value='{"team":"billing","quality":1,"ready":0.5}',
                ) as send:
                    (first,) = await evals.evaluate_capture(turn, **options)
                    (second,) = await evals.evaluate_capture(turn, **options)
                    self.assertEqual(first.score, 0.5)
                    self.assertEqual(second.status, "budget")
                    send.assert_awaited_once()
                    self.assertEqual(
                        json.loads(send.await_args.args[1]),
                        {"input": "safe", "answer": "approved"},
                    )
            finally:
                await store.close()

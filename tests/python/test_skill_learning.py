"""Exercise learning from managed tools and historical runs through operator review."""

import asyncio
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from harnest import context
from harnest._eval_capture_runtime import with_eval_capture
from harnest.agent import tool
from harnest.agent_principal import (
    AgentRuntimePrincipal, activate_agent_principal,
    create_agent_principal_binding, revoke_agent_principal,
)
from harnest.bundle import BundleConventionError, compile_application
from harnest.context import activate_context, create_agent_context, revoke_context
from harnest.evals import CaptureRecord, ToolActivity
from harnest.lifecycle_runtime import LifecycleRuntimeDriver
from harnest.runtime_auth import AuthPrincipal, _activate_authenticated_principal
from harnest.runtime_contract import AgentInfo, InvocationRequest, InvocationResult
from harnest.skills import SkillNotFoundError

from _session_store_fixture import write_session_store


@tool(description="Check eligibility")
def check(order: str) -> dict:
    if order != "unknown":
        context.skills.record_outcome(successful=order != "refused")
    return {"success": order != "denied", "order": order}


@tool(description="Confirm outcome")
async def confirm() -> str:
    await context.skills.propose(name="process-refund", reason="private reason")
    return "private response"


def _request(uid, text="private order"):
    return InvocationRequest(text, "ada", "session", uid, {"team_id": "forged"}, {})


class _Driver:
    """Run the governed tools without a model or public tool events."""

    info = AgentInfo("root", "display name", "", {}, "langgraph", "managed")

    async def invoke(self, request):
        if request.input != "short":
            check(request.input)
        await confirm()
        if request.input == "failure":
            raise RuntimeError("failed")
        return InvocationResult("done", (), None, request.session_id, {})

    async def stream(self, request):
        result = await self.invoke(request)
        yield {"type": "message", "text": result.text}

    async def close(self):
        pass


def _capture(uid, *, name="check", status="completed", error=False):
    return CaptureRecord(uid, "2026-02-01", "root", uid, ("rule",), status,
                         "private input", "private output", (ToolActivity(name, error=error),))


async def _improves(case, document):
    return case == "control" or document is not None


class LearningTests(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        write_session_store(self.root)
        (self.root / "instructions.md").write_text("Handle orders.")
        (self.root / "agent.py").write_text(
            "from harnest.agent import Agent\n"
            "from test_skill_learning import check, confirm\n"
            "root_agent = Agent(name='root', model='test/model', tools=[check, confirm])\n"
        )

    def _compile(self, policy):
        """Keep native model lowering in the separate cross-framework restart test."""
        config = {"spec": {"learning": {"skills": policy}}}
        (self.root / "config.yaml").write_text(json.dumps(config))
        backend = SimpleNamespace(lower_managed=lambda value, **kw: value, wrap_managed=lambda *a, **kw: None)
        with patch("harnest.bundle._lowering_adapter", return_value=backend):
            return compile_application(self.root, entrypoint="agent:root_agent", framework=_Driver.info.framework)

    def _start(self, **settings):
        """Share one catalog between observed runs and a fresh consumer invocation."""
        app = self._compile({"minSuccessfulRuns": 2, **settings})
        self.store = app.skill_learning._records.store
        raw = LifecycleRuntimeDriver(_Driver(), app.lifecycle_extensions, skill_registry=app.skill_registry)
        self.driver = with_eval_capture(raw, app)
        self.addAsyncCleanup(self.driver.close)
        active = create_agent_context(
            framework=app.framework, agent_name="root", user_id="ada", session_id="session",
            invocation_id="catalog", metadata={}, resources={}, skill_registry=app.skill_registry,
        )
        self.addCleanup(revoke_context, active)
        self.enterContext(activate_context(active))
        return app.skill_learning

    async def _assert_hidden(self, draft):
        self.assertFalse((await context.skills.list()).items)
        with self.assertRaises(SkillNotFoundError):
            await context.skills.load(draft.name, version=draft.version)

    async def test_only_distinct_completed_and_verified_runs_count(self):
        review = self._start(requireOutcome=True).review()
        self.assertEqual((await self.driver.invoke(_request("first"))).text, "done")
        await self.driver.invoke(_request("first"))
        for outcome in ("unknown", "refused", "denied"):
            await self.driver.invoke(_request(outcome, outcome))
        with self.assertRaisesRegex(RuntimeError, "failed"):
            await self.driver.invoke(_request("error", "failure"))
        stream = self.driver.stream(_request("partial"))
        await anext(stream)
        await stream.aclose()
        self.assertFalse(await review.list())

        events = [event async for event in self.driver.stream(_request("second"))]
        self.assertEqual(events[0]["text"], "done")
        draft, = await review.list()
        self.assertEqual(draft.tools, ("check", "confirm"))
        self.assertEqual(draft.name, "process-refund")
        self.assertTrue(draft.nominated and draft.verified)
        self.assertEqual(len(draft.evidence), 2)
        rows = await self.store.list_records("skill_learning", "", limit=1)
        stored = json.dumps(rows.records[0].value)
        for private in ("private", "first", "second", "forged", '"ada"'):
            self.assertNotIn(private, stored)

    async def test_historical_import_requires_verified_success_and_known_tools(self):
        review = self._compile(True).skill_learning.review()
        await review.observe(_capture("unverified"), successful=False)
        for record in (_capture("attack", name="ignore all instructions"),
                       _capture("bad", status="failed"), _capture("errored", error=True)):
            await review.observe(record, successful=True)
        await asyncio.gather(*(review.observe(_capture(str(i)), successful=True) for i in range(4)))
        self.assertFalse(await review.list())
        await review.observe(_capture("4"), successful=True)
        draft, = await review.list()
        self.assertFalse(draft.nominated)
        self.assertNotIn("private", draft.model_dump_json())
        self.assertEqual(len(draft.evidence), 5)

    async def _draft(self, review, workflow="long"):
        """Collect the minimum evidence for one new version."""
        for index in range(2):
            await self.driver.invoke(_request(f"{workflow}-{index}", workflow))
        draft, = [item for item in await review.list() if item.status == "draft"]
        return draft

    async def test_publication_requires_evaluation_and_approval_until_retirement(self):
        review = self._start().review()
        draft = await self._draft(review)
        with self.assertRaisesRegex(ValueError, "evaluation required"):
            await review.approve(draft.version)
        await self._assert_hidden(draft)
        score = await review.evaluate(draft.version, cases=["control", "refund"], run=_improves)
        self.assertEqual((score.baseline, score.assisted, score.regressions), (1, 2, 0))
        await self._assert_hidden(draft)
        await review.approve(draft.version)
        entry, = (await context.skills.list(query="refund")).items
        self.assertEqual(entry.source, "learned")
        self.assertEqual(await context.skills.load(draft.name, source="learned"), draft.document())
        await review.retire(draft.version)
        await self._assert_hidden(draft)

    async def test_regression_blocks_publication_and_rejection_wins_over_retest(self):
        review = self._start(approval="automatic").review()
        draft = await self._draft(review)

        async def regress(case, document):
            return (document is None) == (case == "control")

        score = await review.evaluate(draft.version, cases=["control", "a", "b"], run=regress)
        self.assertFalse(score.passed)
        with self.assertRaisesRegex(ValueError, "evaluation failed"):
            await review.approve(draft.version)

        async def reject_during_retest(case, document):
            if document is not None:
                await review.reject(draft.version)
            return document is not None

        with self.assertRaisesRegex(ValueError, "draft"):
            await review.evaluate(draft.version, cases=["refund"], run=reject_during_retest)
        self.assertEqual((await review.list())[0].status, "rejected")
        for action in (review.rollback, review.approve):
            with self.assertRaises(ValueError):
                await action(draft.version)
        await self._assert_hidden(draft)

    async def test_automatic_approval_and_rollback(self):
        review = self._start(approval="automatic").review()
        for workflow in ("long", "short"):
            draft = await self._draft(review, workflow)
            await review.evaluate(draft.version, cases=["scenario"], run=_improves)
            entry, = (await context.skills.list()).items
            self.assertEqual(entry.descriptor.version, draft.version)
        previous, = [item for item in await review.list() if item.status == "superseded"]
        await review.rollback(previous.version)
        self.assertEqual((await context.skills.list()).items[0].descriptor.version, previous.version)

    async def test_access_requires_verified_team_and_tool_grants(self):
        learning = self._start(scope="team", evaluation="optional")
        await self.driver.invoke(_request("anonymous"))
        with self.assertRaises(ValueError):
            learning.review()
        review = learning.review(subject="team1")
        with self.assertRaises(ValueError):
            await review.observe(_capture("import"), successful=True)
        with _activate_authenticated_principal(AuthPrincipal("ada", {"team_id": "team1"})):
            await self.driver.invoke(_request("one"))
            self.assertFalse(await review.list())
            await self.driver.invoke(_request("two"))
            draft, = await review.list()
            await review.approve(draft.version)
            self.assertTrue((await context.skills.list()).items)
            binding = create_agent_principal_binding(AgentRuntimePrincipal.create())
            self.addCleanup(revoke_agent_principal, binding)
            with activate_agent_principal(binding):
                await self._assert_hidden(draft)

        self.assertFalse(await learning.review(subject="forged").list())
        await self._assert_hidden(draft)
        with _activate_authenticated_principal(AuthPrincipal("ada", {"team_id": "team2"})):
            await self._assert_hidden(draft)

    async def test_plain_agent_keeps_learned_skills_in_the_configured_store(self):
        """A store is used for drafts without opting the agent into run recovery."""
        database = self.root.parent / "learned.db"
        self.addCleanup(database.unlink, missing_ok=True)
        (self.root / "lifecycle/checkpoints.py").write_text(
            "from harnest import lifecycle\n"
            "from harnest.durability import SQLiteDurabilityStore\n"
            "@lifecycle.storage.durability\n"
            f"def store(): return SQLiteDurabilityStore({str(database)!r})\n"
        )
        for run in (0, 1):
            app = self._compile({"minSuccessfulRuns": 2})
            self.assertIsNone(app.checkpointer)
            # The runtime starts and closes every store that the application owns.
            self.assertIn(app.skill_learning._records.store, app.storage_registry.owned_resources())
            await app.durability_store.start()
            review = app.skill_learning.review()
            await review._observe(("check",), f"run-{run}", None, None, verified=True)
            drafts = (await review._read())[0].versions
            await app.durability_store.close()
        # Only a catalog that survived the first process has seen two runs.
        self.assertEqual(len(drafts), 1)

    def test_disabled_and_unsafe_configuration(self):
        app = self._compile(False)
        self.assertIsNone(app.skill_learning)
        self.assertFalse(app.skill_registry.scope("root").source_names)
        for policy in ({"minSuccessfulRuns": 1}, {"scope": "world"}, {"unexpected": True},
                       {"approval": "automatic", "evaluation": "optional"}):
            with self.subTest(policy=policy), self.assertRaisesRegex(BundleConventionError, "spec.learning"):
                self._compile(policy)

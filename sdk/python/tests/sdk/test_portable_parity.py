"""Checks the portable resource factories, judge policies and asset callback arguments."""

import unittest
from datetime import datetime, timezone
from harnest.sdk import (
    Agent, Model, BoundJudge, DailyBudget, ThresholdPolicy, ChoicePolicy,
    register_factory, run_all_factory_phases, predicate, reset_app_registry,
)
from harnest.sdk import AssetsProxy, build_app_description


class PortableParity(unittest.IsolatedAsyncioTestCase):
    """Exercise actual SDK helpers with an isolated registry."""

    def test_custom_model_environment(self):
        """Only explicit environment references may override a custom provider."""
        reset_app_registry()
        self.addCleanup(reset_app_registry)
        custom = Model(provider="local", model="child", api_key_env="LOCAL_KEY").to_ir()
        self.assertEqual(custom["apiKeyEnv"], "LOCAL_KEY")
        self.assertNotIn("modelEnv", custom)
        self.assertNotIn("baseUrlEnv", custom)

    def test_factories(self):
        """Check stable priorities, IR providers and declarative output settings."""
        reset_app_registry()
        self.addCleanup(reset_app_registry)
        root = Agent("root", instructions="ok", model=Model(provider="fake", model="fixture"))
        log = []

        def factory(order):
            """Build the callback after recording execution order."""
            log.append(order)
            return lambda *_: None

        for priority in (2, 1):
            register_factory("resource", lambda n=priority: factory(n), name=f"handle{priority}", order=priority)
        register_factory("output_policy", lambda: {"thinking": False})
        run_all_factory_phases()
        runtime = build_app_description(root)["runtime"]
        self.assertEqual(log, [1, 2])
        self.assertEqual(len(runtime["bindings"]), 2)
        self.assertIs(runtime["outputPolicy"]["thinking"], False)

    async def test_bound_judge(self):
        """Budget reservations roll over at midnight UTC and preserve false inputs."""
        now = datetime(2026, 1, 1, 23, 59, tzinfo=timezone.utc)
        budget = DailyBudget(1, lambda: now)
        judge = BoundJudge(lambda req: req["input"], predicate("good", "Good?"), budget)
        self.assertIs(await judge.evaluate(False), False)
        with self.assertRaisesRegex(RuntimeError, "budget"):
            await judge.evaluate(True)
        now = datetime(2026, 1, 2, tzinfo=timezone.utc)
        self.assertEqual(budget.remaining(), 1)
        self.assertIs(await judge.evaluate(True), True)
        self.assertFalse(ThresholdPolicy(0.5).allows(0.5))
        self.assertTrue(ThresholdPolicy(0.5, inclusive=True).allows(0.5))
        self.assertEqual(ChoicePolicy(("A",)).resolve(" a "), "A")
        self.assertEqual(ChoicePolicy(("A",), "B").resolve("C"), "B")

    async def test_asset_operations(self):
        """The same asset identifier is sent through each owner-checked operation."""
        async def echo(op, args):
            """Return the outgoing wire request."""
            return op, args

        assets = AssetsProxy(echo)
        self.assertEqual(await assets.stat("x"), ("asset.stat", {"asset_id": "x"}))
        self.assertEqual(await assets.url("x", 60), ("asset.url", {"asset_id": "x", "ttl_seconds": 60}))
        self.assertEqual(await assets.delete("x"), ("asset.delete", {"asset_id": "x"}))

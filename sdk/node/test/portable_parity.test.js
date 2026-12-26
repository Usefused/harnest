// Exercises ordered resource factories, typed judge budgets and embedded task declarations.
import test from "node:test";
import assert from "node:assert/strict";
import {
  BoundJudge, DailyBudget, ChoicePolicy, ThresholdPolicy, registerFactory, runAllFactoryPhases,
  resetAppRegistry, buildAppDescription, agent, model, predicate,
} from "../index.js";

/** Only explicit environment references may override a custom provider. */
test("custom model connection is isolated from OpenAI environment", () => {
  resetAppRegistry();
  const custom = model({ provider: "local", model: "child", apiKeyEnv: "LOCAL_KEY" }).toIR();
  assert.equal(custom.apiKeyEnv, "LOCAL_KEY");
  assert.equal(custom.modelEnv, undefined);
  assert.equal(custom.baseUrlEnv, undefined);
  resetAppRegistry();
});

/** Check explicit ordering, live callback bindings and declarative policies. */
test("ordered factory output reaches portable IR", () => {
  resetAppRegistry();
  const root = agent({name: "root", instructions: "ok", model: model({model: "fixture", provider: "fake"})});
  const log = [];
  for (const order of [2, 1]) {
    registerFactory("resource", () => {
      log.push(order);
      return () => null;
    }, { name: "handle" + order, order });
  }
  registerFactory("output_policy", () => ({ thinking: false }));
  runAllFactoryPhases();
  const { runtime } = buildAppDescription(root);
  assert.deepEqual(log, [1, 2]);
  assert.equal(Object.keys(runtime.bindings).length, 2);
  assert.equal(runtime.outputPolicy.thinking, false);
  resetAppRegistry();
});

/** Require one reservation per attempt, even across sibling calls, with UTC rollover. */
test("bound judges, thresholds and choices", async () => {
  let day = new Date("2026-01-01T23:59:59Z");
  const budget = new DailyBudget(1, () => day);
  const judge = new BoundJudge(request => request.input, predicate("good","Good?"), budget);
  assert.equal(await judge.evaluate(false), false);
  await assert.rejects(judge.evaluate(true), /budget/);
  day = new Date("2026-01-02T00:00:00Z");
  assert.equal(budget.remaining(), 1);
  assert.equal(await judge.evaluate(true), true);
  assert.equal(new ThresholdPolicy(0.5, true).allows(0.5), true);
  assert.equal(new ThresholdPolicy(0.5).allows(0.5), false);
  assert.equal(new ChoicePolicy(["A"]).resolve(" a "), "A");
  assert.equal(new ChoicePolicy(["A"], "B").resolve("C"), "B");
});

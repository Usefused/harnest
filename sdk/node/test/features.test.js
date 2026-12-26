// Tests for the lifecycle features that TypeScript and JavaScript projects can register.

import assert from "node:assert/strict";
import test, { beforeEach } from "node:test";
import {
  agent,
  buildAppDescription,
  buildNodeAppWorker,
  everyTurns,
  extractMemory,
  model,
  recordScores,
  registerDecisionModel,
  registerEvalsImprovement,
  registerMemory,
  registerSkillsImprovement,
  registerSmallModel,
  resetAppRegistry,
  sampleRuns,
} from "../index.js";
import { RUN_STEP } from "../protocol.js";

beforeEach(resetAppRegistry);

test("named and omitted builtins compile to the same steps", () => {
  registerMemory({ when: everyTurns(10), extract: extractMemory });
  const { units, appDescription } = buildNodeAppWorker([]);
  assert.deepEqual(units, []);
  assert.deepEqual(appDescription().runtime.features, {
    memory: {
      steps: {
        when: { builtin: "every_turns", with: { turns: 10 } },
        extract: { builtin: "extract_memory" },
        // Harnest stores no memory, so the project's own save and load are missing here.
      },
    },
  });
});

test("replaced steps become units named after the step", () => {
  registerMemory({ capture: { decisions: "Choices" }, save: async () => {} });
  registerEvalsImprovement({ select: sampleRuns(1), onResult: () => {} });
  const { units, appDescription } = buildNodeAppWorker([]);
  const { features } = appDescription().runtime;
  assert.deepEqual(features.memory.steps.save, { unit: "memory_save" });
  assert.deepEqual(features.memory.settings, { capture: { decisions: "Choices" } });
  assert.deepEqual(features.evals_improvement.steps.on_result, { unit: "evals_improvement_on_result" });
  assert.deepEqual(units.map(([name, unit]) => [name, unit.kind]), [
    ["memory_save", "hook"],
    ["evals_improvement_on_result", "hook"],
  ]);
});

test("an empty capture is left out", () => {
  registerMemory({ capture: {}, load: "crm_notes" });
  const { memory } = buildNodeAppWorker([]).appDescription().runtime.features;
  assert.equal(memory.settings, undefined);
  assert.deepEqual(memory.steps.load, { unit: "crm_notes" });
  assert.equal("save" in memory.steps, false);
});

test("only a scope that differs from the default is written", () => {
  for (const [scope, settings] of [["agent", undefined], ["user", { scope: "user" }]]) {
    resetAppRegistry();
    registerSkillsImprovement({ scope });
    assert.deepEqual(buildNodeAppWorker([]).appDescription().runtime.features.skills_improvement.settings, settings);
  }
});

test("a feature cannot be registered twice", () => {
  registerMemory();
  assert.throws(() => registerMemory(), /more than once/);
});

test("a wrapped step asks the host with its options", async () => {
  const calls = [];
  const ctx = { [RUN_STEP]: async (args) => (calls.push(args), true) };
  await recordScores(ctx, { run_id: "a" });
  assert.equal(await everyTurns(3)(ctx, { turns: 1 }), true);
  assert.deepEqual(calls, [
    { step: "evals_improvement.on_result", input: { run_id: "a" } },
    { step: "memory.when", input: { turns: 1 }, with: { turns: 3 } },
  ]);
  await assert.rejects(recordScores({}, {}), /needs the ctx/);
});

test("background models get no agent defaults", () => {
  registerSmallModel(model({ name: "small", modelEnv: "SMALL_MODEL", baseUrlEnv: "SMALL_MODEL_BASE_URL" }));
  registerDecisionModel(model({ name: "decision", model: "d-1", apiStyle: "jev" }));
  const { models, runtime } = buildAppDescription();
  assert.deepEqual(runtime.modelRoles, { small: "small", decision: "decision" });
  assert.deepEqual(models.small, {
    provider: "openai_compatible",
    model: "",
    apiStyle: "chat_completions",
    baseUrlEnv: "SMALL_MODEL_BASE_URL",
    modelEnv: "SMALL_MODEL",
  });
  assert.equal(models.decision.apiKeyEnv, undefined);
  resetAppRegistry();
  assert.throws(() => registerSmallModel(model({ name: "small" })), /model or modelEnv/);
});

test("connection settings and MCP servers use the IR's names", () => {
  model({
    name: "default", temperature: 0.2, maxOutputTokens: 50, headersEnv: { "X-Team": "TEAM" },
    caFile: "ca.pem", certFile: "client.pem", keyFile: "client.key",
  });
  const desc = buildAppDescription(agent({ name: "root", mcpServers: ["docs"] }));
  assert.deepEqual(desc.models.default.generation, { temperature: 0.2, maxOutputTokens: 50 });
  assert.deepEqual(desc.models.default.headersEnv, { "X-Team": "TEAM" });
  assert.deepEqual(desc.models.default.tls, { caFile: "ca.pem", certFile: "client.pem", keyFile: "client.key" });
  assert.equal(desc.models.default.apiKeyEnv, "OPENAI_API_KEY");
  assert.deepEqual(desc.agents.root.mcp, ["docs"]);
  assert.equal(desc.agents.root.mcpServers, undefined);
});

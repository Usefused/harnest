// Tests what the background registrations write into the app description.
import assert from "node:assert/strict";
import { beforeEach, test } from "node:test";

import {
  agent,
  buildAppDescription,
  buildNodeAppWorker,
  captureWorkflow,
  decideSkill,
  model,
  registerSkillsImprovement,
  registerSmallModel,
  resetAppRegistry,
  sameToolSequence,
} from "../index.js";

beforeEach(() => resetAppRegistry());

// A function, a hook name and the defaults compile to the shared shape.
test("steps and models compile to the shared shape", () => {
  registerSmallModel(model({ name: "small", modelEnv: "SMALL_MODEL" }));
  registerSkillsImprovement({ capture: "capture_refunds", decide: sameToolSequence(3), onProposal: () => null });
  const doc = buildAppDescription();
  assert.deepEqual(doc.runtime.features.skills_improvement, {
    steps: {
      capture: { unit: "capture_refunds" },
      decide: { builtin: "same_tool_sequence", with: { runs: 3 } },
      draft: { builtin: "draft_skill" },
      on_proposal: { unit: "skills_improvement_on_proposal" },
    },
  });
  assert.deepEqual(doc.runtime.modelRoles, { small: "small" });
  assert.equal(doc.models.small.model, "$SMALL_MODEL");
  assert.ok(buildNodeAppWorker().units.some(([name]) => name === "skills_improvement_on_proposal"));
});

// A model the agent uses still needs a name to fall back to.
test("an agent's model keeps its name", () => {
  const shared = model({ name: "shared", modelEnv: "SHARED_MODEL" });
  registerSmallModel(shared);
  agent({ name: "a", model: shared });
  assert.equal(buildAppDescription().models.shared.model, "gpt-4o");
});

// Mistakes are reported where they are made.
test("mistakes fail early", () => {
  registerSkillsImprovement();
  assert.throws(() => registerSkillsImprovement(), /more than once/);
  resetAppRegistry();
  assert.throws(() => registerSkillsImprovement({ capture: decideSkill(2) }), /does the decide step/);
  assert.throws(() => registerSmallModel(model()), /own name/);
});

// Awaiting a built-in runs it in the runtime, with its options.
test("a built-in calls the host", async () => {
  const sent = [];
  const ctx = { runStep: async (...args) => sent.push(args) };
  await captureWorkflow(ctx, { run_id: "r" });
  await decideSkill(4)(ctx, {});
  assert.deepEqual(sent, [
    ["skills_improvement.capture", { run_id: "r" }, { builtin: "capture_workflow", with: undefined }],
    ["skills_improvement.decide", {}, { builtin: "decide_skill", with: { runs: 4 } }],
  ]);
});

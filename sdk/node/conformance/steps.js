// Serves the project that the shared lifecycle step cases describe.

import {
  buildNodeAppWorker,
  captureWorkflow,
  model,
  registerCompaction,
  registerDecisionModel,
  registerEvalsImprovement,
  registerMemory,
  registerSkillsImprovement,
  registerSmallModel,
  run,
  sameToolSequence,
  sampleRuns,
  saveMemory,
  saveProposal,
} from "../index.js";

registerSmallModel(model({ name: "small", modelEnv: "SMALL_MODEL" }));
registerDecisionModel(model({ name: "decision", modelEnv: "DECISION_MODEL" }));
registerMemory({
  capture: { decisions: "Choices" },
  idleMinutes: 5,
  when: (_ctx, progress) => progress.turns >= 2 && !progress.idle,
  extract: (_ctx, input) => ({ fields: { decisions: input.messages.length }, summary: "2 messages" }),
  save: (ctx, snapshot) => saveMemory(ctx, { ...snapshot, fields: { ...snapshot.fields, checked: true } }),
  load: (_ctx, query) => ({ user: query.user_id }),
});
registerCompaction({ summarize: (_ctx, history) => ({ summary: `${history.previous_summary} 2 more.` }) });
registerEvalsImprovement({
  checks: { resolved: "Solved?" },
  passScore: 0.7,
  dailyLimit: 100,
  version: "3",
  select: (ctx, finished) => sampleRuns(0.5)(ctx, finished),
  judge: (_ctx, finished) => ({
    scores: { resolved: Object.keys(finished.checks).length },
    reasons:
      finished.source === "test" && finished.answer === finished.expected
        ? { resolved: "matches the expected answer" }
        : {},
  }),
});
registerSkillsImprovement({
  capture: (ctx, run) => (run.outcome === "succeeded" ? captureWorkflow(ctx, run) : null),
  decide: (ctx, input) => sameToolSequence(3)(ctx, input),
  draft: (_ctx, input) => ({
    name: `${input.group.steps[1][0]}-order`,
    description: "Refund an order.",
    instructions: "1. Use find.\n2. Use refund.",
  }),
  onProposal: (ctx, proposal) => saveProposal(ctx, proposal),
});

const { units, appDescription } = buildNodeAppWorker([]);
await run(units, { appDescription });

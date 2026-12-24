// Lifecycle features for TypeScript and JavaScript projects: memory, compaction, online evals and
// learning skills from workflows.
//
// Every step of a feature is a function. Leave a step out to use Harnest's version, replace it with
// your own, or wrap Harnest's version by awaiting it inside your own function.

import { STEP, registerFeature, registerModelRole } from "./app.js";
import { HostError, RUN_STEP } from "./protocol.js";

/** Create Harnest's version of a step. Calling it from another step runs it in the Harnest runtime. */
function builtin(step, name, options) {
  const run = async (ctx, input) => {
    // The runtime owns the models and stores that the step needs.
    if (!ctx?.[RUN_STEP]) throw new HostError(`${name} needs the ctx that your step received`, "error", "step.run");
    return ctx[RUN_STEP]({ step, input, ...(options ? { with: options } : {}) });
  };
  // The compiler reads this marker and never calls into Node for an unchanged step.
  Object.defineProperty(run, STEP, { value: { builtin: name, ...(options ? { with: options } : {}) } });
  return run;
}

/** Store memory after this many user messages, and when a conversation goes idle. */
export const everyTurns = (turns) => builtin("memory.when", "every_turns", { turns });
/** Shorten a conversation once it fills this part of the context, such as 0.8. */
export const nearContextLimit = (ratio) => builtin("compaction.when", "near_context_limit", { ratio });
/** Score this part of all finished runs, such as 0.1 for one in ten. */
export const sampleRuns = (rate) => builtin("evals_improvement.select", "sample_runs", { rate });

/** Ask the small model for the captured details and an updated summary. */
export const extractMemory = builtin("memory.extract", "extract_memory");
/** Write a snapshot to Harnest's memory store for the user of the current run. */
export const saveMemory = builtin("memory.save", "save_memory");
/** Read the newest details about the user of the current run. */
export const loadMemory = builtin("memory.load", "load_memory");
/** Ask the small model to update the summary with older messages. */
export const summarizeHistory = builtin("compaction.summarize", "summarize_history");
/** Ask the decision model every check in one call. */
export const judgeRun = builtin("evals_improvement.judge", "judge_run");
/** Store the scores and send them to the evaluation exporter, when there is one. */
export const recordScores = builtin("evals_improvement.on_result", "record_scores");
/** Ask the decision model which known group of runs does the same job. */
export const matchWorkflow = builtin("skills_improvement.match", "match_workflow");
/** Ask the small model to write a skill for a repeated workflow. */
export const draftSkill = builtin("skills_improvement.draft", "draft_skill");
/** Store a draft until a person approves it. */
export const saveProposal = builtin("skills_improvement.on_proposal", "save_proposal");

/** Connect the model that writes summaries, memory and skill drafts. */
export function registerSmallModel(model) {
  registerModelRole("small", model);
}

/** Connect the model that answers yes/no and choice questions about finished runs. */
export function registerDecisionModel(model) {
  registerModelRole("decision", model);
}

/** Remember details about each signed-in user. capture names each kind of detail and describes it. */
export function registerMemory(options = {}) {
  registerFeature(
    "memory",
    { capture: options.capture, idleMinutes: options.idleMinutes, maxBytes: options.maxBytes },
    {
      when: options.when ?? everyTurns(10),
      extract: options.extract ?? extractMemory,
      save: options.save ?? saveMemory,
      load: options.load ?? loadMemory,
    },
  );
}

/** Shorten long conversations with a saved summary. The full conversation stays stored. */
export function registerCompaction(options = {}) {
  registerFeature(
    "compaction",
    { keepMessages: options.keepMessages },
    { when: options.when ?? nearContextLimit(0.8), summarize: options.summarize ?? summarizeHistory },
  );
}

/** Score finished runs in the background. checks names each yes/no question about a run. */
export function registerEvalsImprovement(options = {}) {
  registerFeature(
    "evals_improvement",
    { checks: options.checks },
    {
      select: options.select ?? sampleRuns(0.1),
      judge: options.judge ?? judgeRun,
      on_result: options.onResult ?? recordScores,
    },
  );
}

/** Turn workflows that the agent repeats into skill drafts. A person always approves them. */
export function registerSkillsImprovement(options = {}) {
  registerFeature(
    "skills_improvement",
    { similarRuns: options.similarRuns },
    {
      match: options.match ?? matchWorkflow,
      draft: options.draft ?? draftSkill,
      on_proposal: options.onProposal ?? saveProposal,
    },
  );
}

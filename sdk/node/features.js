// Lifecycle features for TypeScript and JavaScript projects: memory, compaction, online evals and
// learning skills from workflows.
//
// Every step of a feature is a function. Leave a step out to use Harnest's version, replace it with
// your own, or wrap Harnest's version by awaiting it inside your own function. A step can also be the
// name of a hook in another lifecycle file, written in any language.

import { HostError, RUN_STEP } from "./protocol.js";

/** Property that marks Harnest's version of a step. */
export const STEP = Symbol.for("harnest.step");

/** Create Harnest's version of a step. Calling it from another step runs it in the Harnest runtime. */
function builtin(step, name, options, oneOfMany = false) {
  const run = async (ctx, input) => {
    // The runtime owns the models and stores that the step needs.
    if (!ctx?.[RUN_STEP]) throw new HostError(`${name} needs the ctx that your step received`, "error", "step.run");
    // Only a step with several Harnest versions has to say which one it means.
    return ctx[RUN_STEP]({ step, input, ...(oneOfMany ? { builtin: name } : {}), ...(options ? { with: options } : {}) });
  };
  // The compiler reads this marker and never calls into Node for an unchanged step.
  Object.defineProperty(run, STEP, { value: { builtin: name, ...(options ? { with: options } : {}) } });
  return run;
}

/** Look for memories after this many user messages, and when a conversation goes idle. */
export const everyTurns = (turns) => builtin("memory.when", "every_turns", { turns });
/** Shorten a conversation once it fills this part of the context, such as 0.8. */
export const nearContextLimit = (ratio) => builtin("compaction.when", "near_context_limit", { ratio });
/** Score this part of all finished runs, such as 0.1 for one in ten. */
export const sampleRuns = (rate) => builtin("evals_improvement.select", "sample_runs", { rate });
/** Ask the decision model which runs are alike and whether they are worth a skill after this many of them. */
export const decideSkill = (runs = 5) => builtin("skills_improvement.decide", "decide_skill", { runs }, true);
/** Group runs that used the same tools in the same order. This needs no decision model. */
export const sameToolSequence = (runs = 5) => builtin("skills_improvement.decide", "same_tool_sequence", { runs }, true);

/** Ask the small model for the captured details and an updated summary. */
export const extractMemory = builtin("memory.extract", "extract_memory");
/** Ask the small model to update the summary with older messages. */
export const summarizeHistory = builtin("compaction.summarize", "summarize_history");
/** Ask the decision model every check in one call. */
export const judgeRun = builtin("evals_improvement.judge", "judge_run");
/** Store the scores and send them to the evaluation exporter, when there is one. */
export const recordScores = builtin("evals_improvement.on_result", "record_scores");
/** Keep completed runs that used at least two tools, all of which worked. */
export const captureWorkflow = builtin("skills_improvement.capture", "capture_workflow");
/** Ask the small model to write the skill, without details of individual users. */
export const draftSkill = builtin("skills_improvement.draft", "draft_skill");
/** Store the draft in the project's database, withheld from the agent until a person releases it. */
export const saveProposal = builtin("skills_improvement.on_proposal", "save_proposal", undefined, true);
/** Store the draft and give it to the agent from the next turn, without waiting for a person. */
export const releaseSkill = builtin("skills_improvement.on_proposal", "release_skill", undefined, true);

/** Create the six lifecycle feature registrars attached directly to the unified lifecycle namespace. */
export function createFeatureMethods(registerFeature, registerModelRole) {
  return {
    /** Connect the model that finds what to remember, and writes summaries and skill drafts. */
    smallModel(model) {
      registerModelRole("small", model);
    },

    /** Connect the model that answers yes/no and choice questions about finished runs. */
    decisionModel(model) {
      registerModelRole("decision", model);
    },

    /**
     * Connect the project's own memory. Harnest stores nothing: save receives what was found, and what load returns is
     * added to the user's message. Either may be left out.
     */
    memory(options = {}) {
      // An empty capture says as little as a missing one.
      const capture = Object.keys(options.capture ?? {}).length > 0 ? options.capture : undefined;
      registerFeature(
        "memory",
        { capture, idleMinutes: options.idleMinutes, maxBytes: options.maxBytes },
        {
          when: options.when ?? everyTurns(10),
          extract: options.extract ?? extractMemory,
          save: options.save,
          load: options.load,
        },
      );
    },

    /** Shorten long conversations with a saved summary. The full conversation stays stored. */
    compaction(options = {}) {
      registerFeature(
        "compaction",
        { keepMessages: options.keepMessages },
        { when: options.when ?? nearContextLimit(0.8), summarize: options.summarize ?? summarizeHistory },
      );
    },

    /**
     * Score finished runs in the background. checks names each yes/no question about a run.
     * judge is the project's evaluator, and also scores every case of `harnest test --evals`.
     */
    evalsImprovement(options = {}) {
      registerFeature(
        "evals_improvement",
        {
          checks: options.checks,
          passScore: options.passScore,
          dailyLimit: options.dailyLimit,
          version: options.version,
        },
        {
          select: options.select ?? sampleRuns(0.1),
          judge: options.judge ?? judgeRun,
          on_result: options.onResult ?? recordScores,
        },
      );
    },

    /** Turn workflows that the agent repeats into skill drafts. onProposal decides who releases them, by default a person. */
    skillsImprovement(options = {}) {
      registerFeature(
        "skills_improvement",
        // The default stays implicit so every SDK compiles the same project to the same document.
        { scope: options.scope === "agent" ? undefined : options.scope },
        {
          capture: options.capture ?? captureWorkflow,
          decide: options.decide ?? decideSkill(),
          draft: options.draft ?? draftSkill,
          on_proposal: options.onProposal ?? saveProposal,
        },
      );
    },
  };
}

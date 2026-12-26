// Asks the project's decision model from any hook or tool.
//
// Build questions with predicate, choice and score, and pass them to decide. The model answers all of
// them in one call, and your code decides what to do with the answers.

import { DECIDE, HostError } from "./protocol.js";

/** Ask a yes/no question. The answer is in `predicate`. */
export const predicate = (name, prompt) => ({ kind: "predicate", name: name.trim(), prompt });

/** Ask which one of the choices fits. The answer is in `choice`. */
export const choice = (name, prompt, ...choices) => ({ kind: "choice", name: name.trim(), prompt, choices });

/** Ask for a number between min and max. The answer is in `score`. */
export const score = (name, prompt, min = 0, max = 1) => ({
  kind: "score",
  name: name.trim(),
  prompt,
  min_score: min,
  max_score: max,
});

/** Ask the decision model questions about input, all in one call. Each answer has the name of its question. */
export async function decide(ctx, input, ...questions) {
  // The runtime owns the model's connection, which exists only while an agent runs.
  if (!ctx?.[DECIDE]) {
    throw new HostError("decide needs the ctx that your hook or tool received", "error", "decision.evaluate");
  }
  const reply = await ctx[DECIDE]({ input: input ?? null, questions });
  return reply.answers;
}

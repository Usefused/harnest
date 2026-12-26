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


/** Apply a configurable lower score threshold. */
export class ThresholdPolicy {
  /** Match Go's exclusive default. */
  constructor(minimum, inclusive = false) { this.minimum = minimum; this.inclusive = inclusive; }
  /** Permit equality only for inclusive thresholds. */
  allows(score) { return this.inclusive ? score >= this.minimum : score > this.minimum; }
}

/** Resolve canonical choices with an optional fallback. */
export class ChoicePolicy {
  /** Snapshot the allowed set in the declared order. */
  constructor(allowed = [], fallback = "") { this.allowed = allowed.map(x => x.trim()); this.fallback = fallback.trim(); }
  /** Match trimmed choices without regard to case. */
  resolve(choice) {
    const value = choice.trim();
    // An empty list imposes no restrictions.
    if (!this.allowed.length) return value;
    const found = this.allowed.find(item => item.toLowerCase() === value.toLowerCase());
    // A missing match must be explicit when no fallback was supplied.
    if (found === undefined && !this.fallback) throw new Error("choice is not permitted");
    return found ?? this.fallback;
  }
}

/** Limit judge requests per UTC day. */
export class DailyBudget {
  /** Support deterministic clocks for day-boundary tests. */
  constructor(maxCalls, now = () => new Date()) { this.maxCalls = maxCalls; this.now = now; this.count = 0; }
  /** Reset the counter before checking the new UTC day's allowance. */
  remaining() {
    const today = this.now().toISOString().slice(0, 10);
    if (today !== this.day) { this.day = today; this.count = 0; }
    return Math.max(0, this.maxCalls - this.count);
  }
  /** Count failed attempts too, with zero denoting an unlimited budget. */
  allow() {
    if (this.maxCalls > 0 && !this.remaining()) return false;
    this.count++;
    return true;
  }
}

/** Bind a decision provider, template and optional shared budget. */
export class BoundJudge {
  /** Isolate per-call overrides from the original template. */
  constructor(provider, template, budget) { this.provider = provider; this.template = { ...template }; this.budget = budget; }
  /** Merge supplied fields only after reserving an attempt. */
  async decide(request) {
    // Failed requests count against the budget.
    if (this.budget && !this.budget.allow()) throw new Error("decision daily budget exceeded");
    const merged = { ...this.template };
    for (const [key, value] of Object.entries(request)) {
      // Omitted values retain the template's defaults.
      if (value == null || (["name", "kind", "prompt", "choices"].includes(key) && !value.length)) continue;
      merged[key] = value;
    }
    return this.provider(merged);
  }
  /** Apply the bound question to one input. */
  evaluate(input) { return this.decide({ input }); }
}

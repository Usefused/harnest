// Declare Harnest tools, tasks, and cron jobs in JavaScript or TypeScript.
//
// Each file in an agent's tools/, tasks/, or cron/ folder default-exports one
// unit:
//
//   export default tool({
//     description: "Refund an order.",
//     input: {
//       order_id: s.string("Order to refund"),
//       reason: s.string("Why, for the audit log").optional(),
//     },
//     async run(ctx, input) { return { status: "refunded" }; },
//   });
//
// Fields are required unless marked .optional(). A raw JSON Schema object is
// also accepted as input.
//
// Harnest generates the program's entry module, which registers every unit
// and calls run(). Unit authors never handle the JSON protocol themselves.

import { inputSchema } from "./fields.js";
import { serveProtocol } from "./protocol.js";

export { s, isField } from "./fields.js";
export { HostError } from "./protocol.js";

const KINDS = new Set(["tool", "task", "cron"]);
const DEFINITION = Symbol.for("harnest.unit.definition");

/** Declare a model-callable tool. */
export function tool(options) {
  return define("tool", options);
}

/** Declare a queued task (default queue "default", three retries). */
export function task(options) {
  return define("task", { queue: "default", maxRetries: 3, ...options });
}

/** Declare a scheduled job with a five-column UTC cron expression. */
export function cron(options) {
  return define("cron", {
    queue: "default",
    maxRetries: 3,
    ...options,
    input: undefined,
  });
}

/** Mark an error as temporary, such as a timeout or rate limit. */
export class RetryableError extends Error {
  constructor(message, options) {
    super(message, options);
    this.name = "RetryableError";
    this.retryable = true;
  }
}

/** Wrap any error so Harnest reports it as retryable. */
export function retryable(error) {
  const wrapped = new RetryableError(error instanceof Error ? error.message : String(error), {
    cause: error,
  });
  return wrapped;
}

/** Serve registered units over the Harnest protocol. The generated entry calls this. */
export function run(units) {
  return serveProtocol(units);
}

/** Report whether a value was created by tool(), task(), or cron(). */
export function isUnit(value) {
  return Boolean(value && value[DEFINITION]);
}

// define freezes a declaration and records mistakes instead of throwing, so
// describe can report every problem with the unit's file name.
function define(kind, options) {
  const problems = [];
  if (!KINDS.has(kind)) problems.push(`unknown kind ${kind}`);
  if (!options || typeof options !== "object") {
    return Object.freeze({ [DEFINITION]: true, kind, problems: [`${kind}() needs an options object`] });
  }
  if (typeof options.run !== "function") problems.push(`${kind}() needs a run function`);
  if (typeof options.description !== "string" || !options.description.trim()) {
    problems.push(`${kind}() needs a description`);
  }
  checkKindOptions(kind, options, problems);
  const { schema: input, problem } = inputSchema(options.input);
  if (problem) problems.push(`${kind}() ${problem}`);
  return Object.freeze({
    [DEFINITION]: true,
    kind,
    description: options.description ?? "",
    input: input ?? { type: "object", properties: {} },
    approval: options.approval,
    onDeny: options.onDeny,
    durable: options.durable,
    timeoutSeconds: options.timeoutSeconds,
    queue: options.queue,
    maxRetries: options.maxRetries,
    schedule: options.schedule,
    run: options.run,
    onResume: options.onResume,
    problems,
  });
}

function checkKindOptions(kind, options, problems) {
  if (kind !== "tool" && [options.approval, options.onDeny, options.onResume].some((value) => value !== undefined)) {
    problems.push("approval, onDeny, and onResume are only available on tools");
  }
  if (options.onDeny !== undefined && !["tell_model", "end_run"].includes(options.onDeny)) {
    problems.push("onDeny must be \"tell_model\" or \"end_run\"");
  }
  if (kind === "tool" && (options.queue !== undefined || options.maxRetries !== undefined)) {
    problems.push("queue and maxRetries are only available on tasks and cron jobs");
  }
  if (kind === "cron" && typeof options.schedule !== "string") problems.push("cron() needs a schedule");
  const retries = options.maxRetries;
  if (retries !== undefined && (!Number.isInteger(retries) || retries < 0 || retries > 100)) {
    problems.push("maxRetries must be an integer from 0 to 100");
  }
  if (options.durable !== undefined && typeof options.durable !== "boolean") {
    problems.push("durable must be a boolean");
  }
  const timeout = options.timeoutSeconds;
  if (timeout !== undefined && (!Number.isInteger(timeout) || timeout <= 0)) {
    problems.push("timeoutSeconds must be a positive integer");
  }
}

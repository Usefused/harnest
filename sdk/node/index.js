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
export { HostError, Credential, Suspension, REDACTED_CREDENTIAL_VALUE } from "./protocol.js";
export {
  START,
  END,
  LIFECYCLE_PHASES,
  agent,
  graph,
  model,
  lifecycle,
  isAppRoot,
  buildAppDescription,
  configureApp,
  buildNodeAppWorker,
  resetAppRegistry,
} from "./app.js";
export {
  captureWorkflow,
  decideSkill,
  draftSkill,
  sameToolSequence,
  everyTurns,
  extractMemory,
  judgeRun,
  nearContextLimit,
  recordScores,
  sampleRuns,
  releaseSkill,
  saveProposal,
  summarizeHistory,
} from "./features.js";
export { choice, decide, predicate, score, ChoicePolicy, ThresholdPolicy, DailyBudget, BoundJudge } from "./decisions.js";
export { Runtime } from "./runtime.js";
export { PROTOCOL_VERSION, SidecarClient, SidecarError, resolveSidecarBinary } from "./sidecar.js";

const KINDS = new Set(["tool", "task", "cron", "hook"]);
const DEFINITION = Symbol.for("harnest.unit.definition");

/** Declare a model-callable tool. */
export function tool(options) {
  return define("tool", options);
}

/** Declare a queued task (default queue "default", three retries). */
export function task(options) {
  return define("task", { queue: "default", maxRetries: 3, ...options });
}

/** Declare a scheduled job or an explicitly authorized dynamic target. */
export function cron(options) {
  return define("cron", {
    queue: "default",
    maxRetries: 3,
    ...options,
    input: undefined,
  });
}

/** Declare a private host-invoked lifecycle hook (never exposed to the model). */
export function hook(options) {
  return define("hook", options);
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

/**
 * Serve registered units over the Harnest protocol. The generated entry calls this.
 * options.appDescription optionally answers describe.app with the whole app
 * (see sdk/protocol/PROTOCOL.md); without it the worker is unit-only (app: null).
 */
export function run(units, options = {}) {
  return serveProtocol(units, options);
}

/** Report whether a value was created by tool(), task(), cron(), or hook(). */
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
  // Any private-input flag or canned response makes the tool client-collected, so a server run() is optional.
  const hasPrivateResp = typeof options.privateInputResponse === "string" && options.privateInputResponse.trim().length > 0;
  const privateInput = options.privateInput === true || hasPrivateResp;
  const clientTool = options.clientTool === true || privateInput;
  const needsRun = !(kind === "tool" && clientTool);
  if (needsRun && typeof options.run !== "function") problems.push(`${kind}() needs a run function`);
  if (typeof options.description !== "string" || !options.description.trim()) {
    problems.push(`${kind}() needs a description`);
  }
  checkKindOptions(kind, options, problems);
  const { schema: input, problem } = inputSchema(options.input);
  if (problem) problems.push(`${kind}() ${problem}`);
  return Object.freeze({
    [DEFINITION]: true,
    kind,
    name: typeof options.name === "string" && options.name.trim() ? options.name.trim() : undefined,
    description: options.description ?? "",
    input: input ?? { type: "object", properties: {} },
    approval: options.approval,
    onDeny: options.onDeny,
    clientTool: kind === "tool" ? clientTool : options.clientTool,
    permission: typeof options.permission === "string" ? options.permission.trim() : options.permission,
    privateInput: kind === "tool" ? privateInput : options.privateInput,
    privateInputResponse: hasPrivateResp ? options.privateInputResponse.trim() : options.privateInputResponse,
    outputSchema: options.outputSchema,
    approvalTimeoutSeconds: options.approvalTimeoutSeconds,
    clientToolTimeoutSeconds: options.clientToolTimeoutSeconds,
    durable: options.durable,
    timeoutSeconds: options.timeoutSeconds,
    queue: options.queue,
    maxRetries: options.maxRetries,
    schedule: options.schedule,
    dynamic: options.dynamic,
    agentManaged: options.agentManaged,
    run: options.run,
    onResume: options.onResume,
    problems,
  });
}

function checkKindOptions(kind, options, problems) {
  const toolOnlyValues = [
    options.approval,
    options.onDeny,
    options.onResume,
    options.clientTool,
    options.permission,
    options.privateInput,
    options.privateInputResponse,
    options.outputSchema,
    options.approvalTimeoutSeconds,
    options.clientToolTimeoutSeconds,
  ];
  // Reject tool-only metadata options when declared on non-tool units.
  if (kind !== "tool" && toolOnlyValues.some((value) => value !== undefined)) {
    problems.push("approval, onDeny, onResume, clientTool, permission, privateInput, and wait timeouts are only available on tools");
  }
  if (options.onDeny !== undefined && !["tell_model", "end_run"].includes(options.onDeny)) {
    problems.push("onDeny must be \"tell_model\" or \"end_run\"");
  }
  // Reject queued-workload options on tools and private hooks.
  if ((kind === "tool" || kind === "hook") && (options.queue !== undefined || options.maxRetries !== undefined)) {
    problems.push("queue and maxRetries are only available on tasks and cron jobs");
  }
  // Schedule omission alone never authorizes an agent to manage future jobs.
  if (kind === "cron") {
    // Boolean flags alone can grant scheduling control to Loop.
    if (options.dynamic !== undefined && typeof options.dynamic !== "boolean") problems.push("dynamic must be a boolean");
    if (options.agentManaged !== undefined && typeof options.agentManaged !== "boolean") problems.push("agentManaged must be a boolean");
    if (options.dynamic === true && options.schedule !== undefined) problems.push("dynamic and schedule are mutually exclusive");
    if (options.dynamic !== true && !options.schedule?.trim?.()) problems.push("cron() needs a schedule");
    if (options.agentManaged && options.dynamic !== true) problems.push("agentManaged requires dynamic");
  }
  checkExtendedToolOptions(options, problems);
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

// checkExtendedToolOptions validates clientTool, permission, privateInput, and wait TTL options.
function checkExtendedToolOptions(options, problems) {
  // Reject non-boolean clientTool/privateInput flags so descriptors stay strictly typed.
  if (options.clientTool !== undefined && typeof options.clientTool !== "boolean") {
    problems.push("clientTool must be a boolean");
  }
  if (options.privateInput !== undefined && typeof options.privateInput !== "boolean") {
    problems.push("privateInput must be a boolean");
  }
  // Preserve schema and private-output invariants on both worker and embedded descriptions.
  if (options.outputSchema !== undefined && (!options.outputSchema || typeof options.outputSchema !== "object" || Array.isArray(options.outputSchema))) {
    problems.push("outputSchema must be an object");
  }
  if (options.privateInputResponse !== undefined && (typeof options.privateInputResponse !== "string" || !options.privateInputResponse.trim())) {
    problems.push("privateInputResponse must be a non-empty string");
  }
  // Reject blank permission tokens so access gating never silently becomes unrestricted.
  if (options.permission !== undefined && (typeof options.permission !== "string" || !options.permission.trim())) {
    problems.push("permission must be a non-empty string");
  }
  // Enforce positive integer bounds on approval and client-tool wait timeouts.
  if (options.approvalTimeoutSeconds !== undefined && (!Number.isInteger(options.approvalTimeoutSeconds) || options.approvalTimeoutSeconds <= 0)) {
    problems.push("approvalTimeoutSeconds must be a positive integer");
  }
  if (options.clientToolTimeoutSeconds !== undefined && (!Number.isInteger(options.clientToolTimeoutSeconds) || options.clientToolTimeoutSeconds <= 0)) {
    problems.push("clientToolTimeoutSeconds must be a positive integer");
  }
}

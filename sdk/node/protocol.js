// Protocol version 1 (see sdk/protocol/PROTOCOL.md): request dispatch, calls
// back into Harnest, and the newline-delimited JSON loop used in both modes.

import { randomBytes } from "node:crypto";
import { createInterface } from "node:readline";
import { validate } from "./schema.js";

const PROTOCOL_VERSION = 1;
const MAX_UI_EVENT_BYTES = 65536;

/** Placeholder emitted whenever a Credential is formatted or serialized to JSON. */
export const REDACTED_CREDENTIAL_VALUE = "[REDACTED]";

/** Opaque wrapper around a resolved secret value so logging and JSON.stringify never expose it. */
export class Credential {
  #value;

  constructor(raw) {
    this.#value = raw === undefined || raw === null ? "" : String(raw);
  }

  /** Return the underlying secret value at an authorized boundary. */
  reveal() {
    return this.#value;
  }

  /** Always return "[REDACTED]" when coerced to string. */
  toString() {
    return REDACTED_CREDENTIAL_VALUE;
  }

  /** Always serialize as "[REDACTED]" in JSON.stringify(). */
  toJSON() {
    return REDACTED_CREDENTIAL_VALUE;
  }
}

/** A call back into Harnest failed; kind says why (not_found, denied, error, ...). */
export class HostError extends Error {
  constructor(message, kind = "error", op = "") {
    super(message);
    this.name = "HostError";
    this.kind = kind;
    this.op = op;
  }
}

// Host sends a unit's requests to Harnest mid-call and matches the replies.
class Host {
  #pending = new Map();
  #seq = 0;
  #closed = false;
  #closedReason = "";

  constructor(write) {
    this.write = write;
  }

  call(id, op, args) {
    // Reject immediately if stdin already closed so late calls never hang forever.
    if (this.#closed) {
      return Promise.reject(new HostError(this.#closedReason, "cancelled", op));
    }
    const seq = ++this.#seq;
    return new Promise((resolve, reject) => {
      this.#pending.set(`${id}:${seq}`, { resolve, reject, op });
      this.write({ v: PROTOCOL_VERSION, id, call: { seq, op, args } });
    });
  }

  deliver(message) {
    const reply = message.reply ?? {};
    const key = `${message.id}:${reply.seq}`;
    const waiter = this.#pending.get(key);
    if (!waiter) return;
    this.#pending.delete(key);
    if (reply.error) {
      waiter.reject(new HostError(reply.error.message ?? "host call failed", reply.error.kind ?? "error", waiter.op));
    } else {
      waiter.resolve(reply.ok ?? null);
    }
  }

  /** Fail all in-flight reverse calls with kind "cancelled" and reject future calls. */
  cancelAll(reason) {
    // Keep cancellation idempotent so the original EOF reason is preserved.
    if (this.#closed) return;
    this.#closed = true;
    this.#closedReason = reason;
    const pending = [...this.#pending.values()];
    this.#pending.clear();
    for (const waiter of pending) {
      waiter.reject(new HostError(reason, "cancelled", waiter.op));
    }
  }
}

// Deadline aborts its signal after the call's budget, paused while waiting on Harnest.
class Deadline {
  #controller = new AbortController();
  #remaining;
  #timer = null;
  #started = 0;
  #paused = 0;

  constructor(milliseconds) {
    this.#remaining = milliseconds > 0 ? milliseconds : Infinity;
    this.signal = this.#controller.signal;
    this.#start();
  }

  #start() {
    if (this.#remaining === Infinity || this.signal.aborted) return;
    this.#started = Date.now();
    this.#timer = setTimeout(() => {
      this.#controller.abort(new DOMException("The call ran past its deadline", "TimeoutError"));
    }, Math.max(0, this.#remaining));
    this.#timer.unref?.();
  }

  pause() {
    if (this.#paused++ > 0 || this.#timer === null) return;
    clearTimeout(this.#timer);
    this.#timer = null;
    this.#remaining -= Date.now() - this.#started;
  }

  resume() {
    if (--this.#paused === 0) this.#start();
  }
}

const NO_HOST = {
  call: (_id, op) => Promise.reject(new HostError("this program is not connected to Harnest", "unavailable", op)),
};

export class Suspension {
  constructor(message, state) {
    this.message = String(message);
    this.state = state === undefined ? null : state;
  }
}

/** Ctx carries one call's identity, deadline, and requested effects. */
/** Key of the host call behind Harnest's lifecycle steps. */
export const RUN_STEP = Symbol.for("harnest.step.run");
/** Property that asks the decision model. decide() uses it. */
export const DECIDE = Symbol.for("harnest.decision.evaluate");

export class Ctx {
  #host;
  #id;
  #deadline;

  /** Bind host helpers and worker-local scheduling to this invocation. */
  constructor(request, definition, unit, host = NO_HOST, registry = new Map()) {
    const context = request.ctx ?? {};
    this.#host = host;
    this.#id = request.id ?? "";
    this.unit = unit;
    this.invocationId = context.invocation_id ?? "";
    this.callId = context.call_id ?? "";
    this.sessionId = context.session_id ?? "";
    this.framework = context.framework ?? "";
    this.agentName = context.agent_name ?? "";
    this.parentAgentName = context.parent_agent_name ?? "";
    this.depth = Number.isInteger(context.depth) ? context.depth : 0;
    // Honor explicit host is_root boolean instead of inferring solely from depth.
    this.isRoot = typeof context.is_root === "boolean" ? context.is_root : this.depth === 0;
    this.idempotencyKey = deriveIdempotencyKey(context.idempotency_key, this.invocationId, this.callId);
    // Shallow-copy metadata so handler mutations never alter the decoded request envelope.
    this.metadata = context.metadata && typeof context.metadata === "object" ? { ...context.metadata } : {};
    this.principal = context.principal ?? null;
    this.#deadline = new Deadline(Number(context.deadline_ms));
    this.signal = this.#deadline.signal;
    this.effects = [];
    // Time spent waiting on Harnest (often on a human) does not use up the deadline.
    const call = async (op, args) => {
      this.#deadline.pause();
      try {
        return await this.#host.call(this.#id, op, args);
      } finally {
        this.#deadline.resume();
      }
    };
    // The host accepts deltas only while this provider is serving a model call.
    this.modelDelta = (text, type = "text.delta") => call("model.delta", { text, type });
    this.tools = Object.freeze({ call: (name, input = {}) => call("tool.call", { name, input }) });
    this.sandboxes = new Proxy({}, {
      get: (_, name) =>
        typeof name === "string" && name !== "then"
          ? { run: (code, options = {}) => call("sandbox.run", { name, code, files: options.files ?? [] }) }
          : undefined,
    });
    this.storage = (name) =>
      new Proxy({}, {
        get: (_, method) =>
          typeof method === "string" && method !== "then"
            ? (args = {}) => call("storage.call", { name, method, args })
            : undefined,
      });
    this.state = createStateHelper(call);
    this.journal = createJournalHelper(call);
    this.credentials = createCredentialsHelper(call);
    this.assets = createAssetsHelper(call);
    this.ui = createUIHelper(call);
    this.skills = createSkillsHelper(call);
    this.memory = createMemoryHelper(call);
    this.mcp = (server) => createMCPHelper(call, server);
    // Keep callback registrations scoped to this worker and session.
    this.tasks = Object.freeze({
      ...createWorkHelper(call, registry, this, "task.create"),
      /** Enqueue a named task without waiting for its result. */
      defer: (task, input = {}, options = {}) => call("task.defer", { ...options, task, input }),
    });
    this.cron = createWorkHelper(call, registry, this, "cron.create");
    // The host resolves identity and state from the active call.
    this.lease = Object.freeze({
      /** Read the active lease without mutating the session. */
      snapshot: () => call("session.lease", { action: "snapshot" }),
      /** Merge public state while rejecting protected keys. */
      patchState: (data) => call("session.lease", { action: "patch_state", data }),
      /** Replace public state while preserving runtime keys. */
      replaceState: (data) => call("session.lease", { action: "replace_state", data }),
      /** Replace the application data visible to the caller. */
      replaceApplicationData: (data) => call("session.lease", { action: "replace_application_data", data }),
      /** Merge server-side state under the active lease. */
      patchServerState: (data) => call("session.lease", { action: "patch_server_state", data }),
      /** Replace the trusted server-side state. */
      replaceServerState: (data) => call("session.lease", { action: "replace_server_state", data }),
    });
    /** Start a declared child and bind its operations to this parent turn. */
    this.startSubagent = async (name, timeoutSeconds = 0) => {
      const handle = await call("subagent.call", { action: "start", name, timeout_seconds: timeoutSeconds });
      return Object.freeze({
        /** Run an isolated child turn. */
        run: (input, state) => call("subagent.call", { action: "run", handle, input, state }),
        /** Continue only the current child wait. */
        resume: (payload, state) => call("subagent.call", { action: "resume", handle, payload, state }),
        /** Release the turn-local handle. */
        close: () => call("subagent.call", { action: "close", handle }),
      });
    };
    this.resource = (name) => call("resource.get", { name });
    // Inline responders can return a decision without a suspended turn.
    this.requestApprovalLive = (message, { input, state } = {}) => call("approval.request", { message, input, state });
    this.clientTool = (name, input = {}) => invokeClientTool(call, name, input);
    // Harnest's lifecycle steps use this. It is not part of the public context.
    Object.defineProperty(this, RUN_STEP, { value: (args) => call("step.run", args) });
    // decide() uses this, so it works with the ctx of every hook and tool.
    Object.defineProperty(this, DECIDE, { value: (args) => call("decision.evaluate", args) });
  }

  /** Write one log line; Harnest collects it with the call. */
  log(level, message) {
    const line = String(message).replaceAll("\n", " ");
    process.stderr.write(`[${this.callId}] ${String(level).toUpperCase()} ${this.unit}: ${line}\n`);
  }

  /** Queue a task after this call succeeds. Ignored if it fails or suspends. */
  deferTask(task, input = {}) {
    this.effects.push({ defer_task: { task, input } });
  }

  /** Pause the tool for a human decision; return the result from run(). */
  requestApproval(message, state) {
    return new Suspension(message, state);
  }
}

/**
 * Answer one raw request with exactly one response object. options.appDescription
 * is an optional () => object | null | Promise that answers describe.app.
 */
export async function handle(registry, raw, host = NO_HOST, options = {}) {
  let request;
  try {
    request = JSON.parse(raw);
  } catch (error) {
    return failed("", `malformed request: ${error.message}`);
  }
  // Other protocol versions get a stable kind so hosts can negotiate.
  if (request?.v !== PROTOCOL_VERSION) {
    return failed(request?.id ?? "", `unsupported protocol version ${request?.v}; this library speaks version 1`, false, "unsupported_version");
  }
  if (request.op === "describe") return describe(registry, request.id);
  if (request.op === "describe.app") return describeApp(registry, request.id, options.appDescription);
  if (request.op === "invoke" || request.op === "resume") return call(registry, request, host);
  // Unknown ops get a stable kind so hosts can fall back instead of parsing text.
  return failed(request.id, `unknown operation ${JSON.stringify(request.op)}`, false, "unsupported_op");
}

// describe.app: the unit catalogue plus the app description (null for unit-only workers).
async function describeApp(registry, id, provider) {
  const base = describe(registry, id);
  // Unit declaration problems fail describe.app exactly as they fail describe.
  if (base.failed) return base;
  // Unit-only workers have no provider and report a null app.
  if (typeof provider !== "function") return { ...base, describe: { ...base.describe, app: null } };
  try {
    const app = await provider();
    return { ...base, describe: { ...base.describe, app: app ?? null } };
  } catch (error) {
    // A broken provider must fail loudly rather than advertise a unit-only worker.
    return failed(id, `app description failed: ${error?.message ?? String(error)}`, false, "app_description_failed");
  }
}

/** Validate and serialize the same units for compiled workers and embedded hosts. */
export function describe(registry, id) {
  const units = [];
  const problems = [];
  for (const [name, definition] of [...registry.entries()].sort(([a], [b]) => (a < b ? -1 : 1))) {
    problems.push(...(definition.problems ?? []).map((problem) => `${name}: ${problem}`));
    units.push(descriptor(name, definition));
  }
  if (problems.length > 0) return failed(id, `invalid unit declarations: ${problems.join("; ")}`);
  return { v: PROTOCOL_VERSION, id, describe: { units } };
}

/** Describe registered units identically for workers and embedded hosts. */
function descriptor(name, definition) {
  return {
    name,
    kind: definition.kind,
    description: definition.description ?? "",
    ...(definition.outputSchema ? { output_schema: definition.outputSchema } : {}),
    input_schema: definition.input ?? { type: "object", properties: {} },
    resumable: typeof definition.onResume === "function",
    options: options(definition),
  };
}

function options(definition) {
  const values = {};
  if (definition.durable) values.durable = true;
  if (definition.timeoutSeconds !== undefined) values.timeout_seconds = definition.timeoutSeconds;
  // Private hooks advertise only durable and timeout_seconds per PROTOCOL.md.
  if (definition.kind === "hook") {
    return values;
  }
  if (definition.kind === "tool") {
    return toolOptions(definition, values);
  }
  values.queue = definition.queue;
  values.max_retries = definition.maxRetries;
  // Keep dynamic opt-in separate from fixed schedules.
  if (definition.kind === "cron" && definition.dynamic === true) {
    values.dynamic = true;
    values.agent_managed = definition.agentManaged === true;
  } else if (definition.kind === "cron") {
    values.schedule = definition.schedule;
  }
  return values;
}

// toolOptions emits tool-only descriptor metadata only when explicitly set.
function toolOptions(definition, values) {
  // Keep descriptors minimal by emitting optional fields only when configured.
  if (definition.clientTool) values.client_tool = true;
  if (definition.permission) values.permission = definition.permission;
  if (definition.privateInput) values.private_input = true;
  // The runtime controls the substituted response for private inputs.
  if (definition.privateInputResponse) values.private_input_response = definition.privateInputResponse;
  if (definition.approvalTimeoutSeconds > 0) values.approval_timeout_seconds = definition.approvalTimeoutSeconds;
  if (definition.clientToolTimeoutSeconds > 0) values.client_tool_timeout_seconds = definition.clientToolTimeoutSeconds;
  if (definition.approval) {
    values.approval = definition.approval;
    // The default stays implicit so older runtimes accept the declaration.
    if (definition.onDeny === "end_run") values.on_deny = definition.onDeny;
  }
  return values;
}

// Keep inline functions in their serving registry, isolated from all other workers.
const callbacksByWorker = new WeakMap();

/** Bind a live callback store to a single Unit dispatcher. */
function cronCallbacks(registry) {
  // Create the store only for workers that use the scheduling API.
  if (!callbacksByWorker.has(registry)) callbacksByWorker.set(registry, new Map());
  return callbacksByWorker.get(registry);
}

/** Bind or schedule a task using the current worker and session. */
function createWorkHelper(call, registry, ctx, op) {
  /** Attach explicit execution to the handle, keeping runtime state out of JSON. */
  async function register(payload) {
    const result = await call(op, payload);
    // A schedule already has its own lifecycle. Only a task handle can run directly.
    if (op !== "task.create") return result;
    return Object.freeze({
      ...result,
      /** Invoke once without altering any attached schedules. */
      async run() {
        return (await call("task.run", { task_id: result.task_id })).output;
      },
    });
  }
  return Object.freeze({
    /** Normalize the target before passing the payload to the JSON protocol. */
    async create({ target, ...options }) {
      // The host checks ownership and rejects any attempt to overwrite bound arguments.
      if (op === "cron.create" && typeof target?.task_id === "string") {
        return register({ ...options, task_id: target.task_id });
      }
      // Resolve registered definitions by identity, including anonymous default exports.
      if (target?.kind === "task" && target[Symbol.for("harnest.unit.definition")]) {
        target = [...registry].find(([, value]) => value === target)?.[0] ?? target.name;
      }
      // Stable names can refer to tasks implemented by any Unit worker.
      if (typeof target === "string") return register({ ...options, target });
      // An arbitrary object or ordinary tool definition cannot become an executable target.
      if (typeof target !== "function") throw new TypeError("expected a task name, registered task or callback");
      const key = randomBytes(16).toString("hex");
      const callbacks = cronCallbacks(registry);
      callbacks.set(key, { fn: target, session: ctx.sessionId, principal: ctx.principal });
      try {
        return await register({ ...options, callback_id: key });
      } catch (error) {
        callbacks.delete(key);
        throw error;
      }
    },
  });
}

/** Invoke or release a private callback with a fresh context scoped to its creator. */
export async function invokeCronCallback(registry, ctx, data) {
  const callbacks = cronCallbacks(registry);
  const entry = callbacks.get(data.callback_id);
  // A worker restart or a different session invalidates the handle.
  if (!entry || !ctx.invocationId.startsWith("cron_task_") ||
      ctx.sessionId !== entry.session || ctx.principal !== entry.principal) return false;
  // Release captured data without executing the function on cancellation.
  if (data.release) return callbacks.delete(data.callback_id);
  const output = await entry.fn(ctx, data.arguments ?? {});
  // Return the callback's value exclusively to the explicit caller.
  return data.return_output ? { output: output ?? null } : true;
}

/** Resolve a public unit or the private, scheduler-only callback entrypoint. */
async function call(registry, request, host) {
  let definition = registry.get(request.unit);
  // Never publish the private dispatch handler through describe.
  if (request.unit === "__harnest_cron_callback__" && request.op === "invoke") {
    definition = { input: { type: "object" }, run: (ctx, data) => invokeCronCallback(registry, ctx, data) };
  }
  if (!definition || typeof definition.run !== "function") {
    return failed(request.id, `no unit named ${JSON.stringify(request.unit)} in this program`);
  }
  const ctx = new Ctx(request, definition, request.unit, host, registry);
  try {
    const result = await invoke(definition, ctx, request);
    return outcome(request.id, ctx, result);
  } catch (error) {
    if (!(error instanceof Error)) return failed(request.id, `unit ${request.unit} threw ${String(error)}`);
    if (!error.retryable) ctx.log("error", error.stack ?? error.message);
    return failed(request.id, error.message, Boolean(error.retryable));
  }
}

async function invoke(definition, ctx, request) {
  if (request.op === "resume") {
    if (typeof definition.onResume !== "function") {
      throw new Error(`unit ${request.unit} cannot be resumed: it has no onResume handler`);
    }
    return definition.onResume(ctx, {
      approved: Boolean(request.decision?.approved),
      reason: typeof request.decision?.reason === "string" ? request.decision.reason : "",
      state: request.state ?? null,
    });
  }
  const input = request.input ?? {};
  const problems = validate(definition.input, input);
  if (problems.length > 0) throw new Error(`invalid input: ${problems.join("; ")}`);
  return definition.run(ctx, input);
}

function outcome(id, ctx, result) {
  if (result instanceof Suspension) {
    return { v: PROTOCOL_VERSION, id, suspend: { reason: "approval", message: result.message, state: result.state } };
  }
  const value = result === undefined ? null : result;
  try {
    JSON.stringify(value);
  } catch (error) {
    return failed(id, `result is not JSON-serialisable: ${error.message}`);
  }
  return { v: PROTOCOL_VERSION, id, done: value, effects: ctx.effects };
}

function failed(id, message, retryable = false, kind = undefined) {
  const body = { message, retryable };
  // Only name a kind when one applies, keeping older failed shapes unchanged.
  if (kind) body.kind = kind;
  return { v: PROTOCOL_VERSION, id, failed: body };
}

/**
 * Answer requests until stdin closes. Exec mode uses the same loop: Harnest
 * sends one request and closes stdin after the answer.
 */
export function serveProtocol(units, options = {}) {
  return serve(new Map(units), options);
}

async function serve(registry, options) {
  const pending = new Set();
  const host = new Host(write);
  const lines = createInterface({ input: process.stdin, crlfDelay: Infinity });
  for await (const line of lines) {
    if (!line.trim()) continue;
    const message = parse(line);
    if (message?.reply) {
      host.deliver(message);
      continue;
    }
    // Each request runs concurrently; responses are matched by id.
    const work = handle(registry, line, host, options).then(write);
    pending.add(work);
    work.finally(() => pending.delete(work));
  }
  // Cancel in-flight reverse calls so handlers waiting on replies exit cleanly on EOF.
  host.cancelAll("stdin closed before host reply arrived");
  await Promise.all(pending);
}

// deriveIdempotencyKey honors an explicit key or combines invocation and call IDs.
function deriveIdempotencyKey(explicit, invocationId, callId) {
  if (explicit) return explicit;
  if (invocationId && callId) return `${invocationId}:${callId}`;
  return callId || invocationId;
}

// cleanScopes trims whitespace and removes blank scope entries.
function cleanScopes(scopes) {
  if (!Array.isArray(scopes) || scopes.length === 0) return [];
  return scopes.filter((s) => typeof s === "string").map((s) => s.trim()).filter(Boolean);
}

// createStateHelper builds a namespaced public and server-private session state helper.
function createStateHelper(call, prefix = "") {
  const scopeKey = (raw) => (prefix ? `${prefix}:${raw}` : raw);
  const namespace = (seg) => {
    const trimmed = String(seg ?? "").trim().replace(/^:+|:+$/g, "");
    // Leave the current view unchanged for empty namespace segments.
    if (!trimmed) return createStateHelper(call, prefix);
    return createStateHelper(call, prefix ? `${prefix}:${trimmed}` : trimmed);
  };
  return Object.freeze({
    namespace,
    async get(key) {
      const snap = await call("state.get", {});
      // Return full snapshot when callers omit key.
      if (key === undefined) return snap;
      return snap && typeof snap === "object" ? snap[scopeKey(key)] : undefined;
    },
    set: (key, value) => call("state.set", { key: scopeKey(key), value }),
    update: (updates = {}) => {
      const scoped = {};
      for (const [k, v] of Object.entries(updates)) scoped[scopeKey(k)] = v;
      return call("state.update", { updates: scoped });
    },
    delete: (key) => call("state.delete", { key: scopeKey(key) }),
    serverGet: (key) => call("state.server_get", { key: scopeKey(key) }),
    serverSet: (key, value) => call("state.server_set", { key: scopeKey(key), value }),
    serverDelete: (key) => call("state.server_delete", { key: scopeKey(key) }),
    async serverSnapshot() {
      const snap = await call("state.server_snapshot", {});
      if (!prefix || !snap || typeof snap !== "object") return snap;
      const head = `${prefix}:`;
      const out = {};
      for (const [k, v] of Object.entries(snap)) {
        // Strip namespace prefix so callers observe keys relative to namespace().
        if (k.startsWith(head)) out[k.slice(head.length)] = v;
      }
      return out;
    },
  });
}

// createJournalHelper builds durable session-scoped journal read/write helpers.
function createJournalHelper(call) {
  return Object.freeze({
    get: (key) => call("journal.get", { key }),
    put: (key, value) => call("journal.put", { key, value }),
  });
}

// createCredentialsHelper builds raw get() and redacted resolve() credential helpers with scope forwarding.
function createCredentialsHelper(call) {
  const fetch = (name, options = {}) => {
    const trimmed = String(name ?? "").trim();
    // Reject blank credential names locally before writing to stdout.
    if (!trimmed) return Promise.reject(new HostError("credential name must be non-empty", "error", "credential.get"));
    const args = { name: trimmed };
    const scopes = cleanScopes(options?.scopes);
    // Emit scopes only when non-empty to keep legacy host requests unchanged.
    if (scopes.length > 0) args.scopes = scopes;
    return call("credential.get", args);
  };
  return Object.freeze({
    get: fetch,
    async resolve(name, options = {}) {
      const reply = await fetch(name, options);
      // Support both structured { value } replies and bare string replies.
      const raw = reply && typeof reply === "object" ? reply.value : reply;
      return new Credential(raw);
    },
  });
}

// createAssetsHelper builds binary asset put/get/stat/delete/url helpers.
function createAssetsHelper(call) {
  return Object.freeze({
    put: (filename, mimeType, data) => {
      const dataBase64 = typeof data === "string" ? Buffer.from(data).toString("base64") : Buffer.from(data ?? []).toString("base64");
      return call("asset.put", { filename, mime_type: mimeType, data_base64: dataBase64 });
    },
    get: (assetId) => call("asset.get", { asset_id: assetId }),
    stat: (assetId) => call("asset.stat", { asset_id: assetId }),
    delete: (assetId) => call("asset.delete", { asset_id: assetId }),
    url: (assetId, ttlSeconds = 0) => call("asset.url", { asset_id: assetId, ttl_seconds: ttlSeconds }),
  });
}

// createUIHelper enforces the 64 KiB cap before issuing ui.emit reverse calls.
function createUIHelper(call) {
  return Object.freeze({
    emit(event) {
      const encoded = JSON.stringify(event ?? {});
      // Enforce the 64 KiB payload ceiling locally matching Go/host validation.
      if (Buffer.byteLength(encoded, "utf8") > MAX_UI_EVENT_BYTES) {
        return Promise.reject(new HostError(`ui event exceeds ${MAX_UI_EVENT_BYTES} bytes`, "error", "ui.emit"));
      }
      return call("ui.emit", { event: event ?? {} });
    },
  });
}

// createSkillsHelper builds progressive-disclosure skill listing, loading, and learning helpers.
function createSkillsHelper(call) {
  return Object.freeze({
    list: () => call("skill.list", {}),
    load: (id, version = "") => call("skill.load", { id, version }),
    loadResource: (id, path) => call("skill.load_resource", { id, path }),
    recordOutcome: (successful) => call("skill.record_outcome", { successful: Boolean(successful) }),
    propose(name, reason = "") {
      const trimmed = String(name ?? "").trim();
      // Reject blank proposal names locally before calling the host.
      if (!trimmed) return Promise.reject(new HostError("skill proposal name must be non-empty", "error", "skill.propose"));
      return call("skill.propose", { name: trimmed, reason });
    },
  });
}

// createMemoryHelper builds long-term scoped memory search/store helpers.
function createMemoryHelper(call) {
  return Object.freeze({
    search: (scope, prefix = "", limit = 0) => call("memory.search", { scope, prefix, limit }),
    store: (scope, key, value) => call("memory.store", { scope, key, value }),
  });
}

// createMCPHelper builds MCP tool, resource, and prompt helpers bound to one server name.
function createMCPHelper(call, server) {
  return Object.freeze({
    call: (tool, args = {}) => call("mcp.call", { server, tool, args: args ?? {} }),
    readResource: (uri) => call("mcp.read_resource", { server, uri }),
    getPrompt: (name, args = {}) => call("mcp.get_prompt", { server, name, args: args ?? {} }),
  });
}

// invokeClientTool validates the tool name and dispatches client_tool.request.
function invokeClientTool(call, name, input) {
  const trimmed = String(name ?? "").trim();
  // Reject blank client-tool names before issuing a host request.
  if (!trimmed) return Promise.reject(new HostError("client tool name must be non-empty", "error", "client_tool.request"));
  return call("client_tool.request", { name: trimmed, input: input ?? {} });
}

function parse(line) {
  try {
    return JSON.parse(line);
  } catch {
    return null;
  }
}

function write(response) {
  process.stdout.write(`${JSON.stringify(response)}\n`);
}

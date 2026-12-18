// Protocol version 1 (see sdk/protocol/PROTOCOL.md): request dispatch, calls
// back into Harnest, and the newline-delimited JSON loop used in both modes.

import { createInterface } from "node:readline";
import { validate } from "./schema.js";

const PROTOCOL_VERSION = 1;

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

  constructor(write) {
    this.write = write;
  }

  call(id, op, args) {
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

class Suspension {
  constructor(message, state) {
    this.message = String(message);
    this.state = state === undefined ? null : state;
  }
}

/** Ctx carries one call's identity, deadline, and requested effects. */
class Ctx {
  #host;
  #id;
  #deadline;

  constructor(request, definition, unit, host = NO_HOST) {
    const context = request.ctx ?? {};
    this.#host = host;
    this.#id = request.id ?? "";
    this.unit = unit;
    this.invocationId = context.invocation_id ?? "";
    this.callId = context.call_id ?? "";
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

/** Answer one raw request with exactly one response object. */
export async function handle(registry, raw, host = NO_HOST) {
  let request;
  try {
    request = JSON.parse(raw);
  } catch (error) {
    return failed("", `malformed request: ${error.message}`);
  }
  if (request?.v !== PROTOCOL_VERSION) {
    return failed(request?.id ?? "", `unsupported protocol version ${request?.v}; this library speaks version 1`);
  }
  if (request.op === "describe") return describe(registry, request.id);
  if (request.op === "invoke" || request.op === "resume") return call(registry, request, host);
  return failed(request.id, `unknown operation ${JSON.stringify(request.op)}`);
}

function describe(registry, id) {
  const units = [];
  const problems = [];
  for (const [name, definition] of [...registry.entries()].sort(([a], [b]) => (a < b ? -1 : 1))) {
    problems.push(...(definition.problems ?? []).map((problem) => `${name}: ${problem}`));
    units.push(descriptor(name, definition));
  }
  if (problems.length > 0) return failed(id, `invalid unit declarations: ${problems.join("; ")}`);
  return { v: PROTOCOL_VERSION, id, describe: { units } };
}

function descriptor(name, definition) {
  return {
    name,
    kind: definition.kind,
    description: definition.description ?? "",
    input_schema: definition.input ?? { type: "object", properties: {} },
    resumable: typeof definition.onResume === "function",
    options: options(definition),
  };
}

function options(definition) {
  const values = {};
  if (definition.durable) values.durable = true;
  if (definition.timeoutSeconds !== undefined) values.timeout_seconds = definition.timeoutSeconds;
  if (definition.kind === "tool") {
    if (definition.approval) {
      values.approval = definition.approval;
      // The default stays implicit so older runtimes accept the declaration.
      if (definition.onDeny === "end_run") values.on_deny = definition.onDeny;
    }
    return values;
  }
  values.queue = definition.queue;
  values.max_retries = definition.maxRetries;
  if (definition.kind === "cron") values.schedule = definition.schedule;
  return values;
}

async function call(registry, request, host) {
  const definition = registry.get(request.unit);
  if (!definition || typeof definition.run !== "function") {
    return failed(request.id, `no unit named ${JSON.stringify(request.unit)} in this program`);
  }
  const ctx = new Ctx(request, definition, request.unit, host);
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
    return definition.onResume(ctx, { approved: Boolean(request.decision?.approved), state: request.state ?? null });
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

function failed(id, message, retryable = false) {
  return { v: PROTOCOL_VERSION, id, failed: { message, retryable } };
}

/**
 * Answer requests until stdin closes. Exec mode uses the same loop: Harnest
 * sends one request and closes stdin after the answer.
 */
export function serveProtocol(units) {
  return serve(new Map(units));
}

async function serve(registry) {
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
    const work = handle(registry, line, host).then(write);
    pending.add(work);
    work.finally(() => pending.delete(work));
  }
  await Promise.all(pending);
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

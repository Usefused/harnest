// Embedded native Harnest Loop Runtime executing Go goruntime inside `harnest sidecar` with live JS/TS closures.

import { buildNodeAppWorker } from "./app.js";
import { Ctx, HostError, Suspension } from "./protocol.js";
import { SidecarClient } from "./sidecar.js";

/** Build a protocol v1 unit descriptor from an in-memory Node UnitDefinition. */
function descriptorFromUnit(name, unit) {
  const options = {};
  if (unit.approval !== undefined) options.approval = unit.approval;
  if (unit.onDeny !== undefined) options.on_deny = unit.onDeny;
  if (unit.permission !== undefined) options.permission = unit.permission;
  if (unit.clientTool) options.client_tool = true;
  if (unit.privateInput) options.private_input = true;
  if (unit.durable) options.durable = true;
  if (unit.timeoutSeconds) options.timeout_seconds = unit.timeoutSeconds;
  if (unit.queue) options.queue = unit.queue;
  if (unit.schedule) options.schedule = unit.schedule;
  return {
    name,
    kind: unit.kind || "tool",
    description: unit.description || `Execute ${name}.`,
    input_schema: unit.input || { type: "object", properties: {} },
    resumable: typeof unit.onResume === "function",
    options,
  };
}

/** Build a full Ctx bound to loop.host_call so embedded closures access state, memory, journal, credentials, and requestApproval. */
function makeEmbeddedCtx(client, unitName, unit, meta = {}) {
  const runId = String(meta.run_id || "");
  const callId = String(meta.call_id || "");
  const sessionId = String(meta.session_id || "");
  const host = {
    call: async (_id, op, args) => {
      const reply = await client.request("loop.host_call", {
        run_id: runId,
        call_id: callId,
        session_id: sessionId,
        op,
        args: args || {},
      });
      // Surface Go hostops error kinds as typed HostError instances matching worker protocol semantics.
      if (!reply || !reply.ok) {
        throw new HostError(
          (reply && reply.error_message) || `host op ${op} failed`,
          (reply && reply.error_kind) || "error",
          op,
        );
      }
      return reply.value ?? null;
    },
  };
  return new Ctx(
    {
      id: callId || runId || "embedded",
      ctx: {
        invocation_id: runId,
        call_id: callId,
        session_id: sessionId,
        framework: "harnest",
      },
    },
    unit,
    unitName,
    host,
  );
}

/** Serialize a Suspension into the SidecarProtocol ReverseReply suspended envelope. */
function wrapSuspended(susp) {
  const rawState = susp.state;
  const state = rawState && typeof rawState === "object" && !Array.isArray(rawState) ? rawState : { value: rawState ?? null };
  return { ok: true, suspended: { message: susp.message, state } };
}

/** Runs a native Harnest agent() or graph() inside `harnest sidecar` while keeping JS/TS closures live. */
export class Runtime {
  constructor(appRoot, options = {}) {
    this.appRoot = appRoot;
    this.client = new SidecarClient({
      pack: options.pack,
      binary: options.binary,
      cwd: options.cwd,
      env: options.env,
      onCall: (call) => this._handleReverseCall(call),
    });
    this.handlers = new Map();
    this.initialized = false;
  }

  /** Construct and immediately initialize an embedded Runtime instance. */
  static async start(appRoot, options = {}) {
    const rt = new Runtime(appRoot, options);
    await rt.start();
    return rt;
  }

  /** Spawn the sidecar and initialize the embedded loop with app IR and in-memory unit descriptors. */
  async start() {
    if (this.initialized) return {};
    await this.client.start();
    const worker = buildNodeAppWorker([], this.appRoot);
    const descriptors = [];
    this.handlers.clear();
    for (const [name, unit] of worker.units) {
      descriptors.push(descriptorFromUnit(name, unit));
      this.handlers.set(name, unit);
    }
    const appDesc = typeof worker.appDescription === "function" ? worker.appDescription() : null;
    const hello = await this.client.request("loop.init", { app: appDesc, units: descriptors });
    this.initialized = true;
    return hello || {};
  }

  /** Execute one embedded Harnest Loop turn and return the terminal RunResult object. */
  async run(input, options = {}) {
    await this.start();
    return this.client.request(
      "loop.run",
      {
        input,
        session_id: options.sessionId || options.session_id || "",
        run_id: options.runId || options.run_id || "",
        stream: typeof options.onEvent === "function",
      },
      { onEvent: options.onEvent },
    );
  }

  /** Yield live streaming event frames followed by a terminal `turn.done` event. */
  async *stream(input, options = {}) {
    const queue = [];
    let wake = null;
    let done = false;
    const push = (item) => {
      queue.push(item);
      if (wake) {
        const resolve = wake;
        wake = null;
        resolve();
      }
    };
    const turnPromise = this.run(input, {
      ...options,
      onEvent: (ev) => push(ev),
    }).finally(() => {
      done = true;
      push(null);
    });
    while (true) {
      if (queue.length === 0 && !done) {
        await new Promise((resolve) => {
          wake = resolve;
        });
      }
      const item = queue.shift();
      if (item === null || item === undefined) {
        if (done) break;
        continue;
      }
      yield item;
    }
    const result = await turnPromise;
    yield { type: "turn.done", data: result };
  }

  /** Resume a previously suspended embedded Harnest Loop turn. */
  async resume(continuationId, options = {}) {
    await this.start();
    const params = {
      continuation_id: continuationId,
      session_id: options.sessionId || options.session_id || "",
      run_id: options.runId || options.run_id || "",
      reason: options.reason || "approval",
      state: options.state || {},
      payload: options.payload || {},
      stream: typeof options.onEvent === "function",
    };
    if (options.approved !== undefined) params.approved = Boolean(options.approved);
    return this.client.request("loop.resume", params, { onEvent: options.onEvent });
  }

  /** Shut down the underlying Go sidecar subprocess. */
  async close() {
    this.initialized = false;
    await this.client.close();
  }

  /** Support `await using rt = await Runtime.start(agent)` on modern Node.js runtimes. */
  async [Symbol.asyncDispose]() {
    await this.close();
  }

  /** Dispatch one reverse `unit.invoke` or `unit.resume` call back into the live JS/TS unit closure. */
  async _handleReverseCall(call) {
    const unitName = String(call.unit || "");
    const unit = this.handlers.get(unitName);
    if (!unit) {
      return { ok: false, error: { message: `unknown embedded unit ${unitName}` } };
    }
    const ctx = makeEmbeddedCtx(this.client, unitName, unit, call.context || {});
    const rawInput = call.input && typeof call.input === "object" ? call.input : {};
    try {
      let output;
      if (call.op === "unit.resume") {
        const decision = {
          approved: Boolean(rawInput.approved),
          reason: typeof rawInput.reason === "string" ? rawInput.reason : "",
          state: rawInput.state ?? null,
        };
        // Call the author's onResume handler when present; otherwise apply default approval/denial semantics.
        if (typeof unit.onResume === "function") {
          output = await unit.onResume(ctx, decision);
        } else if (decision.approved) {
          output = { approved: true, state: decision.state };
        } else {
          return { ok: false, error: { message: decision.reason || "tool approval denied" } };
        }
      } else {
        output = await unit.run(ctx, rawInput);
      }
      if (output instanceof Suspension) return wrapSuspended(output);
      const reply = { ok: true, output };
      // Forward deferred task effects recorded during execution or resume.
      if (Array.isArray(ctx.effects) && ctx.effects.length > 0) {
        reply.effects = ctx.effects;
      }
      return reply;
    } catch (err) {
      if (err instanceof Suspension) return wrapSuspended(err);
      const retryable = Boolean(err && err.retryable);
      return {
        ok: false,
        error: { message: err instanceof Error ? err.message : String(err), retryable },
      };
    }
  }
}

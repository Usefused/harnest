// Embedded native Harnest Loop Runtime executing Go goruntime inside `harnest sidecar` with live JS/TS closures.

import { buildNodeAppWorker } from "./app.js";
import { describe, Ctx, HostError, Suspension } from "./protocol.js";
import { SidecarClient } from "./sidecar.js";

/** Build a full Ctx bound to loop.host_call so embedded closures access state, memory, journal, credentials, and requestApproval. */
function makeEmbeddedCtx(client, unitName, unit, meta = {}) {
  const runId = String(meta.run_id || "");
  const callId = String(meta.call_id || "");
  const sessionId = String(meta.session_id || "");
  const host = {
    call: async (_id, op, args) => {
      const reply = await client.request("loop.host_call", {
        run_id: runId,
        // Correlate repeated tool names and concurrent lifecycle steps independently.
        call_id: meta.host_call_id ?? callId,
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
        principal: meta.principal,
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
    const worker = buildNodeAppWorker([], this.appRoot);
    this.handlers = new Map(worker.units);
    const result = describe(this.handlers, "embedded");
    // Reject invalid declarations before opening a sidecar.
    if (result.failed) throw new TypeError(result.failed.message);
    const app = typeof worker.appDescription === "function" ? worker.appDescription() : null;
    await this.client.start();
    let hello;
    try {
      hello = await this.client.request("loop.init", { app, units: result.describe.units });
    } catch (error) {
      // An invalid IR must not leave the sidecar running.
      await this.client.close();
      throw error;
    }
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
        state: options.state,
        metadata: options.metadata,
        principal: { user_id: options.userId ?? options.user_id ?? "", claims: options.claims },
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
      principal: { user_id: options.userId ?? options.user_id ?? "", claims: options.claims },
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
    try {
      // Jobs and resource cleanup can still call application functions during close.
      if (this.initialized) await this.client.request("loop.close", {});
    } finally {
      this.initialized = false;
      await this.client.close();
    }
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

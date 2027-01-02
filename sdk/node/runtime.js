// Embedded native Harnest Loop Runtime executing Go goruntime inside `harnest sidecar` with live JS/TS closures.

import { buildNodeAppWorker } from "./app.js";
import { describe, Ctx, HostError, Suspension, invokeCronCallback } from "./protocol.js";
import { SidecarClient } from "./sidecar.js";

/** Build a full Ctx bound to loop.host_call so embedded closures access state, memory, journal, credentials, and requestApproval. */
function makeEmbeddedCtx(client, unitName, unit, registry, meta = {}) {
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
        framework: meta.framework || "harnest",
        agent_name: meta.agent_name,
        parent_agent_name: meta.parent_agent_name,
        depth: meta.depth,
        is_root: meta.is_root,
        idempotency_key: meta.idempotency_key,
        metadata: meta.metadata,
        principal: meta.principal,
      },
    },
    unit,
    unitName,
    host,
    registry,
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
  /** Retain explicitly supplied tasks and crons alongside the app's inline units. */
  constructor(appRoot, options = {}) {
    this.units = Object.entries(options.units ?? {});
    this.appRoot = appRoot;
    this.pack = options.pack ? String(options.pack) : "";
    this.workspace = { directory: options.workspace ?? "", editable: options.editable ?? false };
    this.client = new SidecarClient({
      binary: options.binary,
      cwd: options.cwd,
      env: options.env,
      onCall: (call) => this._handleReverseCall(call),
    });
    this.handlers = new Map();
    this.initialized = false;
  }

  /** Construct a host for a trusted compiled directory without importing ambient units. */
  static fromBundle(directory, options = {}) {
    // Compiled workers must remain the only registration source, and compiled bundles already include their Pack.
    if (!directory || Object.keys(options.units ?? {}).length) throw new TypeError("a bundle needs a directory and its own units");
    if (options.pack) throw new TypeError("a compiled bundle already includes its pack; pass pack only to Runtime.start(agent, { pack })");
    const runtime = new Runtime(null, options);
    runtime.bundle = directory;
    return runtime;
  }

  /** Construct and immediately initialize an embedded Runtime instance. */
  static async start(appRoot, options = {}) {
    const rt = new Runtime(appRoot, options);
    await rt.start();
    return rt;
  }

  /** Describe only the live root and its registered handlers. */
  _describeLive() {
    const worker = buildNodeAppWorker([], this.appRoot);
    this.handlers = new Map(worker.units);
    for (const [name, definition] of this.units) {
      // Never let a supplemental task replace another handler or invent an unnamed unit.
      if (!name || this.handlers.has(name)) throw new TypeError("missing or duplicate embedded unit " + name);
      this.handlers.set(name, definition);
    }
    const result = describe(this.handlers, "embedded");
    // Reject invalid declarations before opening a sidecar.
    if (result.failed) throw new TypeError(result.failed.message);
    const app = typeof worker.appDescription === "function" ? worker.appDescription() : null;
    return { app, units: result.describe.units };
  }

  /** Initialize one sidecar from either a live app or a compiled directory. */
  async start() {
    // A running host keeps its existing workers and stores.
    if (this.initialized) return {};
    const params = this.bundle ? { bundle: this.bundle } : this._describeLive();
    // Forward optional company CLI Pack when starting a live embedded agent.
    if (this.pack) params.pack = this.pack;
    await this.client.start();
    let hello;
    try {
      hello = await this.client.request("loop.init", { ...params, workspace: this.workspace });
    } catch (error) {
      // An invalid IR must not leave the sidecar running.
      await this.client.close();
      throw error;
    }
    this.initialized = true;
    return hello || {};
  }

  /** Serve this runtime's HTTP routes until close and return the bound base URL. */
  async serve({ host = "127.0.0.1", port = 0, allowRemote = false } = {}) {
    await this.start();
    return this.client.request("loop.serve", { host, port, allow_remote: allowRemote });
  }

  /** Replay one EvalSet under the host identity and return a structured report. */
  async evaluate(set, { userId = "", config = {} } = {}) {
    await this.start();
    return this.client.request("loop.evaluate", { set, user_id: userId, config });
  }

  /** Stream CLI-compatible output to a synchronous line writer. */
  async runTo(input, write, { format = "text", ...options } = {}) {
    // Fail before any tools run if the caller cannot consume the selected format.
    if (typeof write !== "function" || !["text", "json", "ndjson"].includes(format)) throw new TypeError("invalid output writer or format");
    let failure;
    /** Preserve write errors without interrupting the shared protocol reader. */
    const onEvent = event => {
      // Do not append output after a failed write.
      if (!failure) {
        try { write(event.data.line); } catch (error) { failure = error; }
      }
    };
    await this._run(input, { ...options, onEvent }, format);
    // Surface sink errors to the owner of this run only.
    if (failure) throw failure;
  }

  /** Execute one embedded Harnest Loop turn and return the terminal RunResult object. */
  async run(input, options = {}) {
    return this._run(input, options);
  }

  /** Share all identity and session handling between structured and formatted calls. */
  async _run(input, options, format) {
    await this.start();
    return this.client.request(
      "loop.run",
      {
        input, format,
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

  /** Read the active feedback form, stored vote, revision, and expiry for a direct run without HTTP. */
  async getFeedback(responseId, options = {}) {
    await this.start();
    const params = {
      response_id: responseId,
      session_id: options.sessionId || options.session_id || "",
      user_id: options.userId ?? options.user_id ?? "",
    };
    // Forward caller claims only when supplied so hooks see the same principal context.
    if (options.claims !== undefined) params.claims = options.claims;
    return this.client.request("loop.feedback_get", params);
  }

  /** Validate, run feedback hooks, and persist a user vote for a direct run without HTTP. */
  async submitFeedback(responseId, options = {}) {
    await this.start();
    const params = {
      response_id: responseId,
      rating: options.rating || "",
      reason: options.reason || "",
      comment: options.comment || "",
      correction: options.correction || "",
      session_id: options.sessionId || options.session_id || "",
      user_id: options.userId ?? options.user_id ?? "",
    };
    // Forward optional claims and optimistic concurrency revision when supplied.
    if (options.claims !== undefined) params.claims = options.claims;
    const expectedRev = options.expectedRevision ?? options.expected_revision;
    if (expectedRev !== undefined) params.expected_revision = expectedRev;
    return this.client.request("loop.feedback_submit", params);
  }

  /** Withdraw a user vote for a direct run without HTTP and return the new revision. */
  async deleteFeedback(responseId, options = {}) {
    await this.start();
    const params = {
      response_id: responseId,
      session_id: options.sessionId || options.session_id || "",
      user_id: options.userId ?? options.user_id ?? "",
    };
    // Forward optional claims and optimistic concurrency revision when supplied.
    if (options.claims !== undefined) params.claims = options.claims;
    const expectedRev = options.expectedRevision ?? options.expected_revision;
    if (expectedRev !== undefined) params.expected_revision = expectedRev;
    const reply = await this.client.request("loop.feedback_delete", params);
    // Fail closed instead of silently returning revision 0 if the sidecar reply is malformed.
    if (!reply || typeof reply.revision !== "number") {
      throw new Error("invalid loop.feedback_delete reply");
    }
    return reply.revision;
  }

  /** Shut down the underlying Go sidecar subprocess. */
  async close() {
    try {
      // Jobs and resource cleanup can still call application functions during close.
      if (this.initialized) await this.client.request("loop.close", {});
    } finally {
      this.initialized = false;
      this.handlers = new Map();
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
    let unit = this.handlers.get(unitName);
    // Dispatch scheduler handles privately using the compiled worker's owner checks.
    if (unitName === "__harnest_cron_callback__" && call.op === "unit.invoke") {
      unit = { run: (ctx, data) => invokeCronCallback(this.handlers, ctx, data) };
    }
    if (!unit) {
      return { ok: false, error: { message: `unknown embedded unit ${unitName}` } };
    }
    const ctx = makeEmbeddedCtx(this.client, unitName, unit, this.handlers, call.context || {});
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

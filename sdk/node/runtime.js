// Embedded native Harnest Loop Runtime executing Go goruntime inside `harnest sidecar` with live JS/TS closures.

import { buildNodeAppWorker } from "./app.js";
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
    options,
  };
}

/** Construct a lightweight unit execution context for in-memory embedded closures. */
function makeEmbeddedCtx(meta = {}) {
  return {
    invocationId: String(meta.run_id || ""),
    callId: String(meta.call_id || ""),
    sessionId: String(meta.session_id || ""),
    framework: "harnest",
    agentName: "",
    parentAgentName: "",
    depth: 0,
    isRoot: true,
  };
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

  /** Dispatch one reverse `unit.invoke` call back into the live JS/TS unit closure. */
  async _handleReverseCall(call) {
    const unitName = String(call.unit || "");
    const unit = this.handlers.get(unitName);
    if (!unit) {
      return { ok: false, error: { message: `unknown embedded unit ${unitName}` } };
    }
    const ctx = makeEmbeddedCtx(call.context || {});
    try {
      const output = await unit.run(ctx, call.input || {});
      return { ok: true, output };
    } catch (err) {
      const retryable = Boolean(err && err.retryable);
      return {
        ok: false,
        error: { message: err instanceof Error ? err.message : String(err), retryable },
      };
    }
  }
}

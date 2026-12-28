// Defines the TypeScript version of the portable runtime fixture using the unified lifecycle.* API.
import { appendFileSync } from "node:fs";
import { tool, agent, model, configureApp, everyTurns, sampleRuns, lifecycle } from "@harnest/sdk";

/** Append one trace operation name to the shared parity trace file. */
function record(op) {
  appendFileSync("PARITY_TRACE", op + "\n");
}

const probe = tool({
  name: "probe", description: "Check service callbacks",
  /** Verify the live service callbacks and the originating stream. */
  async run(ctx) {
    // A negative decision, hidden skill or missing projection is a failure.
    if (!(await ctx.requestApprovalLive("check")).approved) throw Error("approval failed");
    if (await ctx.clientTool("test") !== "done") throw Error("client response failed");
    if ((await ctx.skills.list()).length !== 1) throw Error("skills unavailable");
    // A listed resource must be readable by the active agent.
    if (await ctx.skills.loadResource("sample", "readme.txt") !== "note") throw Error("skill resource unavailable");
    if (!(await ctx.resource("state")).ready) throw Error("resource unavailable");
    await ctx.ui.emit({ type: "probe" });
    // Only the live host supplies the standalone task.
    if (typeof embeddedTask !== "undefined") {
      const named = await ctx.tasks.create({ name: "named", target: "embeddedTask" });
      const inline = await ctx.tasks.create({ name: "inline", target: () => 41 });
      if (await named.run() !== 42 || await inline.run() !== 41) throw Error("task result mismatch");
    }
    // A live callback must carry the parent lease and child grants.
    if (ctx.agentName !== "review" || !ctx.isRoot || ctx.framework !== "harnest") throw Error("missing unit context");
    // Snapshot reads must use this call’s session.
    if ((await ctx.lease.snapshot()).id !== ctx.sessionId) throw Error("invalid lease");
    const child = await ctx.startSubagent("helper", 10);
    try {
      // Require a real nested model response.
      if ((await child.run("help")).status !== "done") throw Error("child turn failed");
      record("child.done");
    } finally {
      await child.close();
    }
    record("host.probe");
    return "verified";
  },
});

const root = agent({
  tools: [probe],
  subagents: [agent({ name: "helper", instructions: "Assist", model: model({ name: "helper_model", provider: "local", model: "child" }) })],
  name: "review", instructions: "Review", history: "turn", maxSteps: 3, maxTokens: 500,
  maxToolConcurrency: 2, doomLoopThreshold: 2,
  model: model({ provider: "local", model: "echo", topP: 0.7, promptCache: false }),
  tokenPolicy: { maxModelCalls: 2, enforce: false }, outputPolicy: { toolActivity: false },
});

const sessions = new Map();
const resources = new Set();

configureApp({
  crons: { reminder: { dynamic: true, agentTurn: true, agentManaged: true, maxRetries: 0 } },
  runtime: {
    auth: { mode: "header", headerName: "X-User" },
    decisions: { safe: { kind: "predicate", prompt: "Safe?" } },
    protectedStateKeys: ["owner"], outputPolicy: { thinking: false }, feedbackConfig: { enabled: false, ttlSeconds: 25 },
  },
});

lifecycle.memory({
  capture: { notes: "Notes" }, when: everyTurns(1),
  load: (_, q) => "remember-" + q.user_id,
  extract: () => ({ fields: { notes: "fixture" } }),
  save: () => record("memory.save"),
});

lifecycle.evalsImprovement({
  select: sampleRuns(1),
  /** Score finished runs without a network model. */
  judge() {
    record("evals_improvement.judge");
    return { scores: { ok: 1 } };
  },
});

lifecycle.modelProvider("local", async (ctx, data) => {
  record("model.stream");
  // Check worker ownership before inspecting the request.
  if (!resources.has("state")) throw Error("missing app resource");
  // A child does not load its parent’s memory.
  if (data.model_id === "child") {
    record("child.stream");
    return { text: "child" };
  }
  // Require both the memory and model lifecycle callbacks.
  if (!data.prepared || !JSON.stringify(data.messages).includes("remember-ada")) throw Error("missing lifecycle input");
  // Request the tool only on the first inference.
  if (!resources.has("probed")) {
    resources.add("probed");
    const calls = [{ id: "p", name: "probe", arguments: {} }];
    // Bundle fixtures also have a Python tool that uses a company's pack.
    if (JSON.stringify(data.tools ?? []).includes("governed")) {
      calls.push({ id: "g", name: "governed", arguments: { prompt: "check" } });
    }
    return { tool_calls: calls };
  }
  await ctx.modelDelta("answer");
  return { text: "answer" };
});

lifecycle.modelLifecycle({
  before: (_, req) => { record("model.before"); req.prepared = true; return req; },
  after: () => { record("model.after"); return { text: "answer!" }; },
  onError: () => record("model.error"),
  close: () => record("model.close"),
});

lifecycle.sessionStore({
  put: (_, { session }) => { record("store.session.put"); sessions.set(session.id, session); },
  get: (_, { session_id }) => { record("store.session.get"); return sessions.get(session_id) ?? null; },
});
lifecycle.assetStore({
  get: () => { record("store.asset.get"); return { id: "asset" }; },
});
lifecycle.memoryStore({
  get: () => { record("store.memory.get"); return { value: "note", found: true }; },
});
lifecycle.durabilityStore({
  acquireLease: () => { record("store.durability.acquire_lease"); return true; },
});
lifecycle.durabilityCodec({
  encode: () => { record("store.durability.encode"); return "b2s="; },
  decode: (_, { data }) => { record("store.durability.decode"); return { codec: data }; },
});
lifecycle.customStore("records", (_, req) => { record("store.custom"); return req.method; });
lifecycle.credentials(() => { record("credential.resolve"); return "fixture"; });
lifecycle.skillSource("library", {
  list: () => { record("skill.list"); return { items: [{ id: "sample", name: "sample", description: "Example" }] }; },
  resource: () => { record("skill.resource"); return { content: "note" }; },
});
lifecycle.telemetry({
  export: () => record("telemetry.export"),
  shutdown: () => record("telemetry.shutdown"),
});
lifecycle.sandboxProvider("box", () => { record("sandbox.run"); return { status: "ok", stdout: "box" }; });
lifecycle.httpRoute("/fixture", () => { record("http.request"); return { status: 201, body: "b2s=" }; });
lifecycle.onlineEvaluator(() => { record("eval.score"); return { passed: 1 }; });
lifecycle.evalExporter(() => record("eval.export"));
lifecycle.interaction({
  approve: () => { record("approval.request"); return { approved: true }; },
  clientTool: () => { record("client_tool.request"); return { output: "done" }; },
});
lifecycle.tokenScope("review", () => { record("token.scope"); return { max_model_calls: 3 }; });
lifecycle.resource("state", {
  start: () => { record("resource.start"); resources.add("state"); },
  close: () => { record("resource.close"); resources.delete("state"); },
  get: () => { record("resource.get"); return { ready: resources.has("state") }; },
});
lifecycle.tokenCounter("review", () => { record("token.count"); return { tokens: 5 }; });
lifecycle.tokenObserver("review", () => record("token.observe"));
lifecycle.toolSelector("review", (_, { tools }) => { record("token.select"); return tools; });
lifecycle.requestTransform("review", (_, input) => { record("token.transform"); return input; });

export default root;

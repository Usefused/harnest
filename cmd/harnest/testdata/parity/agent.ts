// Defines the TypeScript version of the portable runtime fixture.
import { appendFileSync } from "node:fs";
import { tool, agent, model, configureApp, everyTurns, sampleRuns, registerMemory, registerEvalsImprovement, registerProvider } from "@harnest/sdk";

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
      const named = await ctx.tasks.create({name:"named", target:"embeddedTask"});
      const inline = await ctx.tasks.create({name:"inline", target:() => 41});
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
      appendFileSync("PARITY_TRACE", "child.done\n");
    } finally {
      await child.close();
    }
    appendFileSync("PARITY_TRACE", "host.probe\n");
    return "verified";
  },
});

const root = agent({
  tools: [probe],
  subagents: [agent({name:"helper", instructions:"Assist", model:model({name:"helper_model", provider:"local", model:"child"})})],
  name: "review", instructions: "Review", history: "turn", maxSteps: 3, maxTokens: 500,
  maxToolConcurrency: 2, doomLoopThreshold: 2,
  model: model({ provider: "local", model: "echo", topP: 0.7, promptCache: false }),
  tokenPolicy: { maxModelCalls: 2, enforce: false }, outputPolicy: { toolActivity: false },
});

const sessions = new Map();
const resources = new Set();

/** Respond deterministically to each service reached by the fixture. */
async function provider(ctx, req) {
  // Only operation names belong in the shared test trace.
  appendFileSync("PARITY_TRACE", req.operation + "\n");
  const data = req.input || {};
  // Keep the final answer dependent on the entire request pipeline.
  switch (req.operation) {
    // Resource initialization must be visible to providers in the same app.
    case "resource.start": resources.add(req.name); return null;
    case "resource.close": resources.delete(req.name); return null;
    // Test trusted turn policy, interactive requests and the managed resource projection.
    case "eval.score": return { passed: 1 };
    case "token.scope": return { max_model_calls: 3 };
    case "approval.request": return { approved: true };
    case "client_tool.request": return { output: "done" };
    case "resource.get": return { ready: resources.has("state") };
    case "model.before": data.prepared = true; break;
    case "model.stream":
      // Check worker ownership before inspecting the request.
      if (!resources.has("state")) throw Error("missing app resource");
      // A child does not load its parent’s memory.
      if (data.model_id === "child") {
        appendFileSync("PARITY_TRACE", "child.stream\n");
        return {text:"child"};
      }
      // Require both the memory and model lifecycle callbacks.
      if (!data.prepared || !JSON.stringify(data.messages).includes("remember-ada")) throw Error("missing lifecycle input");
      // Request the tool only on the first inference.
      if (!resources.has("probed")) {
        resources.add("probed");
        const calls = [{ id: "p", name: "probe", arguments: {} }];
        // Bundle fixtures additionally supply a governed Python framework unit.
        if (JSON.stringify(data.tools ?? []).includes("governed")) {
          calls.push({ id: "g", name: "governed", arguments: { prompt: "check" } });
        }
        return { tool_calls: calls };
      }
      await ctx.modelDelta("answer");
      return { text: "answer" };
    case "model.after": return { text: "answer!" };
    case "token.count": return { tokens: 5 };
    case "token.select": return data.tools;
    case "store.durability.encode": return { data: "b2s=" };
    case "store.durability.decode": return { value: { codec: data.data } };
    case "store.session.put": sessions.set(data.session.id, data.session); return null;
    case "store.session.get": return { session: sessions.get(data.session_id) ?? null };
    case "store.memory.get": return { value: "note", found: true };
    case "store.asset.get": return { asset: { id: "asset" } };
    case "sandbox.run": return { status: "ok", stdout: "box" };
    case "skill.resource": return { content: "note" };
    case "skill.list": return { items: [{ id: "sample", name: "sample", description: "Example" }] };
    case "store.durability.acquire_lease": return { acquired: true };
    case "store.custom": return { result: data.method };
    case "credential.resolve": return { credential: "fixture" };
    case "http.request": return { status: 201, body: "b2s=" };
  }
  return data;
}

configureApp({ crons: { reminder: { dynamic: true, agentTurn: true, agentManaged: true, maxRetries: 0 } }, runtime: {
  auth: {mode:"header", headerName:"X-User"},
  decisions: { safe: {kind:"predicate", prompt:"Safe?"} },
  protectedStateKeys: ["owner"], outputPolicy: { thinking: false }, feedbackConfig: { enabled: false, ttlSeconds: 25 },
} });
registerMemory({
  capture: { notes: "Notes" }, when: everyTurns(1),
  load: (_, q) => "remember-" + q.user_id,
  extract: () => ({ fields: { notes: "fixture" } }),
  save: () => appendFileSync("PARITY_TRACE", "memory.save\n"),
});
registerEvalsImprovement({
  select: sampleRuns(1),
  /** Score finished runs without a network model. */
  judge() {
    appendFileSync("PARITY_TRACE", "evals_improvement.judge\n");
    return { scores: { ok: 1 } };
  },
});
registerProvider("modelProvider", "local", provider);
registerProvider("modelLifecycle", "default", provider);
registerProvider("sessionStore", "default", provider);
registerProvider("assetStore", "default", provider);
registerProvider("memoryStore", "default", provider);
registerProvider("durabilityStore", "default", provider);
registerProvider("durabilityCodec", "default", provider);
registerProvider("customStore", "records", provider);
registerProvider("credentialProvider", "default", provider);
registerProvider("skillSource", "library", provider);
registerProvider("spanExporter", "default", provider);
registerProvider("sandboxProvider", "box", provider);
registerProvider("httpRoute", "/fixture", provider);
registerProvider("onlineEvaluator", "default", provider);
registerProvider("evalExporter", "default", provider);
registerProvider("interaction", "default", provider);
registerProvider("tokenScope", "review", provider);
registerProvider("resource", "state", provider);
registerProvider("tokenCounter", "review", provider);
registerProvider("tokenObserver", "review", provider);
registerProvider("toolSelector", "review", provider);
registerProvider("requestTransform", "review", provider);
export default root;

// Defines the TypeScript version of the portable runtime fixture.
import { appendFileSync } from "node:fs";
import { agent, model, configureApp, everyTurns, sampleRuns, registerMemory, registerEvalsImprovement, registerProvider } from "@harnest/sdk";

const root = agent({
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
    case "model.before": data.prepared = true; break;
    case "model.stream":
      // Check worker ownership before inspecting the request.
      if (!resources.has("state")) throw Error("missing app resource");
      // Require both the memory and model lifecycle callbacks.
      if (!data.prepared || !JSON.stringify(data.messages).includes("remember-ada")) throw Error("missing lifecycle input");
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
    case "skill.list": return { items: [{ id: "sample", name: "sample", description: "Example" }] };
    case "store.durability.acquire_lease": return { acquired: true };
    case "store.custom": return { result: data.method };
    case "credential.resolve": return { credential: "fixture" };
    case "http.request": return { status: 201, body: "b2s=" };
  }
  return data;
}

configureApp({ crons: { reminder: { dynamic: true, agentTurn: true, agentManaged: true, maxRetries: 0 } }, runtime: {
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
registerProvider("resource", "state", provider);
registerProvider("tokenCounter", "review", provider);
registerProvider("tokenObserver", "review", provider);
registerProvider("toolSelector", "review", provider);
registerProvider("requestTransform", "review", provider);
export default root;

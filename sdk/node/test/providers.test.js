// Unit tests verifying all 22 typed lifecycle.* providers, wire dispatch, defaults, and error guards.

import assert from "node:assert/strict";
import test, { beforeEach } from "node:test";
import * as sdk from "../index.js";
import { buildNodeAppWorker, Credential, lifecycle, resetAppRegistry } from "../index.js";
import { shapes } from "../portable.js";

beforeEach(resetAppRegistry);

/** Look up the registered private unit for one (kind, name) binding and invoke it like goappbridge. */
async function callBinding(kind, name, operation, input = {}, ctx = {}) {
  const { units, appDescription } = buildNodeAppWorker([]);
  const bindings = appDescription().runtime.bindings;
  const entry = Object.entries(bindings).find(([, spec]) => spec.kind === kind && spec.name === name);
  assert.ok(entry, `missing binding for ${kind}:${name}`);
  const [unitId] = entry;
  const pair = units.find(([id]) => id === unitId);
  assert.ok(pair, `missing unit for ${unitId}`);
  return pair[1].run(ctx, { name, operation, input });
}

/** Verify removed raw registration helpers are no longer exported from @harnest/sdk. */
test("removed raw registration helpers are absent from @harnest/sdk exports", () => {
  const removed = [
    "registerProvider",
    "registerFactory",
    "runFactoryPhase",
    "runAllFactoryPhases",
    "registerMemory",
    "registerCompaction",
    "registerEvalsImprovement",
    "registerSkillsImprovement",
    "registerSmallModel",
    "registerDecisionModel",
  ];
  for (const name of removed) {
    assert.equal(name in sdk, false, `${name} should not be exported`);
  }
});

/** Verify all 22 canonical IR provider kinds register cleanly through typed lifecycle.* methods. */
test("all 22 typed lifecycle providers bind every IR provider kind and dispatch wire operations", async () => {
  const sessions = new Map();
  const events = [];

  lifecycle.modelProvider("local", async (_ctx, req) => ({ text: `echo:${req.model_id}:${req.prepared}` }));
  lifecycle.modelLifecycle({
    before: (_ctx, req) => ({ ...req, prepared: true }),
    after: (_ctx, res) => ({ ...res, text: `${res.text}!` }),
    onError: () => { events.push("model.error"); },
    close: () => { events.push("model.close"); },
  });
  lifecycle.sessionStore({
    put: (_ctx, { session }) => { sessions.set(session.id, session); },
    get: (_ctx, { session_id }) => sessions.get(session_id) ?? null,
    list: () => Array.from(sessions.values()),
    delete: (_ctx, { session_id }) => { sessions.delete(session_id); },
    getJournal: (_ctx, { key }) => ({ value: `j:${key}`, found: true }),
    putJournal: (_ctx, { key }) => { events.push(`journal:${key}`); },
  });
  lifecycle.assetStore({
    put: (_ctx, req) => ({ id: "a1", mime_type: req.mime_type }),
    get: (_ctx, { asset_id }) => ({ id: asset_id }),
    delete: (_ctx, { asset_id }) => { events.push(`asset.del:${asset_id}`); },
  });
  lifecycle.memoryStore({
    put: (_ctx, { key }) => { events.push(`mem.put:${key}`); },
    get: (_ctx, { key }) => ({ value: `v:${key}`, found: true }),
    search: () => ({ k1: "v1" }),
    delete: (_ctx, { key }) => { events.push(`mem.del:${key}`); },
  });
  lifecycle.durabilityStore({
    saveRunStatus: (_ctx, rec) => { events.push(`run:${rec.run_id}`); },
    getRunStatus: (_ctx, { run_id }) => ({ run_id, session_id: "s1", status: "done" }),
    listRunStatuses: () => [{ run_id: "r1", session_id: "s1", status: "done" }],
    saveWait: (_ctx, rec) => { events.push(`wait:${rec.continuation_id}`); },
    getWait: (_ctx, { continuation_id }) => ({ continuation_id, run_id: "r1", session_id: "s1", reason: "approval", status: "waiting" }),
    listWaits: () => [],
    deleteWait: (_ctx, { continuation_id }) => { events.push(`wait.del:${continuation_id}`); },
    acquireLease: () => true,
    releaseLease: (_ctx, { run_id }) => { events.push(`lease.rel:${run_id}`); },
    saveA2ATask: (_ctx, rec) => { events.push(`a2a:${rec.id}`); },
    getA2ATask: (_ctx, { task_id }) => ({ id: task_id, state: "completed" }),
    listA2ATasks: () => [],
  });
  lifecycle.durabilityCodec({
    encode: (_ctx, { value }) => Buffer.from(JSON.stringify(value)),
    decode: (_ctx, { data }) => JSON.parse(Buffer.from(data, "base64").toString("utf8")),
  });
  const oauthTokens = new Map();
  lifecycle.mcpOAuthStore({
    getToken: (_ctx, { user_id, server_id }) => oauthTokens.get(`${user_id}:${server_id}`) ?? null,
    putToken: (_ctx, { user_id, server_id, token }) => { oauthTokens.set(`${user_id}:${server_id}`, token); },
    deleteToken: (_ctx, { user_id, server_id }) => { oauthTokens.delete(`${user_id}:${server_id}`); },
    listUserServers: () => ["github"],
  });
  lifecycle.customStore("records", {
    lookup: (_ctx, args) => `found:${args.id}`,
  });
  lifecycle.credentials((_ctx, req) => new Credential(`secret:${req.audience}`));
  lifecycle.skillSource("lib", {
    list: () => ({ items: [{ id: "s1", name: "s1", description: "Skill" }] }),
    load: (_ctx, { id }) => ({ descriptor: { id, name: id, description: "Skill" }, content: "# Skill" }),
    resource: (_ctx, { path }) => ({ content: `res:${path}` }),
  });
  lifecycle.telemetry({
    export: (_ctx, { spans }) => { events.push(`spans:${spans.length}`); },
    shutdown: () => { events.push("telemetry.shutdown"); },
  });
  lifecycle.sandboxProvider("box", (_ctx, req) => ({ status: "succeeded", exit_code: 0, stdout: req.code, stderr: "", files: [] }));
  lifecycle.httpRoute("/ping", () => ({ status: 201, body: Buffer.from("ok") }));
  lifecycle.resource("db", {
    start: () => { events.push("db.start"); },
    get: () => ({ ready: true }),
    close: () => { events.push("db.close"); },
  });
  lifecycle.tokenCounter("review", () => ({ tokens: 7 }));
  lifecycle.tokenObserver("review", (_ctx, report) => { events.push(`obs:${report.phase}`); });
  lifecycle.toolSelector("review", (_ctx, { tools }) => tools);
  lifecycle.requestTransform("review", (_ctx, input) => ({ ...input, transformed: true }));
  lifecycle.tokenScope("review", () => ({ max_model_calls: 4 }));
  lifecycle.interaction({
    approve: () => ({ approved: true }),
    clientTool: (_ctx, req) => ({ output: `client:${req.name}` }),
  });
  lifecycle.onlineEvaluator(() => ({ passed: 1 }));
  lifecycle.evalExporter((_ctx, ev) => { events.push(`eval:${ev.type}`); });

  const { appDescription } = buildNodeAppWorker([]);
  const boundKinds = Object.values(appDescription().runtime.bindings).map((b) => b.kind).sort();
  assert.deepEqual(boundKinds, [...shapes.Providers].sort());

  // Exercise wire envelopes across single-op and multi-op providers.
  const prepared = await callBinding("modelLifecycle", "default", "model.before", { model_id: "m1" });
  assert.equal(prepared.prepared, true);
  const streamed = await callBinding("modelProvider", "local", "model.stream", prepared);
  assert.deepEqual(streamed, { text: "echo:m1:true" });
  assert.deepEqual(await callBinding("modelLifecycle", "default", "model.after", streamed), { text: "echo:m1:true!" });
  await callBinding("modelLifecycle", "default", "model.error", {});
  await callBinding("modelLifecycle", "default", "model.close", {});

  await callBinding("sessionStore", "default", "store.session.put", { session: { id: "s1" } });
  assert.deepEqual(await callBinding("sessionStore", "default", "store.session.get", { session_id: "s1" }), { session: { id: "s1" } });
  assert.deepEqual(await callBinding("sessionStore", "default", "store.session.list", { user_id: "u1" }), { sessions: [{ id: "s1" }] });
  assert.deepEqual(await callBinding("sessionStore", "default", "store.session.get_journal", { session_id: "s1", key: "k" }), { value: "j:k", found: true });
  await callBinding("sessionStore", "default", "store.session.delete", { session_id: "s1" });

  assert.deepEqual(await callBinding("assetStore", "default", "store.asset.get", { asset_id: "a1" }), { asset: { id: "a1" } });
  assert.deepEqual(await callBinding("memoryStore", "default", "store.memory.get", { scope: "s", key: "k" }), { value: "v:k", found: true });
  assert.deepEqual(await callBinding("memoryStore", "default", "store.memory.search", { scope: "s", prefix: "", limit: 5 }), { items: { k1: "v1" } });
  assert.deepEqual(await callBinding("durabilityStore", "default", "store.durability.acquire_lease", { run_id: "r", owner: "o", ttl_ms: 100 }), { acquired: true });

  const encoded = await callBinding("durabilityCodec", "default", "store.durability.encode", { value: { ok: 1 } });
  assert.deepEqual(await callBinding("durabilityCodec", "default", "store.durability.decode", encoded), { value: { ok: 1 } });
  await callBinding("mcpOAuthStore", "default", "store.mcp_oauth.put_token", { user_id: "u1", server_id: "github", token: { access_token: "tok-1" } });
  assert.deepEqual(await callBinding("mcpOAuthStore", "default", "store.mcp_oauth.get_token", { user_id: "u1", server_id: "github" }), { token: { access_token: "tok-1" } });
  assert.deepEqual(await callBinding("mcpOAuthStore", "default", "store.mcp_oauth.pop_flow", { state: "st1" }), { unsupported: true });

  assert.deepEqual(await callBinding("customStore", "records", "store.custom", { store: "records", method: "lookup", args: { id: 9 } }), { result: "found:9" });
  assert.deepEqual(await callBinding("credentialProvider", "default", "credential.resolve", { audience: "api" }), { credential: "secret:api" });
  assert.deepEqual(await callBinding("httpRoute", "/ping", "http.request", { method: "GET", url: "/ping", headers: {} }), { status: 201, body: "b2s=" });
  assert.deepEqual(await callBinding("interaction", "default", "approval.request", {}), { approved: true });
  assert.deepEqual(await callBinding("interaction", "default", "client_tool.request", { name: "pick" }), { output: "client:pick" });
  assert.deepEqual(await callBinding("onlineEvaluator", "default", "eval.score", {}), { passed: 1 });
  assert.deepEqual(await callBinding("resource", "db", "resource.get", {}), { ready: true });
  await callBinding("spanExporter", "default", "telemetry.export", { spans: [{ name: "s" }] });
  await callBinding("spanExporter", "default", "telemetry.shutdown", {});
  assert.ok(events.includes("spans:1") && events.includes("telemetry.shutdown") && events.includes("model.close"));
});

/** Verify omitted optional hooks fall back safely, typos fail fast, and duplicate slots throw. */
test("omitted optional hooks, validation errors, and duplicate slots", async () => {
  lifecycle.sessionStore({});
  assert.deepEqual(await callBinding("sessionStore", "default", "store.session.get", { session_id: "missing" }), {});
  assert.deepEqual(await callBinding("sessionStore", "default", "store.session.get_journal", { session_id: "s", key: "k" }), { found: false });

  lifecycle.modelLifecycle("custom", {});
  assert.deepEqual(await callBinding("modelLifecycle", "custom", "model.before", { x: 1 }), { x: 1 });

  assert.throws(() => lifecycle.sessionStore({}), /more than once/);
  assert.throws(() => lifecycle.modelLifecycle({ bogus: () => {} }), /unknown modelLifecycle hook/);
  assert.throws(() => lifecycle.durabilityCodec({ encode: () => "b2s=" }), /requires a "decode" function/);
  assert.throws(() => lifecycle.modelProvider("", () => ({})), /invalid provider registration/);
});

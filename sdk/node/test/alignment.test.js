// Unit tests for Node/TS hook(), extended tool options, extended Ctx helpers,
// Credential redaction, resumption reason preservation, and stdin EOF cancellation.

import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { createInterface } from "node:readline";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

import { Credential, REDACTED_CREDENTIAL_VALUE, hook, isUnit, s, task, tool } from "../index.js";
import { Ctx, handle } from "../protocol.js";

const SDK_INDEX_URL = new URL("../index.js", import.meta.url).href;

// Verify custom tools forward just the approved job parameters to their active call.
test("ctx.cron.create uses the invocation host", async () => {
  const options = { name: "daily", target: "digest", schedule: "0 9 * * *", max_runs: 1 };
  const host = {
    // Check routing and leave authorization to the real runtime.
    async call(id, op, args) {
      assert.deepEqual([id, op, args], ["call", "cron.create", options]);
      return { id: "job", status: "active" };
    },
  };
  const ctx = new Ctx({ id: "call" }, {}, "set_digest", host);
  assert.equal((await ctx.cron.create(options)).id, "job");
});

// Verify reusable task handles keep arguments private and dispatch only on an explicit run.
test("created tasks can run and attach to independent cron schedules", async () => {
  const calls = [];
  const host = {
    // Supply the same metadata and result envelopes as Unit protocol v1.
    async call(id, op, args) {
      calls.push([op, args]);
      return { "task.create": { task_id: "one", name: "send", durable: true },
        "task.run": { output: 42 }, "cron.create": { id: "scheduled" } }[op];
    },
  };
  const ctx = new Ctx({ id: "call" }, {}, "set_digest", host);
  const options = { name: "send", target: "digest", durable: true, arguments: { subject: "private" } };
  const target = await ctx.tasks.create(options);
  assert.deepEqual(calls, [["task.create", options]]);
  assert.equal(JSON.stringify(target).includes("private"), false);
  await ctx.cron.create({ name: "morning", target, schedule: "0 9 * * *" });
  assert.equal(await target.run(), 42);
  assert.deepEqual(calls.slice(1), [
    ["cron.create", { name: "morning", task_id: "one", schedule: "0 9 * * *" }],
    ["task.run", { task_id: "one" }],
  ]);
});

// Exercise task identity, callback routing and cleanup through real Unit messages.
test("cron targets accept task objects and worker-local closures", async () => {
  const requests = [];
  const ticks = [];
  const host = {
    // Collect the actual reverse operation payloads.
    async call(id, op, args) {
      assert.equal(op, "cron.create");
      requests.push(args);
      return { id };
    },
  };
  const report = task({ description: "Report.", run: () => null });
  const setup = tool({
    description: "Schedule.",
    // The inline closure must retain local state but receive a new invocation.
    async run(ctx) {
      const local = "captured";
      await ctx.cron.create({ name: "first", target: report, schedule: "* * * * *" });
      return ctx.cron.create({
        name: "second", schedule: "* * * * *",
        target: (tick, args) => ticks.push([local, tick.invocationId, args.value]),
      });
    },
  });
  const registry = new Map([["report", report], ["setup", setup]]);
  const req = { v: 1, op: "invoke", id: "a", unit: "setup", ctx: { session_id: "s", principal: "alice" } };
  const result = await handle(registry, JSON.stringify(req), host);
  assert.deepEqual(result.done, { id: "a" });
  assert.equal(requests[0].target, "report");
  assert.equal(requests[1].target, undefined);
  const callback_id = requests[1].callback_id;
  assert.match(callback_id, /^[a-f0-9]{32}$/);
  req.unit = "__harnest_cron_callback__";
  req.ctx.invocation_id = "cron_task_tick";
  req.input = { callback_id, arguments: { value: 5 } };
  // A replacement worker cannot execute an old handle.
  assert.equal((await handle(new Map(registry), JSON.stringify(req), host)).done, false);
  assert.equal((await handle(registry, JSON.stringify(req), host)).done, true);
  req.input.release = true;
  await handle(registry, JSON.stringify(req), host);
  assert.equal((await handle(registry, JSON.stringify(req), host)).done, false);
  assert.deepEqual(ticks, [["captured", "cron_task_tick", 5]]);
});

// Verifies hook() creates a valid unit and describe emits only durable/timeout_seconds.
test("hook() unit builder and describe options", async () => {
  const myHook = hook({
    description: "Inspect request lifecycle.",
    durable: true,
    timeoutSeconds: 15,
    input: { phase: s.string("Phase name") },
    run: async (_ctx, input) => ({ ok: true, phase: input.phase }),
  });
  assert.equal(isUnit(myHook), true);
  assert.equal(myHook.kind, "hook");

  const registry = new Map([["on_turn", myHook]]);
  const desc = await handle(registry, JSON.stringify({ v: 1, id: "h-1", op: "describe" }));
  assert.deepEqual(desc.describe.units[0].options, { durable: true, timeout_seconds: 15 });
  assert.equal(desc.describe.units[0].kind, "hook");

  // Confirm tool-only options on a hook fail describe validation.
  const badHook = hook({
    description: "Invalid hook.",
    clientTool: true,
    run: async () => ({}),
  });
  const badDesc = await handle(new Map([["bad", badHook]]), JSON.stringify({ v: 1, id: "h-2", op: "describe" }));
  assert.ok(badDesc.failed.message.includes("only available on tools"));
});

// Verifies all 5 extended tool options are emitted in describe and validated.
test("extended tool options describe and validation", async () => {
  const pick = tool({
    description: "Pick value on client.",
    clientTool: true,
    permission: "ui:pick",
    privateInput: true,
    approvalTimeoutSeconds: 120,
    clientToolTimeoutSeconds: 90,
    input: { prompt: s.string("Prompt") },
    run: async (_ctx, input) => ({ prompt: input.prompt }),
  });
  const desc = await handle(new Map([["pick", pick]]), JSON.stringify({ v: 1, id: "t-1", op: "describe" }));
  assert.deepEqual(desc.describe.units[0].options, {
    client_tool: true,
    permission: "ui:pick",
    private_input: true,
    approval_timeout_seconds: 120,
    client_tool_timeout_seconds: 90,
  });

  // Reject blank permissions and non-positive wait timeouts.
  const invalid = tool({
    description: "Bad tool.",
    permission: "   ",
    approvalTimeoutSeconds: 0,
    clientToolTimeoutSeconds: -1,
    run: async () => null,
  });
  const bad = await handle(new Map([["invalid", invalid]]), JSON.stringify({ v: 1, id: "t-2", op: "describe" }));
  assert.ok(bad.failed.message.includes("permission must be a non-empty string"));
  assert.ok(bad.failed.message.includes("approvalTimeoutSeconds must be a positive integer"));
  assert.ok(bad.failed.message.includes("clientToolTimeoutSeconds must be a positive integer"));

  // Confirm privateInput implies clientTool and omits any requirement for a server run() handler.
  const privOnly = tool({
    description: "Collect API token privately.",
    privateInput: true,
    privateInputResponse: "connected",
    input: { token: s.string("API token") },
  });
  const privDesc = await handle(new Map([["connect", privOnly]]), JSON.stringify({ v: 1, id: "t-3", op: "describe" }));
  assert.deepEqual(privDesc.describe.units[0].options, {
    client_tool: true,
    private_input: true,
    private_input_response: "connected",
  });
});

// Verifies Credential redaction, extended Ctx metadata, and all extended Ctx host helpers.
test("extended Ctx metadata, Credential redaction, and host helpers", async () => {
  const cred = new Credential("super-secret");
  assert.equal(cred.reveal(), "super-secret");
  assert.equal(String(cred), REDACTED_CREDENTIAL_VALUE);
  assert.equal(JSON.stringify({ cred }), `{"cred":"${REDACTED_CREDENTIAL_VALUE}"}`);

  const calls = [];
  const replies = {
    "credential.get": { name: "oauth", value: "tok-scoped" },
    "state.get": { "cart:item": "book" },
    "state.server_snapshot": { "cart:flag": true, "other:x": 1 },
    "journal.get": { found: true, value: "v" },
    "asset.put": { id: "a-1" },
    "asset.get": { id: "a-1", data_base64: Buffer.from("hi").toString("base64") },
    "asset.stat": { id: "a-1" },
    "asset.url": { url: "https://example.com/a-1" },
    "memory.search": { pref: "dark" },
    "skill.list": [{ id: "triage" }],
    "skill.load_resource": "body",
    "mcp.read_resource": { uri: "doc://1" },
    "mcp.get_prompt": { messages: [] },
    "resource.get": "pool",
    "client_tool.request": "blue",
  };
  const fakeHost = {
    call: async (_id, op, args) => {
      calls.push({ op, args });
      return replies[op] ?? { ok: true };
    },
  };

  const unitDef = tool({
    description: "Exercise all helpers.",
    run: async (ctx) => {
      const resolved = await ctx.credentials.resolve("oauth", { scopes: [" read ", "", "write"] });
      assert.equal(resolved.reveal(), "tok-scoped");
      assert.equal(String(resolved), REDACTED_CREDENTIAL_VALUE);
      await ctx.credentials.get("plain");

      const ns = ctx.state.namespace("cart");
      assert.equal(await ns.get("item"), "book");
      await ns.set("item", "pen");
      await ns.update({ qty: 2 });
      await ns.delete("item");
      await ns.serverSet("flag", true);
      await ns.serverGet("flag");
      assert.deepEqual(await ns.serverSnapshot(), { flag: true });
      await ns.serverDelete("flag");

      await ctx.journal.put("k", "v");
      assert.deepEqual(await ctx.journal.get("k"), { found: true, value: "v" });

      await ctx.assets.put("a.txt", "text/plain", "hi");
      await ctx.assets.get("a-1");
      await ctx.assets.stat("a-1");
      await ctx.assets.url("a-1", 60);
      await ctx.assets.delete("a-1");

      await ctx.ui.emit({ type: "toast" });
      await assert.rejects(() => ctx.ui.emit({ blob: "a".repeat(66000) }), /exceeds/);

      await ctx.skills.list();
      await ctx.skills.load("triage", "v1");
      assert.equal(await ctx.skills.loadResource("triage", "README.md"), "body");
      await ctx.skills.recordOutcome(true);
      await ctx.skills.propose("flow", "reusable");

      await ctx.memory.store("user", "pref", "dark");
      assert.deepEqual(await ctx.memory.search("user", "p", 5), { pref: "dark" });

      await ctx.mcp("docs").call("search", { q: "js" });
      await ctx.mcp("docs").readResource("doc://1");
      await ctx.mcp("docs").getPrompt("summarize");

      assert.equal(await ctx.resource("db"), "pool");
      assert.equal(await ctx.clientTool("pick", { prompt: "color" }), "blue");
      await assert.rejects(() => ctx.clientTool("   "), /non-empty/);

      ctx.metadata.tier = "mutated";
      return {
        sessionId: ctx.sessionId,
        framework: ctx.framework,
        agentName: ctx.agentName,
        parentAgentName: ctx.parentAgentName,
        depth: ctx.depth,
        isRoot: ctx.isRoot,
        idempotencyKey: ctx.idempotencyKey,
      };
    },
  });

  const req = {
    v: 1,
    id: "ctx-1",
    op: "invoke",
    unit: "all",
    input: {},
    ctx: {
      invocation_id: "run-1",
      call_id: "call-2",
      session_id: "sess-3",
      framework: "native",
      agent_name: "child",
      parent_agent_name: "root",
      depth: 1,
      metadata: { tier: "pro" },
    },
  };
  const resp = await handle(new Map([["all", unitDef]]), JSON.stringify(req), fakeHost);
  assert.deepEqual(resp.done, {
    sessionId: "sess-3",
    framework: "native",
    agentName: "child",
    parentAgentName: "root",
    depth: 1,
    isRoot: false,
    idempotencyKey: "run-1:call-2",
  });
  assert.deepEqual(calls[0], { op: "credential.get", args: { name: "oauth", scopes: ["read", "write"] } });
  assert.deepEqual(calls[1], { op: "credential.get", args: { name: "plain" } });
});

// Verifies decision.reason is preserved on Resumption delivered to onResume.
test("decision.reason preserved on Resumption", async () => {
  const resumable = tool({
    description: "Resumable tool.",
    run: async (ctx) => ctx.requestApproval("Proceed?", { k: 1 }),
    onResume: async (_ctx, decision) => decision,
  });
  const req = {
    v: 1,
    id: "res-1",
    op: "resume",
    unit: "resumable",
    state: { k: 1 },
    decision: { approved: false, reason: "policy denied" },
    ctx: { invocation_id: "i", call_id: "c" },
  };
  const resp = await handle(new Map([["resumable", resumable]]), JSON.stringify(req));
  assert.deepEqual(resp.done, { approved: false, reason: "policy denied", state: { k: 1 } });
});

// Verifies closing stdin cancels in-flight reverse host calls with kind "cancelled".
test("stdin EOF cancels in-flight reverse calls", async () => {
  const script = `
    import { run, tool } from ${JSON.stringify(SDK_INDEX_URL)};
    const waiter = tool({
      description: "Waits on reverse call.",
      run: async (ctx) => {
        try {
          await ctx.tools.call("slow", {});
          return { unexpected: true };
        } catch (err) {
          return { kind: err.kind, message: err.message };
        }
      },
    });
    run([["waiter", waiter]]);
  `;
  const child = spawn(process.execPath, ["--input-type=module", "-e", script], {
    env: { ...process.env, HARNEST_UNIT_MODE: "serve" },
    stdio: ["pipe", "pipe", "ignore"],
    cwd: fileURLToPath(new URL("..", import.meta.url)),
  });
  const rl = createInterface({ input: child.stdout });
  child.stdin.write(`${JSON.stringify({ v: 1, id: "eof-1", op: "invoke", unit: "waiter", input: {}, ctx: {} })}\n`);
  let finalResp = null;
  for await (const line of rl) {
    const msg = JSON.parse(line);
    if (msg.call) {
      // Close stdin without replying so the worker must cancel the in-flight call.
      child.stdin.end();
      continue;
    }
    finalResp = msg;
  }
  assert.ok(finalResp, "expected final response after EOF");
  assert.equal(finalResp.done.kind, "cancelled");
});

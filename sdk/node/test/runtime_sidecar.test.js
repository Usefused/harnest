// Unit tests for Node/TS SidecarClient binary resolution and embedded Runtime reverse unit.invoke dispatch.

import assert from "node:assert/strict";
import test from "node:test";

import { Runtime, agent, model, resetAppRegistry, resolveSidecarBinary, s, tool } from "../index.js";

test("resolveSidecarBinary honors explicit override ahead of env", () => {
  const prev = process.env.HARNEST_BINARY;
  process.env.HARNEST_BINARY = "/env/harnest";
  try {
    assert.equal(resolveSidecarBinary("/explicit/harnest"), "/explicit/harnest");
    assert.equal(resolveSidecarBinary(), "/env/harnest");
  } finally {
    if (prev === undefined) delete process.env.HARNEST_BINARY;
    else process.env.HARNEST_BINARY = prev;
  }
});

test("Runtime dispatches reverse unit.invoke to live in-memory JS closure", async () => {
  resetAppRegistry();
  let calls = 0;
  const incTool = tool({
    name: "inc_js",
    description: "Increment counter in memory.",
    input: { step: s.integer("Amount to add").optional() },
    async run(_ctx, input) {
      calls += input.step ?? 1;
      return { calls };
    },
  });
  const root = agent({
    name: "js_embedded",
    model: model({ name: "default", provider: "openai", model: "gpt-4o" }),
    tools: [incTool],
  });
  const rt = new Runtime(root, { binary: "/nonexistent/harnest" });
  const sent = [];
  rt.client.start = async () => {};
  rt.client.request = async (op, params) => {
    sent.push({ op, params });
    return { version: 1 };
  };
  await rt.start();
  assert.equal(sent[0].op, "loop.init");
  assert.equal(sent[0].params.app.entrypoint.id, "js_embedded");
  assert.equal(sent[0].params.units[0].name, "inc_js");

  const reply = await rt._handleReverseCall({
    op: "unit.invoke",
    unit: "inc_js",
    kind: "tool",
    input: { step: 3 },
    context: { run_id: "r1", call_id: "c1", session_id: "s1" },
  });
  assert.deepEqual(reply, { ok: true, output: { calls: 3 } });
  assert.equal(calls, 3);
});

test("Runtime forwards requestApproval Suspension, unit.resume, and Ctx host helpers", async () => {
  resetAppRegistry();
  const askTool = tool({
    name: "ask_js",
    description: "Suspend mid-call and read state on resume.",
    input: { amount: s.number("Amount") },
    async run(ctx, input) {
      await ctx.state.set("amt", input.amount);
      return ctx.requestApproval(`Approve ${input.amount}?`, { amount: input.amount });
    },
    async onResume(ctx, decision) {
      const stored = await ctx.state.get("amt");
      return { approved: decision.approved, amount: decision.state?.amount, stored };
    },
  });
  const root = agent({
    name: "js_resumable",
    model: model({ name: "default", provider: "openai", model: "gpt-4o" }),
    tools: [askTool],
  });
  const rt = new Runtime(root, { binary: "/nonexistent/harnest" });
  const hostCalls = [];
  rt.client.start = async () => {};
  rt.client.request = async (op, params) => {
    if (op === "loop.host_call") {
      hostCalls.push(params);
      if (params.op === "state.get") return { ok: true, value: { amt: 25 } };
      return { ok: true, value: { ok: true } };
    }
    return { version: 1 };
  };
  await rt.start();

  const first = await rt._handleReverseCall({
    op: "unit.invoke",
    unit: "ask_js",
    kind: "tool",
    input: { amount: 25 },
    context: { run_id: "r1", call_id: "c1", session_id: "s1" },
  });
  assert.deepEqual(first, { ok: true, suspended: { message: "Approve 25?", state: { amount: 25 } } });

  const second = await rt._handleReverseCall({
    op: "unit.resume",
    unit: "ask_js",
    kind: "tool",
    input: { approved: true, reason: "ok", state: { amount: 25 } },
    context: { run_id: "r1", call_id: "c1", session_id: "s1" },
  });
  assert.deepEqual(second, { ok: true, output: { approved: true, amount: 25, stored: 25 } });
  assert.deepEqual(hostCalls.map((c) => c.op), ["state.set", "state.get"]);
});

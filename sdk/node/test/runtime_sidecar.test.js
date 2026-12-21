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

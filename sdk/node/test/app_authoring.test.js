// Unit tests for zero-dependency TypeScript/JavaScript agent(), graph(), model(), and lifecycle lowering.

import assert from "node:assert/strict";
import test from "node:test";
import {
  END,
  START,
  agent,
  buildNodeAppWorker,
  graph,
  lifecycle,
  model,
  resetAppRegistry,
  s,
  tool,
} from "../index.js";

test("agent, subagent, model, and camelCase lifecycle lower cleanly", () => {
  resetAppRegistry();
  lifecycle.beforeModel({
    name: "guard_model",
    order: 3,
    run: async () => ({}),
  });
  const lookup = tool({
    name: "lookup_order",
    description: "Look up an order.",
    input: { id: s.string("Order ID") },
    async run(_ctx, input) {
      return { id: input.id };
    },
  });
  const sub = agent({ name: "refund_sub", instructions: "Handle refunds." });
  const m = model({ name: "fast", model: "gpt-4o-mini", temperature: 0.2 });
  const root = agent({
    name: "orders_root",
    instructions: "Help with orders.",
    model: m,
    tools: [lookup, "folder_tool"],
    subagents: [sub],
    maxSteps: 5,
  });

  const worker = buildNodeAppWorker([], root);
  assert.ok(worker.appDescription);
  const desc = worker.appDescription();
  assert.deepEqual(desc.entrypoint, { kind: "agent", id: "orders_root" });
  assert.equal(desc.models.fast.model, "gpt-4o-mini");
  assert.deepEqual(desc.agents.orders_root.tools, ["lookup_order", "folder_tool"]);
  assert.deepEqual(desc.agents.orders_root.subagents, ["refund_sub"]);
  assert.deepEqual(desc.runtime.hooks.before_model, [{ unit: "guard_model", order: 3 }]);
  assert.equal(worker.units.length, 2);
  resetAppRegistry();
});

test("graph and anonymous folder lifecycle hook bind cleanly", () => {
  resetAppRegistry();
  const folderHook = lifecycle.afterInvoke(async () => ({}));
  const wf = graph({ name: "pipeline", maxConcurrency: 2 })
    .addUnit("step_one", async function step_one(_ctx, input) {
      return input;
    })
    .addEdge(START, "step_one")
    .addEdge("step_one", END);

  const worker = buildNodeAppWorker([["audit_turn", folderHook]], wf);
  const desc = worker.appDescription();
  assert.deepEqual(desc.entrypoint, { kind: "graph", id: "pipeline" });
  assert.deepEqual(desc.graphs.pipeline.nodes.step_one, { kind: "unit", ref: "step_one" });
  assert.deepEqual(desc.runtime.hooks.after_invoke, [{ unit: "audit_turn", order: 0 }]);
  resetAppRegistry();
});

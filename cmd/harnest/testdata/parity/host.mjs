// Run the TypeScript fixture above through the embedded host.
import assert from "node:assert/strict";
const { Runtime } = await import(process.env.PARITY_NODE);
const runtime = new Runtime(root, { binary: process.env.HARNEST_CONTRACT_CLI });
const events = [];
try {
  const result = await runtime.run("hello", { sessionId: "s", userId: "ada", onEvent: e => events.push(e.type) });
  assert.equal(result.text, "answer!");
  assert.ok(events.includes("text.delta"));
  const plain = await runtime.run("hello", { sessionId: "second", userId: "ada" });
  assert.equal(plain.text, "answer!");
} finally {
  await runtime.close();
}

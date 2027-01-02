// Run the TypeScript fixture above through the embedded host.
import assert from "node:assert/strict";
const { Runtime, task } = await import(process.env.PARITY_NODE);
const embeddedTask = task({ name: "embeddedTask", description: "Return a known result", run: () => 42 });
const runtime = new Runtime(root, { units: { embeddedTask }, binary: process.env.HARNEST_CONTRACT_CLI });
const events = [];
try {
  const base = await runtime.serve();
  const headers = { "X-User": "ada", "Content-Type": "application/json" };
  const response = await fetch(base + "/fixture", { headers });
  assert.equal(response.status, 201);
  assert.equal(await response.text(), "ok");
  const result = await runtime.run("hello", { sessionId: "s", userId: "ada", onEvent: e => events.push(e.type) });
  assert.equal(result.text, "answer!");
  assert.ok(events.includes("text.delta"));
  assert.ok(events.includes("ui.event"), events.join(","));
  const plain = await runtime.run("hello", { sessionId: "second", userId: "ada" });
  assert.equal(plain.text, "answer!");
  const turn = await fetch(base + "/responses", {
    method: "POST", headers, body: JSON.stringify({sessionId: "s", input: "hello"}),
  });
  const output = await turn.text();
  assert.equal(turn.status, 200, output);
  assert.match(output, /answer!/);
  const report = await runtime.evaluate(JSON.parse(process.env.PARITY_SET), { userId: "ada", config: { trajectory: "strict" } });
  assert.equal(report.trajectory, "strict");
  assert.equal(report.summary.passedCases, 1, JSON.stringify(report));
  for (const format of ["text","json","ndjson"]) {
    const lines = [];
    await runtime.runTo("hello", line => lines.push(line), { userId:"ada", sessionId:"s", format });
    // Only NDJSON streams events before the terminal result.
    assert.equal(lines.length > 1, format === "ndjson");
    assert.equal(format === "text" ? lines[0].trim() : JSON.parse(lines.at(-1)).text, "answer!");
  }
} finally {
  await runtime.close();
}

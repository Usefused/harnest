// Runs the shared lifecycle step cases against the JavaScript library.

import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { readFileSync } from "node:fs";
import { createInterface } from "node:readline";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

const program = fileURLToPath(new URL("../conformance/steps.js", import.meta.url));
const fixture = JSON.parse(
  readFileSync(new URL("../../protocol/conformance/step_cases.json", import.meta.url), "utf8"),
);

// The matching rules in sdk/protocol/conformance/README.md.
function matches(got, want) {
  if (Array.isArray(want)) {
    return Array.isArray(got) && got.length === want.length && want.every((item, i) => matches(got[i], item));
  }
  if (want && typeof want === "object") {
    if ("$contains" in want) return typeof got === "string" && got.includes(want.$contains);
    return Boolean(got) && typeof got === "object" && Object.entries(want).every(([key, value]) => key in got && matches(got[key], value));
  }
  return got === want;
}

/** Send one request to a fresh process and play the host for it. */
async function exchange(request, host = []) {
  const child = spawn(process.execPath, [program], {
    env: { ...process.env, HARNEST_UNIT_MODE: "serve" },
    stdio: ["pipe", "pipe", "inherit"],
  });
  const steps = [...host];
  child.stdin.write(`${JSON.stringify(request)}\n`);
  for await (const line of createInterface({ input: child.stdout })) {
    const message = JSON.parse(line);
    if (!message.call) {
      child.stdin.end();
      assert.equal(steps.length, 0, "the unit skipped a host call");
      return message;
    }
    const step = steps.shift();
    assert.ok(step && matches(message.call, step.call), `unexpected call ${line}`);
    child.stdin.write(`${JSON.stringify({ v: 1, id: message.id, reply: { seq: message.call.seq, ...step.reply } })}\n`);
  }
  throw new Error("no response");
}

test("features compile to the shared IR", async () => {
  const { describe } = await exchange({ v: 1, id: "app", op: "describe.app" });
  assert.deepEqual(describe.app.runtime.features, fixture.features);
  assert.deepEqual(describe.app.runtime.modelRoles, fixture.modelRoles);
});

for (const item of fixture.cases) {
  test(item.name, async () => {
    const response = await exchange(item.request, item.host);
    assert.ok(matches(response, item.expect), JSON.stringify(response));
  });
}

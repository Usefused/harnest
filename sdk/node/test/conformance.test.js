// Runs the shared protocol fixtures against the JavaScript conformance program.

import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { readFileSync } from "node:fs";
import { createInterface } from "node:readline";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

const program = fileURLToPath(new URL("../conformance/main.js", import.meta.url));
const { cases } = JSON.parse(
  readFileSync(new URL("../../protocol/conformance/cases.json", import.meta.url), "utf8"),
);

// The matching rules in sdk/protocol/conformance/README.md.
function matches(got, want) {
  if (Array.isArray(want)) {
    return Array.isArray(got) && got.length === want.length && want.every((item, index) => matches(got[index], item));
  }
  if (want && typeof want === "object") {
    if ("$contains" in want) return typeof got === "string" && got.includes(want.$contains);
    if ("$present" in want) return got !== null && got !== undefined;
    return Boolean(got) && typeof got === "object" && Object.entries(want).every(([key, value]) => key in got && matches(got[key], value));
  }
  return got === want;
}

// exchange sends the cases to one process, answers calls back into Harnest from
// each case's host steps, and returns the final responses by id.
async function exchange(mode, items) {
  const child = spawn(process.execPath, [program], {
    env: { ...process.env, HARNEST_UNIT_MODE: mode },
    stdio: ["pipe", "pipe", "ignore"],
  });
  const byId = new Map(items.map((item) => [item.request.id, { item, step: 0 }]));
  const responses = new Map();
  for (const item of items) child.stdin.write(`${JSON.stringify(item.request)}\n`);
  for await (const line of createInterface({ input: child.stdout })) {
    const message = JSON.parse(line);
    const entry = byId.get(message.id);
    if (message.call) {
      const step = entry?.item.host?.[entry.step++];
      assert.ok(step && matches(message.call, step.call), `unexpected call ${line}`);
      child.stdin.write(`${JSON.stringify({ v: 1, id: message.id, reply: { seq: message.call.seq, ...step.reply } })}\n`);
      continue;
    }
    responses.set(message.id, message);
    if (responses.size === items.length) child.stdin.end();
  }
  return responses;
}

for (const item of cases) {
  test(`exec: ${item.name}`, async () => {
    const responses = await exchange("exec", [item]);
    const response = responses.get(item.request.id);
    assert.ok(matches(response, item.expect), JSON.stringify(response));
  });
}

test("serve: every case over one process", async () => {
  const responses = await exchange("serve", cases);
  for (const item of cases) {
    assert.ok(matches(responses.get(item.request.id), item.expect), item.name);
  }
});

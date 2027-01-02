// Runs sdk/protocol/conformance/app_cases.json and edge cases against the JavaScript unit SDK.

import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { readFileSync } from "node:fs";
import { createInterface } from "node:readline";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

import { tool } from "../index.js";
import { handle } from "../protocol.js";

const program = fileURLToPath(new URL("../conformance/main.js", import.meta.url));
const { suites } = JSON.parse(
  readFileSync(new URL("../../protocol/conformance/app_cases.json", import.meta.url), "utf8"),
);

// Matches responses using the rules in sdk/protocol/conformance/README.md.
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

// Sends requests to one spawned conformance process with suite env overrides.
async function exchange(mode, extraEnv, items) {
  const child = spawn(process.execPath, [program], {
    env: { ...process.env, ...extraEnv, HARNEST_UNIT_MODE: mode },
    stdio: ["pipe", "pipe", "ignore"],
  });
  const responses = new Map();
  for (const item of items) child.stdin.write(`${JSON.stringify(item.request)}\n`);
  for await (const line of createInterface({ input: child.stdout })) {
    const message = JSON.parse(line);
    responses.set(message.id, message);
    if (responses.size === items.length) child.stdin.end();
  }
  return responses;
}

for (const suite of suites) {
  for (const item of suite.cases) {
    test(`app exec (${suite.name}): ${item.name}`, async () => {
      const responses = await exchange("exec", suite.env, [item]);
      const response = responses.get(item.request.id);
      assert.ok(matches(response, item.expect), JSON.stringify(response));
    });
  }
  test(`app serve (${suite.name})`, async () => {
    const responses = await exchange("serve", suite.env, suite.cases);
    for (const item of suite.cases) {
      const response = responses.get(item.request.id);
      assert.ok(matches(response, item.expect), `${item.name}: ${JSON.stringify(response)}`);
    }
  });
}

test("plain describe omits app key even with appDescription provider", async () => {
  const registry = new Map([["echo", tool({ description: "Echo.", run: async () => ({}) })]]);
  const response = await handle(
    registry,
    JSON.stringify({ v: 1, id: "d-1", op: "describe" }),
    undefined,
    { appDescription: () => ({ apiVersion: "harnest.dev/ir/v1" }) },
  );
  assert.equal("app" in response.describe, false);
});

test("failing appDescription reports kind app_description_failed", async () => {
  const registry = new Map();
  const response = await handle(
    registry,
    JSON.stringify({ v: 1, id: "f-1", op: "describe.app" }),
    undefined,
    { appDescription: () => { throw new Error("boom"); } },
  );
  assert.equal(response.failed.kind, "app_description_failed");
  assert.equal(response.failed.retryable, false);
});

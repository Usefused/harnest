// Tests for asking the decision model from hooks and tools.

import assert from "node:assert/strict";
import test from "node:test";
import { choice, decide, predicate, score } from "../index.js";
import { DECIDE } from "../protocol.js";

test("decide sends every question in one call and returns the answers by name", async () => {
  const calls = [];
  const ctx = { [DECIDE]: async (args) => (calls.push(args), { answers: { keep: { kind: "predicate", predicate: true } } }) };
  const questions = [predicate(" keep ", "Keep it?"), choice("type", "What?", "a", "b"), score("weight", "How much?")];
  assert.deepEqual(await decide(ctx, { fact: "x" }, ...questions), { keep: { kind: "predicate", predicate: true } });
  assert.deepEqual(calls, [
    {
      input: { fact: "x" },
      questions: [
        { kind: "predicate", name: "keep", prompt: "Keep it?" },
        { kind: "choice", name: "type", prompt: "What?", choices: ["a", "b"] },
        { kind: "score", name: "weight", prompt: "How much?", min_score: 0, max_score: 1 },
      ],
    },
  ]);
  await assert.rejects(decide({}, "x"), /needs the ctx/);
});

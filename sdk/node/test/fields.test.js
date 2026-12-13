// Runtime checks for the s.* input builders and how units accept input.
import assert from "node:assert/strict";
import { test } from "node:test";

import { s, task, tool } from "../index.js";
import { handle } from "../protocol.js";
import { validate } from "../schema.js";

const run = () => ({});

test("fields are required unless optional", () => {
  const unit = tool({
    description: "d",
    input: {
      ticket_id: s.string("Ticket"),
      amount: s.integer().min(1).max(10),
      note: s.string("Note").optional(),
    },
    run,
  });
  assert.deepEqual(unit.problems, []);
  assert.deepEqual(unit.input, {
    type: "object",
    properties: {
      ticket_id: { type: "string", description: "Ticket" },
      amount: { type: "integer", minimum: 1, maximum: 10 },
      note: { type: "string", description: "Note" },
    },
    required: ["ticket_id", "amount"],
  });
});

test("nested objects, arrays, enums and bounds produce JSON Schema", () => {
  const field = s.object(
    {
      tags: s.array(s.string().min(2)).max(3).optional(),
      level: s.enum(["low", "high"], "How urgent"),
      code: s.enum([1, 2]),
    },
    "Details",
  );
  assert.deepEqual(field.schema, {
    type: "object",
    description: "Details",
    properties: {
      tags: { type: "array", items: { type: "string", minLength: 2 }, maxItems: 3 },
      level: { type: "string", enum: ["low", "high"], description: "How urgent" },
      code: { type: "integer", enum: [1, 2] },
    },
    required: ["level", "code"],
  });
  assert.equal(tool({ description: "d", input: field, run }).input, field.schema);
});

test("builders are immutable", () => {
  const base = s.string();
  const changed = base.optional().describe("x");
  assert.equal(base.isOptional, false);
  assert.equal(base.schema.description, undefined);
  assert.equal(changed.isOptional, true);
  assert.equal(changed.schema.description, "x");
});

test("an all-optional shape omits required", () => {
  const unit = task({ description: "d", input: { note: s.string().optional() }, run });
  assert.deepEqual(unit.input, { type: "object", properties: { note: { type: "string" } } });
});

test("a field named type is still a field", () => {
  const unit = tool({ description: "d", input: { type: s.string() }, run });
  assert.deepEqual(unit.problems, []);
  assert.deepEqual(unit.input.required, ["type"]);
});

test("raw JSON Schema still works", () => {
  const schema = { type: "object", properties: { id: { type: "string" } }, required: ["id"] };
  assert.equal(tool({ description: "d", input: schema, run }).input, schema);
});

test("mistakes become unit problems", () => {
  const mixed = tool({ description: "d", input: { id: s.string(), extra: { type: "string" } }, run });
  assert.match(mixed.problems[0], /input.extra must be an s.\* field/);
  const scalar = tool({ description: "d", input: s.string(), run });
  assert.match(scalar.problems[0], /s.object/);
  const notObject = tool({ description: "d", input: { type: "string" }, run });
  assert.match(notObject.problems[0], /type "object"/);
});

test("lengths and item counts are validated", () => {
  const schema = s.object({ name: s.string().min(2), tags: s.array(s.string()).max(1) }).schema;
  assert.deepEqual(validate(schema, { name: "a", tags: ["x", "y"] }), [
    "input.name must have at least 2 characters",
    "input.tags must have at most 1 items",
  ]);
});

test("invoke rejects input missing a required field", async () => {
  const unit = tool({ description: "d", input: { id: s.string(), note: s.string().optional() }, run: (ctx, i) => i });
  const registry = new Map([["lookup", unit]]);
  const request = (input) => JSON.stringify({ v: 1, id: "r", op: "invoke", unit: "lookup", input, ctx: {} });
  const ok = await handle(registry, request({ id: "T-1" }));
  assert.deepEqual(ok.done, { id: "T-1" });
  const bad = await handle(registry, request({ note: "x" }));
  assert.match(bad.failed.message, /input.id is required/);
});

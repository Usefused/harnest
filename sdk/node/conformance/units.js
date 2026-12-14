// The protocol conformance units, declared with the JavaScript library.

import { cron, HostError, retryable, task, tool } from "../index.js";

export const units = [
  ["calls_host", tool({
    description: "Call another tool through Harnest.",
    input: {
      type: "object",
      properties: { tool: { type: "string" }, text: { type: "string" } },
      required: ["tool", "text"],
    },
    async run(ctx, input) {
      try {
        return { result: await ctx.tools.call(input.tool, { text: input.text }) };
      } catch (error) {
        if (error instanceof HostError) return { error: error.message, kind: error.kind };
        throw error;
      }
    },
  })],
  ["echo", tool({
    description: "Echo the text back.",
    input: { type: "object", properties: { text: { type: "string" } }, required: ["text"] },
    run: (_ctx, input) => ({ echo: input.text }),
  })],
  ["needs_approval", tool({
    description: "Approve large amounts.",
    input: { type: "object", properties: { amount: { type: "integer" } }, required: ["amount"] },
    run(ctx, input) {
      if (input.amount > 100) return ctx.requestApproval(`Approve ${input.amount}?`, { amount: input.amount });
      return { status: "ok", amount: input.amount };
    },
    onResume(_ctx, decision) {
      if (!decision.approved) return { status: "declined" };
      return { status: "approved", amount: decision.state.amount };
    },
  })],
  ["fails", tool({
    description: "Fail on purpose.",
    input: { type: "object", properties: { retryable: { type: "boolean" } }, required: ["retryable"] },
    run(_ctx, input) {
      const error = new Error("requested failure");
      throw input.retryable ? retryable(error) : error;
    },
  })],
  ["panics", tool({
    description: "Crash on purpose.",
    run() {
      return undefinedFunction();
    },
  })],
  ["queue_receipt", task({
    description: "Queue a receipt.",
    queue: "billing",
    maxRetries: 2,
    input: { type: "object", properties: { order_id: { type: "string" } }, required: ["order_id"] },
    run(ctx, input) {
      ctx.deferTask("send_receipt", { order_id: input.order_id });
      return { queued: true };
    },
  })],
  ["nightly", cron({
    description: "Run nightly.",
    schedule: "0 2 * * *",
    run: () => ({ ran: true }),
  })],
];

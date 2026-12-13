// notify_customer: a TypeScript task that queues a Python task.
import { s, task } from "@harnest/unit";

export default task({
  description: "Email the customer that their credit was applied.",
  queue: "notifications",
  maxRetries: 5,
  input: {
    ticket_id: s.string(),
    reference: s.string("Credit reference to quote"),
  },
  run(ctx, input) {
    ctx.log("info", `emailing customer for ${input.ticket_id}`);
    ctx.deferTask("log_contact", { ticket_id: input.ticket_id, channel: "email" });
    return { sent: input.reference };
  },
});

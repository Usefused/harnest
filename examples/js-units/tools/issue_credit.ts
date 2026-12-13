// issue_credit: a TypeScript tool that pauses for a human above £50.
import { s, tool, type Ctx, type Infer } from "@harnest/unit";
import { creditReference, formatPence } from "../lib/tickets";

const fields = {
  ticket_id: s.string("Ticket the credit is for"),
  amount_pence: s.integer("Credit in pence").min(1),
};

export default tool({
  durable: true,
  description: "Give a customer account credit. Credits over £50 need a human's approval.",
  input: fields,
  run(ctx, input) {
    if (input.amount_pence > 5_000) {
      const message = `Credit ${formatPence(input.amount_pence)} on ticket ${input.ticket_id}?`;
      return ctx.requestApproval(message, input);
    }
    return credit(ctx, input);
  },
  // decision.state is the input saved by requestApproval above.
  onResume(ctx, decision) {
    if (!decision.approved) return { status: "declined" };
    return credit(ctx, decision.state);
  },
});

function credit(ctx: Ctx, request: Infer<typeof fields>) {
  const reference = creditReference(request.ticket_id, ctx.callId);
  ctx.log("info", `credited ${request.ticket_id}`);
  // Queued only after this call succeeds.
  ctx.deferTask("notify_customer", { ticket_id: request.ticket_id, reference });
  return {
    status: "credited",
    reference,
    amount: formatPence(request.amount_pence),
    // spec.secrets reach units as environment variables, as they do Python.
    authorised: Boolean(process.env.HELPDESK_API_TOKEN),
  };
}

// close_ticket: an async TypeScript tool that Harnest guards with a declared approval.
import { s, tool } from "@harnest/unit";

export default tool({
  description: "Close a resolved support ticket. Harnest asks a human before every call.",
  approval: "Close ticket {ticket_id}?",
  input: {
    ticket_id: s.string("Ticket to close"),
    note: s.string("Resolution note for the customer").optional(),
  },
  async run(ctx, input) {
    // Real tools await network calls here; ctx.signal enforces Harnest's deadline.
    await new Promise((resolve) => setTimeout(resolve, 20));
    return { ticket_id: input.ticket_id, status: "closed", note: input.note ?? "" };
  },
});

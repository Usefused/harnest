// resolve_ticket: a TypeScript tool that calls other tools and a store through Harnest.
import { s, tool } from "@harnest/unit";
import { Resolution, type Ticket } from "@harnest/unit/models";

export default tool({
  description: "Resolve a ticket: look it up, close it (a human approves), and record the resolution.",
  input: {
    ticket_id: s.string("Ticket to resolve"),
    // Generated from models/ticket.py, so Python and TypeScript share one shape.
    resolution: Resolution,
  },
  async run(ctx, input) {
    // A Python tool, called through Harnest.
    const ticket = await ctx.tools.call<Ticket>("lookup_ticket", { ticket_id: input.ticket_id });
    // close_ticket needs approval: this call waits here until a human decides,
    // and that wait does not count against this tool's timeout.
    const closed = await ctx.tools.call("close_ticket", {
      ticket_id: input.ticket_id,
      note: input.resolution.summary,
    });
    // A method on the custom store from lifecycle/notes.py.
    const notes = await ctx.storage("ticket_notes").add({
      ticket_id: input.ticket_id,
      note: input.resolution.summary,
    });
    return { customer: ticket.customer, closed, notes, refund_pence: input.resolution.refund_pence ?? 0 };
  },
});

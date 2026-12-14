// Shared TypeScript code for this agent's units.

export function formatPence(pence: number): string {
  return `£${(pence / 100).toFixed(2)}`;
}

export function creditReference(ticketId: string, callId: string): string {
  return `CR-${ticketId}-${callId.slice(0, 8)}`;
}

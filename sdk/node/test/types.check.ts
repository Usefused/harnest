// Compile-time checks for index.d.ts. Run: npx -p typescript@5 tsc -p test
// Lines marked @ts-expect-error must fail to type-check; the rest must pass.
import { Runtime, BoundJudge, DailyBudget, ChoicePolicy, ThresholdPolicy, agent, configureApp, cron, HostError, lifecycle, s, task, tool, type Infer, type Resumption, type SandboxResult } from "../index.js";

type Equal<A, B> = (<T>() => T extends A ? 1 : 2) extends <T>() => T extends B ? 1 : 2 ? true : false;
const assert = <T extends true>(_: T) => {};

// Registered definitions and inline functions are both valid scheduled targets.
const scheduledTask = task({ description: "Scheduled.", run: () => null });
tool({
  description: "Create a job.",
  async run(ctx) {
    const session = await ctx.lease.patchState({ count: 1 });
    const child = await ctx.startSubagent("helper", 15);
    await child.run(session.id);
    await child.close();
    const created = await ctx.tasks.create({name: "report", target: scheduledTask, durable: true});
    await ctx.cron.create({ name: "bound", schedule: "0 9 * * *", target: created });
    await created.run();
    await scheduledTask.run(ctx, {});
    await ctx.cron.create({ name: "a", schedule: "0 9 * * *", target: scheduledTask });
    await ctx.cron.create({ name: "b", schedule: "0 9 * * *", target: () => {} });
    return null;
  },
});

const shape = {
  ticket_id: s.string("Ticket"),
  amount_pence: s.integer("Pence").min(1),
  note: s.string().optional(),
  tags: s.array(s.string()).optional(),
  priority: s.enum(["low", "high"]),
  address: s.object({ city: s.string(), postcode: s.string().optional() }),
};
assert<
  Equal<
    Infer<typeof shape>,
    {
      ticket_id: string;
      amount_pence: number;
      note?: string;
      tags?: string[];
      priority: "low" | "high";
      address: { city: string; postcode?: string };
    }
  >
>(true);

tool({
  description: "Shape input infers the run() input and the resume state.",
  input: shape,
  run(ctx, input) {
    const id: string = input.ticket_id;
    const note: string | undefined = input.note;
    // @ts-expect-error unknown field
    input.missing;
    if (input.amount_pence > 5_000) return ctx.requestApproval(`Credit ${id}?`, input);
    return { id, note };
  },
  onResume(ctx, decision) {
    const pence: number = decision.state.amount_pence;
    return { approved: decision.approved, pence };
  },
});

tool({
  description: "An annotated decision picks another state type.",
  input: { order_id: s.string() },
  run: (ctx, input) => ctx.requestApproval("Refund?", { order: input.order_id, at: 1 }),
  onResume(ctx, decision: Resumption<{ order: string; at: number }>) {
    return decision.state.at;
  },
});

tool({
  description: "s.object() works as the whole input too.",
  input: s.object({ city: s.string() }),
  run: (ctx, input) => input.city.toUpperCase(),
});

tool<{ order_id: string }>({
  description: "Raw JSON Schema still works with an explicit type.",
  input: { type: "object", properties: { order_id: { type: "string" } }, required: ["order_id"] },
  run: (ctx, input) => input.order_id,
});

task({
  description: "Tasks infer too.",
  queue: "notifications",
  input: { ticket_id: s.string(), attempts: s.integer().optional() },
  run(ctx, input) {
    const attempts: number = input.attempts ?? 0;
    return { ticket: input.ticket_id, attempts };
  },
});

cron({ description: "No input.", schedule: "0 8 * * 1-5", run: () => ({ ok: true }) });

tool({
  description: "Wrong field use is a compile error.",
  input: { count: s.integer() },
  // @ts-expect-error count is a number, not a string
  run: (ctx, input) => input.count.toUpperCase(),
});

tool({
  description: "Calls back into Harnest are typed.",
  input: { ticket_id: s.string() },
  async run(ctx, input) {
    const ticket = await ctx.tools.call<{ customer: string }>("lookup_ticket", { ticket_id: input.ticket_id });
    const run: SandboxResult = await ctx.sandboxes.python.run("print(1)");
    const notes = await ctx.storage("ticket_notes").add<string[]>({ ticket_id: input.ticket_id });
    try {
      await ctx.tools.call("missing");
    } catch (error) {
      if (error instanceof HostError) return error.kind;
    }
    // @ts-expect-error results are typed by the caller
    ticket.missing;
    return { customer: ticket.customer, status: run.status, notes: notes.length };
  },
});

import { choice, decide, everyTurns, extractMemory, model, predicate } from "../index.js";

lifecycle.smallModel(model({ name: "small", modelEnv: "SMALL_MODEL", headersEnv: { "X-Team": "TEAM" }, caFile: "ca.pem" }));
lifecycle.memory({
  when: everyTurns(10),
  async save(ctx, snapshot) {
    const owner: string = snapshot.user_id;
    await ctx.storage("crm").put({ id: snapshot.id, owner, fields: snapshot.fields });
  },
  // @ts-expect-error extract must return the fields that were found
  extract: async () => "nothing",
});
lifecycle.memory({
  capture: { decisions: "Choices" },
  async extract(ctx, input) {
    const found = await extractMemory(ctx, input);
    const answers = await decide(ctx, found.fields, predicate("keep", "Keep it?"), choice("type", "What is it?", "a", "b"));
    const keep: boolean | undefined = answers.keep?.predicate;
    const type: string | undefined = answers.type?.choice;
    return keep && type === "a" ? found : { fields: {} };
  },
});

// Schema-generated settings and typed streaming providers are part of the unified lifecycle namespace.
agent({
  name: "review", history: "turn", maxTokens: 500, maxToolConcurrency: 2,
  model: model({ provider: "fixture", topP: 0.7, retry: { maxAttempts: 2 } }),
  tokenPolicy: { enforce: false, onExceed: "warn" }, outputPolicy: { toolActivity: false },
});
lifecycle.modelProvider("fixture", async (ctx, request) => {
  await ctx.modelDelta(request.model_id ?? "echo");
  return { text: "answer" };
});
lifecycle.modelLifecycle({
  before: (_, req) => ({ ...req, prepared: true }),
  after: (_, res) => ({ ...res, text: `${res.text ?? ""}!` }),
});
lifecycle.sessionStore({
  get: (_, { session_id }) => ({ id: session_id }),
  put: () => {},
});
lifecycle.credentials(async (_, req) => req.audience ?? "token");
lifecycle.customStore("records", {
  read: (_, args) => args,
});
lifecycle.durabilityCodec({
  encode: (_, { value }) => JSON.stringify(value),
  decode: (_, { data }) => JSON.parse(data),
});
lifecycle.mcpOAuthStore({
  getToken: async (_, { user_id, server_id }) => ({ access_token: `${user_id}:${server_id}` }),
  putToken: async () => {},
  deleteToken: async () => {},
  listUserServers: async () => ["github"],
});
lifecycle.outputPolicy({ thinking: false });
// @ts-expect-error unknown lifecycle methods must fail type-checking
lifecycle.unsupported("fixture", () => null);
// @ts-expect-error onExceed must be one of the IR modes
agent({ name: "review", tokenPolicy: { onExceed: "ignore" } });

configureApp({
  runtime: { outputPolicy: { thinking: false }, protectedStateKeys: ["owner"], feedbackConfig: { enabled: false, ttlSeconds: 25 } },
  crons: { reminder: { dynamic: true, agentManaged: true, agentTurn: true, maxRetries: 0 } },
});
cron({ description: "Dynamic", dynamic: true, agentManaged: true, maxRetries: 0, run: () => null });
// @ts-expect-error agent-managed dynamic jobs cannot provide a fixed schedule
cron({ description: "Invalid", schedule: "0 0 * * *", dynamic: true, run: () => null });

// Public hosting APIs must type-check without a cast or a framework dependency.
const live = new Runtime(agent({ name: "review" }), { units: { scheduledTask } });
const writing: Promise<void> = live.runTo("hello", line => line.trim(), { format: "ndjson" });
const passed: Promise<number> = live.evaluate({}, { config: { trajectory: "strict" } }).then(report => report.summary.passedCases);
// @ts-expect-error trajectories must use a supported comparison mode
live.evaluate({}, { config: { trajectory: "loose" } });
const mounted: Promise<string> = live.serve({ host: "localhost", port: 0 });
const bundle: Runtime = Runtime.fromBundle("./out", { workspace: ".", editable: false });
const canShip = new ThresholdPolicy(0.7).allows(0.9);
const mode = new ChoicePolicy(["strict", "business"]).resolve("strict");
const judge = new BoundJudge(async question => question.prompt, { prompt: "Safe?" }, new DailyBudget(2));
const judged: Promise<string | undefined> = judge.evaluate("review");
lifecycle.resource("state", { start: () => {}, get: () => ({ ready: true }) });
lifecycle.onlineEvaluator(async (_, lease) => ({ ok: Boolean(lease) }));
// @ts-expect-error remote listeners require an explicit boolean opt-in
live.serve({ allowRemote: "yes" });
// @ts-expect-error credentials must return a string or Credential
lifecycle.credentials(() => 42);

// Client-hosted and private-input tools do not require a server run() handler, while server tools still do.
tool({ description: "Open a URL.", clientTool: true, input: { url: s.string() } });
tool({ description: "Collect API token.", privateInput: true, privateInputResponse: "connected", input: { token: s.string() } });
// @ts-expect-error regular server tools still require run()
tool({ description: "Missing run.", input: { q: s.string() } });

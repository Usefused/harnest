// Zero-dependency TypeScript/JavaScript Agent, Graph, Model, and lifecycle IR authoring built on @harnest/unit.

import { hook, isUnit, tool } from "./index.js";

export const START = "START";
export const END = "END";

const APP_ENTITY = Symbol.for("harnest.app.entity");

export const LIFECYCLE_PHASES = new Set([
  "authenticate",
  "before_invoke",
  "after_invoke",
  "on_event",
  "on_error",
  "before_model",
  "after_model",
  "on_model_error",
  "before_tool",
  "after_tool",
  "on_tool_error",
  "http_scope",
  "before_create_session",
  "before_list_sessions",
  "session_created",
  "before_http",
  "after_http",
  "on_http_error",
  "http_agent_principal",
  "before_mcp",
  "after_mcp",
  "on_mcp_error",
  "feedback_configure",
  "feedback_before",
  "feedback_after",
  "feedback_on_error",
  "online_eval",
]);

const state = createEmptyState();

/** Allocate an empty in-memory app authoring state container. */
function createEmptyState() {
  return {
    models: new Map(),
    agents: new Map(),
    subagentIds: new Set(),
    graphs: new Map(),
    inlineUnits: new Map(),
    pendingHookBindings: [],
    runtimeHooks: new Map(),
    modelRoles: new Map(),
    features: new Map(),
  };
}

/** Reset the in-process app authoring registry for isolated tests. */
export function resetAppRegistry() {
  const fresh = createEmptyState();
  Object.assign(state, fresh);
}

/** Report whethervalue is an Agent or Graph app root created by agent() or graph(). */
export function isAppRoot(value) {
  return Boolean(value && (value[APP_ENTITY] === "agent" || value[APP_ENTITY] === "graph"));
}

/** Convert camelCase phase helpers (e.g. beforeModel) to canonical snake_case (before_model). */
function toSnakePhase(raw) {
  return String(raw)
    .replace(/([a-z0-9])([A-Z])/g, "$1_$2")
    .toLowerCase();
}

/** Register an inline unit or string reference and return its resolved unit name. */
function registerCallableUnit(item, expectedKind = "tool", fallbackName = "") {
  if (typeof item === "string") {
    const clean = item.trim();
    if (!clean) throw new Error(`${expectedKind} reference string must be non-empty`);
    return clean;
  }
  // Support [name, unit] tuples for anonymous tool() or hook() definitions.
  if (Array.isArray(item) && item.length === 2 && typeof item[0] === "string") {
    return registerCallableUnit(item[1], expectedKind, item[0]);
  }
  if (isUnit(item)) {
    const unitName = (item.name || fallbackName || "").trim();
    if (!unitName) {
      throw new Error(`inline ${expectedKind}() inside agent/graph requires a 'name' property`);
    }
    state.inlineUnits.set(unitName, item);
    return unitName;
  }
  if (typeof item === "function") {
    const unitName = (fallbackName || item.name || "").trim();
    if (!unitName) throw new Error(`inline ${expectedKind} function must have a non-empty name`);
    const builder = expectedKind === "hook" ? hook : tool;
    const built = builder({ name: unitName, description: `Execute ${unitName}.`, run: item });
    state.inlineUnits.set(unitName, built);
    return unitName;
  }
  throw new TypeError(`expected ${expectedKind} name, UnitDefinition, or function`);
}

/** Normalize an Array or { name: unit } object of tools into registered tool names. */
function normalizeToolCollection(tools) {
  if (!tools) return [];
  // Allow object maps `{ lookup: tool({ ... }) }` so callers avoid repeating the tool name.
  if (!Array.isArray(tools) && typeof tools === "object" && !isUnit(tools)) {
    return Object.entries(tools).map(([name, item]) => registerCallableUnit(item, "tool", name));
  }
  return Array.from(tools, (item) => registerCallableUnit(item, "tool"));
}

/** Declare an IR model connector referencing environment variables rather than literal secrets. */
export function model(options = {}) {
  const name = String(options.name ?? "default").trim();
  if (!name) throw new Error("model() requires a non-empty name");
  const spec = Object.freeze({
    [APP_ENTITY]: "model",
    name,
    toIR(background = false) {
      const out = {
        provider: options.provider ?? "openai_compatible",
        model: options.model || "gpt-4o",
        apiStyle: options.apiStyle ?? "chat_completions",
        baseUrlEnv: options.baseUrlEnv ?? "OPENAI_BASE_URL",
        apiKeyEnv: options.apiKeyEnv ?? "OPENAI_API_KEY",
        modelEnv: options.modelEnv ?? "OPENAI_MODEL",
      };
      // A background model without a name stays idle instead of using the fallback above.
      if (background && !options.model) out.model = `$${out.modelEnv}`;
      if (options.temperature !== undefined) out.temperature = options.temperature;
      if (options.maxOutputTokens !== undefined) out.maxOutputTokens = options.maxOutputTokens;
      return out;
    },
  });
  state.models.set(name, spec);
  return spec;
}

/** Normalize per-agent lifecycle hook mappings into ordered IR HookRefSpec arrays. */
function normalizeAgentHooks(hooks) {
  if (!hooks || typeof hooks !== "object") return undefined;
  const out = {};
  for (const [rawPhase, items] of Object.entries(hooks)) {
    const phase = toSnakePhase(rawPhase);
    if (!LIFECYCLE_PHASES.has(phase)) throw new Error(`unsupported lifecycle phase "${rawPhase}"`);
    const list = Array.isArray(items) ? items : [items];
    const refs = list.map((item, idx) => ({
      unit: registerCallableUnit(item, "hook", `${phase}_${idx}`),
      order: idx,
    }));
    if (refs.length > 0) out[phase] = refs;
  }
  return Object.keys(out).length > 0 ? out : undefined;
}

/** Declare a native Fused loop Agent compiled to agent-ir.json and executed by the Go runtime. */
export function agent(options = {}) {
  const name = String(options.name ?? "").trim();
  if (!name) throw new Error("agent() requires a non-empty name");
  const modelId =
    options.model && options.model[APP_ENTITY] === "model"
      ? options.model.name
      : String(options.model ?? "default").trim() || "default";
  // Ensure every referenced model ID has a backing ModelSpec in the emitted IR document.
  if (!state.models.has(modelId)) model({ name: modelId });

  const toolNames = normalizeToolCollection(options.tools);
  const subagentNames = [];
  for (const sub of options.subagents ?? []) {
    const subId = sub && sub[APP_ENTITY] === "agent" ? sub.name : String(sub).trim();
    if (subId) {
      subagentNames.push(subId);
      state.subagentIds.add(subId);
    }
  }
  const hookRefs = normalizeAgentHooks(options.hooks);
  const entity = Object.freeze({
    [APP_ENTITY]: "agent",
    name,
    description: options.description,
    toIR() {
      const out = {
        name,
        model: modelId,
      };
      // Emit inline instructions only when non-empty so omitted instructions inherit instructions.md.
      if (options.instructions) out.instruction = { inline: String(options.instructions) };
      if (options.description) out.description = String(options.description);
      if (toolNames.length > 0) out.tools = [...toolNames];
      if (subagentNames.length > 0) out.subagents = [...subagentNames];
      if (options.mcpServers?.length) out.mcpServers = options.mcpServers.map(String);
      if (options.skills?.length) out.skills = options.skills.map(String);
      if (options.sandboxes?.length) out.sandboxes = options.sandboxes.map(String);
      if (options.permissions?.length) out.permissions = options.permissions.map(String);
      if (hookRefs) out.hooks = hookRefs;
      if (options.maxSteps !== undefined) out.loop = { maxSteps: Number(options.maxSteps) };
      if (options.outputSchema) out.outputSchema = options.outputSchema;
      return out;
    },
  });
  state.agents.set(name, entity);
  return entity;
}

/** Declare a deterministic Fused workflow Graph compiled to agent-ir.json and executed by the Go runtime. */
export function graph(options = {}) {
  const name = String(options.name ?? "").trim();
  if (!name) throw new Error("graph() requires a non-empty name");
  const nodes = {};
  const edges = [];

  const entity = {
    [APP_ENTITY]: "graph",
    name,
    description: options.description,
    /** Add an Agent node to the workflow graph. */
    addAgent(nodeId, target) {
      const ref = target && target[APP_ENTITY] === "agent" ? target.name : String(target).trim();
      nodes[nodeId] = { kind: "agent", ref };
      return entity;
    },
    /** Add a unit function node to the workflow graph. */
    addUnit(nodeId, target) {
      const ref = registerCallableUnit(target, "tool", nodeId);
      nodes[nodeId] = { kind: "unit", ref };
      return entity;
    },
    /** Add a parallel fan-in join synchronization barrier node. */
    addJoin(nodeId) {
      nodes[nodeId] = { kind: "join" };
      return entity;
    },
    /** Connect source to target with an optional route guard. */
    addEdge(source, target, route) {
      const edge = { source, target };
      if (route !== undefined && route !== null) edge.route = route;
      edges.push(edge);
      return entity;
    },
    toIR() {
      const out = { name, nodes: { ...nodes }, edges: [...edges] };
      if (options.description) out.description = String(options.description);
      if (options.maxConcurrency !== undefined) out.maxConcurrency = Number(options.maxConcurrency);
      if (options.outputSchema) out.outputSchema = options.outputSchema;
      return out;
    },
  };
  Object.freeze(entity);
  state.graphs.set(name, entity);
  return entity;
}

/** Register an app-wide lifecycle hook unit for any canonical Fused lifecycle phase. */
function registerLifecycleHook(rawPhase, optionsOrFn) {
  const phase = toSnakePhase(rawPhase);
  if (!LIFECYCLE_PHASES.has(phase)) {
    throw new Error(`unsupported lifecycle phase "${rawPhase}"`);
  }
  const opts = typeof optionsOrFn === "function" ? { name: optionsOrFn.name, run: optionsOrFn } : optionsOrFn ?? {};
  const explicitName = typeof opts.name === "string" ? opts.name.trim() : "";
  const unitDef = hook({
    name: explicitName || undefined,
    description: opts.description || `Lifecycle hook for ${phase}.`,
    timeoutSeconds: opts.timeoutSeconds,
    run: opts.run,
  });
  const order = Number.isInteger(opts.order) ? opts.order : 0;
  if (explicitName) {
    state.inlineUnits.set(explicitName, unitDef);
    appendRuntimeHook(phase, explicitName, order);
  } else {
    // Defer naming when default-exported from `lifecycle/<stem>.ts` without an explicit name.
    state.pendingHookBindings.push({ phase, unitDef, order });
  }
  return unitDef;
}

/** Record one `{ unit, order }` binding under runtime.hooks[phase] without duplicates. */
function appendRuntimeHook(phase, unitName, order) {
  const list = state.runtimeHooks.get(phase) ?? [];
  if (!list.some((entry) => entry.unit === unitName)) {
    list.push({ unit: unitName, order });
    state.runtimeHooks.set(phase, list);
  }
}

export const lifecycle = new Proxy(
  { on: registerLifecycleHook },
  {
    get(target, prop) {
      if (prop in target || typeof prop === "symbol") return target[prop];
      const phase = toSnakePhase(String(prop));
      // Expose camelCase and snake_case helpers (e.g. lifecycle.beforeModel / lifecycle.before_model).
      if (!LIFECYCLE_PHASES.has(phase)) return undefined;
      return (optionsOrFn) => registerLifecycleHook(phase, optionsOrFn);
    },
  },
);

/** Resolve any anonymous default-exported `lifecycle/*.ts` hook units against discovered `[name, unit]` pairs. */
function bindNamedFolderHooks(folderUnits) {
  for (const pending of state.pendingHookBindings) {
    const match = folderUnits.find(([, unit]) => unit === pending.unitDef);
    const resolvedName = match ? match[0] : `hook_${state.inlineUnits.size + 1}`;
    if (!match) state.inlineUnits.set(resolvedName, pending.unitDef);
    appendRuntimeHook(pending.phase, resolvedName, pending.order);
  }
  state.pendingHookBindings.length = 0;
}

const SKILLS_IMPROVEMENT = "skills_improvement";

/** Create Harnest's version of a step. Pass it to a register function, or await it inside your own step. */
function builtinStep(step, builtin, options) {
  const run = (ctx, value) => ctx.runStep(`${SKILLS_IMPROVEMENT}.${step}`, value, { builtin, with: options });
  return Object.freeze(Object.assign(run, { [APP_ENTITY]: "step", step, builtin, with: options }));
}

/** Keep completed runs that used at least two tools, all of which worked. */
export const captureWorkflow = builtinStep("capture", "capture_workflow");
/** Ask the small model to write the skill, without details of individual users. */
export const draftSkill = builtinStep("draft", "draft_skill");
/** Store the draft for `harnest skills learning approve`. */
export const saveProposal = builtinStep("on_proposal", "save_proposal");
/** Ask the decision model which runs are alike and whether they are worth a skill after this many of them. */
export const decideSkill = (runs = 5) => builtinStep("decide", "decide_skill", { runs });
/** Group runs that used the same tools in the same order. This needs no decision model. */
export const sameToolSequence = (runs = 5) => builtinStep("decide", "same_tool_sequence", { runs });

/** Link a role to a model that has its own name, so it never replaces the agent's model. */
function registerModelRole(role, spec) {
  if (spec?.[APP_ENTITY] !== "model") throw new TypeError(`the ${role} model must be created with model()`);
  if (spec.name === "default") throw new Error(`give the ${role} model its own name, such as model({ name: "${role}" })`);
  state.modelRoles.set(role, spec.name);
}

/** Set the connection used to write text in the background, such as skill drafts. */
export function registerSmallModel(spec) {
  registerModelRole("small", spec);
}

/** Set the connection used to judge and choose in the background. */
export function registerDecisionModel(spec) {
  registerModelRole("decision", spec);
}

/** Turn repeated workflows into skill proposals. An omitted step uses Harnest's version. */
export function registerSkillsImprovement(config = {}) {
  // Two owners for one step would make the result depend on file order.
  if (state.features.has(SKILLS_IMPROVEMENT)) {
    throw new Error(`${SKILLS_IMPROVEMENT} is registered more than once in lifecycle/; keep one file`);
  }
  const spec = {
    steps: {
      capture: stepToIR("capture", config.capture ?? captureWorkflow),
      decide: stepToIR("decide", config.decide ?? decideSkill()),
      draft: stepToIR("draft", config.draft ?? draftSkill),
      on_proposal: stepToIR("on_proposal", config.onProposal ?? saveProposal),
    },
  };
  // The default stays implicit so every SDK compiles the same project to the same document.
  if (config.approval && config.approval !== "person") spec.settings = { approval: config.approval };
  state.features.set(SKILLS_IMPROVEMENT, spec);
}

/** Resolve one step, registering a function under the step's own name. */
function stepToIR(step, choice) {
  if (choice?.[APP_ENTITY] === "step") {
    // A built-in in the wrong slot would fail much later, with a less helpful message.
    if (choice.step !== step) throw new Error(`${choice.builtin} does the ${choice.step} step, not ${step}`);
    return choice.with ? { builtin: choice.builtin, with: choice.with } : { builtin: choice.builtin };
  }
  if (typeof choice === "string") return { unit: choice.trim() };
  if (typeof choice !== "function") throw new TypeError(`${step} must be a built-in, a function, or a hook name`);
  const name = `${SKILLS_IMPROVEMENT}_${step}`;
  state.inlineUnits.set(name, hook({ name, description: `Does the ${name.replaceAll("_", " ")} step.`, run: choice }));
  return { unit: name };
}

/** Collect app-wide hooks, background models, and features. */
function runtimeToIR() {
  const out = {};
  if (state.runtimeHooks.size > 0) out.hooks = Object.fromEntries(state.runtimeHooks.entries());
  if (state.modelRoles.size > 0) out.modelRoles = Object.fromEntries(state.modelRoles.entries());
  if (state.features.size > 0) out.features = Object.fromEntries(state.features.entries());
  return Object.keys(out).length > 0 ? out : undefined;
}

/** Report whether any app-wide setting was registered. */
function hasRuntimeSettings() {
  return state.runtimeHooks.size + state.modelRoles.size + state.features.size > 0;
}

/** Combine discovered folder units with inline app units and produce the describe.app provider. */
export function buildNodeAppWorker(folderUnits = [], explicitRoot = undefined) {
  bindNamedFolderHooks(folderUnits);
  const merged = new Map(folderUnits);
  for (const [name, unit] of state.inlineUnits.entries()) {
    // Preserve folder units on exact same-file export while adding inline agent/graph/lifecycle units.
    if (!merged.has(name)) merged.set(name, unit);
  }
  const hasApp =
    explicitRoot !== undefined ||
    state.models.size > 0 ||
    state.agents.size > 0 ||
    state.graphs.size > 0 ||
    hasRuntimeSettings();
  if (!hasApp) {
    return { units: Array.from(merged.entries()), appDescription: undefined };
  }
  return {
    units: Array.from(merged.entries()),
    appDescription: () => buildAppDescription(explicitRoot),
  };
}

/** Compile registered Node Models, Agents, Graphs, and lifecycle hooks into a describe.app payload. */
export function buildAppDescription(explicitRoot = undefined) {
  let root = explicitRoot;
  if (root !== undefined && root !== null && !isAppRoot(root)) {
    throw new TypeError("default export of agent.ts/agent.js must be created with agent() or graph()");
  }
  if (!root) {
    if (state.graphs.size > 0) {
      root = Array.from(state.graphs.values()).at(-1);
    } else {
      const topAgents = Array.from(state.agents.values()).filter((a) => !state.subagentIds.has(a.name));
      root = topAgents.at(-1) ?? Array.from(state.agents.values()).at(-1) ?? null;
    }
  }
  if (!root && state.models.size === 0 && state.agents.size === 0 && state.graphs.size === 0 && !hasRuntimeSettings()) {
    return null;
  }
  const doc = {
    apiVersion: "harnest.dev/ir/v1",
    capabilities: { phases: Array.from(state.runtimeHooks.keys()).sort() },
  };
  if (root) {
    doc.metadata = { name: root.name };
    if (root.description) doc.metadata.description = String(root.description);
    doc.entrypoint = { kind: root[APP_ENTITY], id: root.name };
  }
  if (state.models.size > 0) {
    const agentModels = new Set(Array.from(state.agents.values(), (a) => a.toIR().model));
    const roles = new Set(state.modelRoles.values());
    const isBackground = (name) => roles.has(name) && !agentModels.has(name);
    doc.models = Object.fromEntries(Array.from(state.models.entries(), ([k, v]) => [k, v.toIR(isBackground(k))]));
  }
  if (state.agents.size > 0) {
    doc.agents = Object.fromEntries(Array.from(state.agents.entries(), ([k, v]) => [k, v.toIR()]));
  }
  if (state.graphs.size > 0) {
    doc.graphs = Object.fromEntries(Array.from(state.graphs.entries(), ([k, v]) => [k, v.toIR()]));
  }
  const runtime = runtimeToIR();
  if (runtime) doc.runtime = runtime;
  return doc;
}

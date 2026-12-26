// Zero-dependency TypeScript/JavaScript Agent, Graph, Model, and lifecycle IR authoring built on @harnest/unit.

import { shapes } from "./portable.js";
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
    factories: new Map(),
    models: new Map(),
    agents: new Map(),
    subagentIds: new Set(),
    graphs: new Map(),
    inlineUnits: new Map(),
    pendingHookBindings: [],
    runtimeHooks: new Map(),
    features: new Map(),
    modelRoles: new Map(),
    bindings: new Map(),
    resources: {},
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

/** Retain every portable override including explicit false and zero. */
function portableOptions(options, shape, special = []) {
  const result = {};
  for (const [key, value] of Object.entries(options)) {
    // Dedicated builders handle references, schema bodies and callbacks.
    if (special.includes(key) || value === undefined) continue;
    // Silently dropping an unfamiliar policy would run with unintended defaults.
    if (!shapes[shape].includes(key)) throw new TypeError("unknown " + shape + " option " + key);
    const child = key[0].toUpperCase() + key.slice(1);
    // Only recurse into typed policy objects. JSON Schema property names are opaque.
    if (Object.hasOwn(shapes, child)) {
      if (!value || typeof value !== "object" || Array.isArray(value)) throw new TypeError(key + " must be an object");
      result[key] = portableOptions(value, child);
    } else {
      result[key] = value;
    }
  }
  return result;
}

/** Declare an IR model connector referencing environment variables rather than literal secrets. */
export function model(options = {}) {
  const name = String(options.name ?? "default").trim();
  if (!name) throw new Error("model() requires a non-empty name");
  // These settings mean the same for agents and background models.
  const extra = portableOptions(options, "PortableModelOptions", shapes.ModelBuilder);
  /** Apply identical transport options to foreground and background connections. */
  const connection = () => {
    const { topP, ...out } = extra;
    const generation = {};
    // Zero is an explicit generation setting.
    if (topP !== undefined) generation.topP = topP;
    if (options.temperature !== undefined) generation.temperature = options.temperature;
    if (options.maxOutputTokens !== undefined) generation.maxOutputTokens = options.maxOutputTokens;
    const tls = { caFile: options.caFile, certFile: options.certFile, keyFile: options.keyFile };
    if (options.baseUrl) out.baseUrl = options.baseUrl;
    // Header values are environment variable names or ${NAME} templates, never literal secrets.
    if (Object.keys(options.headersEnv ?? {}).length > 0) out.headersEnv = { ...options.headersEnv };
    if (Object.keys(generation).length > 0) out.generation = generation;
    if (Object.values(tls).some(Boolean)) out.tls = tls;
    return out;
  };
  const spec = Object.freeze({
    [APP_ENTITY]: "model",
    name,
    /** Serialize a background model without the agent's defaults, so its requests never carry the agent's key. */
    toRoleIR() {
      const out = {
        provider: options.provider ?? "openai_compatible",
        model: options.model ?? "",
        apiStyle: options.apiStyle ?? "chat_completions",
      };
      for (const key of ["baseUrlEnv", "apiKeyEnv", "modelEnv"]) {
        if (options[key]) out[key] = options[key];
      }
      return { ...out, ...connection() };
    },
    /** Keep implicit OpenAI connection settings scoped to OpenAI models. */
    toIR() {
      const provider = options.provider ?? "openai_compatible";
      const out = {
        provider, model: options.model || "gpt-4o",
        apiStyle: options.apiStyle ?? "chat_completions",
      };
      // Other providers opt into overrides explicitly, even when OPENAI_MODEL is set.
      const useOpenAI = ["openai", "openai_compatible", "openai-compatible"].includes(provider.trim().toLowerCase());
      const defaults = { baseUrlEnv: "OPENAI_BASE_URL", apiKeyEnv: "OPENAI_API_KEY", modelEnv: "OPENAI_MODEL" };
      for (const [key, fallback] of Object.entries(defaults)) {
        // Empty references deliberately disable a default.
        if (options[key] != null || useOpenAI) out[key] = options[key] ?? fallback;
      }
      return { ...out, ...connection() };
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

  const extra = portableOptions(options, "PortableAgentOptions", shapes.AgentBuilder);
  const loop = {};
  for (const field of shapes.Loop) {
    // The SDK flattens the loop for ergonomic use.
    if (field in extra) {
      loop[field] = extra[field];
      delete extra[field];
    }
  }
  // An agent must have one unambiguous instruction source.
  if (options.instructions && options.instructionFile) throw new Error("choose instructions or instructionFile");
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
      if (options.mcpServers?.length) out.mcp = options.mcpServers.map(String);
      if (options.skills?.length) out.skills = options.skills.map(String);
      if (options.sandboxes?.length) out.sandboxes = options.sandboxes.map(String);
      if (options.permissions?.length) out.permissions = options.permissions.map(String);
      if (hookRefs) out.hooks = hookRefs;
      // Omitted limits inherit the loop defaults.
      if (Object.keys(loop).length) out.loop = { ...loop };
      if (options.instructionFile) out.instruction = { file: options.instructionFile };
      Object.assign(out, extra);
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
    state.runtimeHooks.size > 0 ||
    state.features.size > 0 || state.bindings.size > 0 || Object.keys(state.resources).length > 0;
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
  if (!root && state.models.size === 0 && state.agents.size === 0 && state.graphs.size === 0 && state.runtimeHooks.size === 0 && state.features.size === 0 && state.bindings.size === 0 && !Object.keys(state.resources).length) {
    return null;
  }
  const doc = {
    ...state.resources,
    apiVersion: "harnest.dev/ir/v1",
    capabilities: { phases: Array.from(state.runtimeHooks.keys()).sort() },
  };
  if (root) {
    doc.metadata = { name: root.name };
    if (root.description) doc.metadata.description = String(root.description);
    doc.entrypoint = { kind: root[APP_ENTITY], id: root.name };
  }
  if (state.models.size > 0) {
    doc.models = Object.fromEntries(Array.from(state.models.entries(), ([k, v]) => [k, v.toIR()]));
  }
  if (state.agents.size > 0) {
    doc.agents = Object.fromEntries(Array.from(state.agents.entries(), ([k, v]) => [k, v.toIR()]));
  }
  if (state.graphs.size > 0) {
    doc.graphs = Object.fromEntries(Array.from(state.graphs.entries(), ([k, v]) => [k, v.toIR()]));
  }
  if (state.runtimeHooks.size > 0) {
    doc.runtime = { ...doc.runtime, hooks: Object.fromEntries(state.runtimeHooks.entries()) };
  }
  addLifecycle(doc);
  return doc;
}

/** Add background models and lifecycle features to the describe.app payload. */
function addLifecycle(doc) {
  const runtime = {};
  // Bindings are private unit references, never callback source code.
  if (state.bindings.size) runtime.bindings = Object.fromEntries(state.bindings);
  for (const [role, item] of state.modelRoles) {
    doc.models[item.name] = item.toRoleIR();
    runtime.modelRoles = { ...runtime.modelRoles, [role]: item.name };
  }
  if (state.features.size > 0) runtime.features = Object.fromEntries(state.features);
  // Files without features keep their previous output.
  if (Object.keys(runtime).length > 0) doc.runtime = { ...doc.runtime, ...runtime };
}

/** Remember a background model, which must name its own connection. */
export function registerModelRole(role, item) {
  if (!item || item[APP_ENTITY] !== "model") throw new TypeError(`the ${role} model must be created with model()`);
  if (state.modelRoles.has(role)) throw new Error(`the ${role} model is registered more than once`);
  const { model: name, modelEnv } = item.toRoleIR();
  // Falling back to the agent's variables would send background work to the agent's model.
  if (!name && !modelEnv) throw new Error(`the ${role} model needs model or modelEnv`);
  state.modelRoles.set(role, item);
}

/** Describe a feature for the compiler and register a unit for every replaced step. */
export function registerFeature(name, settings, steps) {
  // Two files that both turn on a feature would silently replace each other.
  if (state.features.has(name)) throw new Error(`${name} is registered more than once`);
  const spec = { steps: {} };
  for (const [step, fn] of Object.entries(steps)) {
    // Harnest has no version of this step, so it stays off until the project connects a function.
    if (fn === undefined || fn === null) continue;
    spec.steps[step] = describeStep(name, step, fn);
  }
  const chosen = Object.entries(settings).filter(([, value]) => value !== undefined);
  if (chosen.length > 0) spec.settings = Object.fromEntries(chosen);
  state.features.set(name, spec);
}

/** Property that marks Harnest's version of a step. */
export const STEP = Symbol.for("harnest.step");

/** Return the builtin behind fn, or register fn as the unit that runs the step. */
function describeStep(feature, step, fn) {
  // A name points at a hook in another file, which may use another language.
  if (typeof fn === "string") return { unit: fn.trim() };
  if (typeof fn !== "function") throw new TypeError(`${feature}.${step} must be a function or the name of a hook`);
  if (fn[STEP]) return { ...fn[STEP] };
  // The name comes from the step, so files may reuse function names.
  const unit = `${feature}_${step}`;
  if (state.inlineUnits.has(unit)) throw new Error(`hook "${unit}" has the name of a lifecycle step`);
  state.inlineUnits.set(unit, hook({ name: unit, description: `Runs ${feature}.${step}.`, run: fn }));
  return { unit };
}

/** Register a private implementation of a runtime interface. */
export function registerProvider(kind, name, run) {
  // A portable binding must have a unique name in its interface.
  if (!shapes.Providers.includes(kind) || !name?.trim() || typeof run !== "function") throw new TypeError("invalid provider registration");
  const key = "provider_" + kind + "_" + Buffer.from(name).toString("hex");
  if (state.inlineUnits.has(key)) throw new Error(key + " is registered more than once");
  state.inlineUnits.set(key, hook({ name: key, description: "Implements " + kind, run }));
  state.bindings.set(key, { kind, name });
}

/** Add named IR resources and runtime settings without replacing live units. */
export function configureApp(options) {
  for (const [key, value] of Object.entries(options)) {
    // Reject attempts to replace the root, worker or generated bindings.
    if (!["runtime", "mcpServers", "remoteAgents", "extensions", "sandboxes", "skills", "dataModels", "crons"].includes(key)) throw new TypeError("invalid app section " + key);
    const target = state.resources[key] ??= {};
    // Validate runtime keys against the generated shape without rewriting resource names.
    const entries = key === "runtime" ? portableOptions(value, "RuntimeOptions") : value;
    for (const [name, item] of Object.entries(entries)) {
      // Reject conflicting declarations even if the values happen to match.
      if (Object.hasOwn(target, name)) throw new Error("duplicate " + key + "." + name);
      // Inline cron handlers must use cron() so the worker owns their executor.
      if (key === "crons" && (item.runtime || !(item.agentTurn || item.task))) throw new TypeError("cron requires an agent turn or task");
      Object.defineProperty(target, name, { value: key === "crons" ? { ...item, name } : item, enumerable: true });
    }
  }
}


const factoryTargets = Object.freeze({
  "session_store": "sessionStore",
  "asset_store": "assetStore",
  "credential_provider": "credentialProvider",
  "http_routes": "httpRoute",
  "output_policy": "outputPolicy",
  "telemetry_exporter": "spanExporter",
  "resource": "resource",
  "custom_store": "customStore",
  "memory_store": "memoryStore",
  "durability_store": "durabilityStore",
  "durability_codec": "durabilityCodec",
  "skill_source": "skillSource"
});

/** Queue an ordered factory for the explicit application setup phase. */
export function registerFactory(phase, factory, { name = "default", order = 0 } = {}) {
  // Reject invalid phases before any resource is created.
  if (!Object.hasOwn(factoryTargets, phase) || typeof factory !== "function") throw new TypeError("invalid factory " + phase);
  const entries = state.factories.get(phase) ?? [];
  entries.push({ name, order, factory });
  state.factories.set(phase, entries);
}

/** Apply one phase in stable priority and registration order. */
export function runFactoryPhase(phase) {
  // Unknown phases must fail even when no callbacks are registered.
  if (!Object.hasOwn(factoryTargets, phase)) throw new TypeError("invalid factory " + phase);
  const results = [];
  const entries = [...(state.factories.get(phase) ?? [])].sort((a, b) => a.order - b.order);
  for (const { name, factory } of entries) {
    const value = factory();
    // Policies are declarative while the other phases produce live service handlers.
    if (phase === "output_policy") configureApp({ runtime: { outputPolicy: value } });
    else registerProvider(factoryTargets[phase], name, value);
    results.push(value);
  }
  return results;
}

/** Apply all factory phases in Go registry order. */
export function runAllFactoryPhases() {
  for (const phase of Object.keys(factoryTargets)) runFactoryPhase(phase);
}

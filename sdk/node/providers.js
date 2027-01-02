// Typed runtime provider registrars attached to lifecycle.* in @harnest/sdk.

import { Credential } from "./protocol.js";

/** Normalize bytes or base64 strings into the base64 wire representation expected by the Go bridge. */
function encodeBase64Wire(value) {
  // Accept raw Uint8Array/Buffer payloads directly so callers do not manually encode binary data.
  if (value instanceof Uint8Array) {
    return Buffer.from(value.buffer, value.byteOffset, value.byteLength).toString("base64");
  }
  // Treat already-encoded base64 strings as ready for transport.
  if (typeof value === "string") return value;
  throw new TypeError("expected a base64 string or Uint8Array");
}

/** Route helper for side-effect-only operations returning null. */
const voidRoute = (method) => ({ method, fallback: () => null, adapt: () => null });
/** Route helper wrapping a hook's return value under one wire envelope key. */
const wrapRoute = (method, key, emptyValue = null) => ({
  method,
  fallback: () => ({}),
  adapt: (out) => ({ [key]: out ?? emptyValue }),
});
/** Route helper for found-flag lookups defaulting to { found: false }. */
const foundRoute = (method) => ({ method, fallback: () => ({ found: false }), adapt: (out) => out ?? { found: false } });
/** Route helper for pass-through transforms where nullish output keeps the input unchanged. */
const passRoute = (method) => ({ method, fallback: (input) => input, adapt: (out, input) => (out == null ? input : out) });
/** Route helper forwarding the hook's return value directly without wrapping. */
const directRoute = (method, fallback) => ({ method, fallback });

const ROUTES = {
  modelLifecycle: {
    "model.before": passRoute("before"),
    "model.after": passRoute("after"),
    "model.error": voidRoute("onError"),
    "model.close": voidRoute("close"),
  },
  sessionStore: {
    "store.session.get": wrapRoute("get", "session"),
    "store.session.put": voidRoute("put"),
    "store.session.list": wrapRoute("list", "sessions", []),
    "store.session.delete": voidRoute("delete"),
    "store.session.get_journal": foundRoute("getJournal"),
    "store.session.put_journal": voidRoute("putJournal"),
  },
  assetStore: {
    "store.asset.get": wrapRoute("get", "asset"),
    "store.asset.put": wrapRoute("put", "asset"),
    "store.asset.delete": voidRoute("delete"),
  },
  memoryStore: {
    "store.memory.get": foundRoute("get"),
    "store.memory.put": voidRoute("put"),
    "store.memory.search": wrapRoute("search", "items", {}),
    "store.memory.delete": voidRoute("delete"),
  },
  durabilityStore: {
    "store.durability.save_run_status": voidRoute("saveRunStatus"),
    "store.durability.get_run_status": wrapRoute("getRunStatus", "record"),
    "store.durability.list_run_statuses": wrapRoute("listRunStatuses", "records", []),
    "store.durability.save_wait": voidRoute("saveWait"),
    "store.durability.get_wait": wrapRoute("getWait", "record"),
    "store.durability.list_waits": wrapRoute("listWaits", "records", []),
    "store.durability.delete_wait": voidRoute("deleteWait"),
    "store.durability.acquire_lease": {
      method: "acquireLease",
      fallback: () => ({ acquired: false }),
      adapt: (out) => ({ acquired: Boolean(out) }),
    },
    "store.durability.release_lease": voidRoute("releaseLease"),
    "store.durability.save_a2a_task": voidRoute("saveA2ATask"),
    "store.durability.get_a2a_task": wrapRoute("getA2ATask", "record"),
    "store.durability.list_a2a_tasks": wrapRoute("listA2ATasks", "records", []),
  },
  durabilityCodec: {
    "store.durability.encode": { method: "encode", fallback: () => ({}), adapt: (out) => ({ data: encodeBase64Wire(out) }) },
    "store.durability.decode": wrapRoute("decode", "value"),
  },
  mcpOAuthStore: {
    "store.mcp_oauth.get_token": wrapRoute("getToken", "token"),
    "store.mcp_oauth.put_token": voidRoute("putToken"),
    "store.mcp_oauth.delete_token": voidRoute("deleteToken"),
    "store.mcp_oauth.list_user_servers": wrapRoute("listUserServers", "servers", []),
    "store.mcp_oauth.put_flow": { method: "putFlow", fallback: () => ({ unsupported: true }), adapt: () => ({}) },
    "store.mcp_oauth.pop_flow": { method: "popFlow", fallback: () => ({ unsupported: true }), adapt: (out) => ({ flow: out ?? null }) },
    "store.mcp_oauth.abort_flow": { method: "abortFlow", fallback: () => ({ unsupported: true }), adapt: () => ({}) },
    "store.mcp_oauth.delete_user_flows": { method: "deleteUserFlows", fallback: () => ({ unsupported: true }), adapt: () => ({}) },
  },
  skillSource: {
    "skill.list": directRoute("list", () => ({ items: [] })),
    "skill.load": directRoute("load", () => ({})),
    "skill.resource": directRoute("resource", () => ({})),
  },
  spanExporter: {
    "telemetry.export": voidRoute("export"),
    "telemetry.shutdown": voidRoute("shutdown"),
  },
  resource: {
    "resource.start": voidRoute("start"),
    "resource.close": voidRoute("close"),
    "resource.get": directRoute("get", () => null),
  },
  interaction: {
    "approval.request": directRoute("approve", () => ({ approved: false })),
    "client_tool.request": directRoute("clientTool", () => ({ is_err: true, error: "client tool handler not configured" })),
  },
};

/** Validate a multi-operation hooks object against its allowed method names before binding. */
function validateHooksObject(kind, hooks, allowedMethods, requiredMethods = []) {
  // Multi-op providers must receive a plain hooks object rather than primitives or arrays.
  if (!hooks || typeof hooks !== "object" || Array.isArray(hooks)) {
    throw new TypeError(`${kind} requires a hooks object`);
  }
  const allowed = new Set(allowedMethods);
  for (const [key, value] of Object.entries(hooks)) {
    // Reject unknown keys immediately so typos fail at registration instead of silently falling back.
    if (!allowed.has(key)) throw new TypeError(`unknown ${kind} hook "${key}"`);
    if (value !== undefined && typeof value !== "function") throw new TypeError(`${kind}.${key} must be a function`);
  }
  for (const required of requiredMethods) {
    // Enforce paired invariants (such as encode/decode) so partial implementations cannot corrupt state.
    if (typeof hooks[required] !== "function") throw new TypeError(`${kind} requires a "${required}" function`);
  }
}

/** Create the 22 typed provider registrars and outputPolicy helper for the unified lifecycle namespace. */
export function createProviderMethods(bindProvider, configureApp) {
  /** Register a single-operation provider and forward req.input directly to fn(ctx, input). */
  function bindSingleOp(kind, expectedOp, name, fn, adapt) {
    if (typeof fn !== "function") throw new TypeError(`${kind} requires a handler function`);
    bindProvider(kind, name, async (ctx, req) => {
      // Fail closed if a bridge ever dispatches an unexpected operation to a single-op binding.
      if (req.operation !== expectedOp) throw new Error(`unexpected ${kind} operation "${req.operation}"`);
      const input = req.input ?? {};
      const out = await fn(ctx, input);
      return adapt ? adapt(out, input) : out;
    });
  }

  /** Register a multi-operation provider that routes each wire operation to its typed hook method. */
  function bindMultiOp(kind, name, hooks, requiredMethods = []) {
    const routes = ROUTES[kind];
    validateHooksObject(kind, hooks, Object.values(routes).map((r) => r.method), requiredMethods);
    bindProvider(kind, name, async (ctx, req) => {
      const route = routes[req.operation];
      // Reject unknown operations rather than silently succeeding with empty output.
      if (!route) throw new Error(`unexpected ${kind} operation "${req.operation}"`);
      const input = req.input ?? {};
      const fn = hooks[route.method];
      // Omitted optional hooks fall back to safe protocol defaults for that operation.
      if (!fn) return route.fallback(input);
      const out = await fn(ctx, input);
      return route.adapt ? route.adapt(out, input) : out;
    });
  }

  return {
    /** Register a custom streaming LLM provider (e.g. LiteLLM or an internal gateway) under name. */
    modelProvider: (name, run) => bindSingleOp("modelProvider", "model.stream", name, run),

    /** Register request/response/error/close hooks for a model ID (defaults to "default"). */
    modelLifecycle(modelIdOrHooks, maybeHooks) {
      // Allow single-argument form for the default model while supporting explicit model IDs.
      const hasId = typeof modelIdOrHooks === "string";
      bindMultiOp("modelLifecycle", hasId ? modelIdOrHooks : "default", hasId ? maybeHooks : modelIdOrHooks);
    },

    /** Register a custom conversation session and durable journal store. */
    sessionStore: (hooks) => bindMultiOp("sessionStore", "default", hooks),
    /** Register a custom binary/media asset store. */
    assetStore: (hooks) => bindMultiOp("assetStore", "default", hooks),
    /** Register a custom scoped long-term key-value memory store. */
    memoryStore: (hooks) => bindMultiOp("memoryStore", "default", hooks),
    /** Register a custom durability store for run statuses, waits, leases, and A2A tasks. */
    durabilityStore: (hooks) => bindMultiOp("durabilityStore", "default", hooks),
    /** Register a custom checkpoint serialization codec requiring both encode and decode. */
    durabilityCodec: (hooks) => bindMultiOp("durabilityCodec", "default", hooks, ["encode", "decode"]),
    /** Register a bring-your-own-DB store for per-user MCP OAuth 2.1 tokens and optional multi-replica PKCE flows. */
    mcpOAuthStore: (hooks) => bindMultiOp("mcpOAuthStore", "default", hooks),

    /** Register a named custom store (dispatcher function or method map) callable via ctx.storage(name). */
    customStore(name, handler) {
      // Accept a dynamic dispatcher function for stores whose methods are resolved at runtime.
      if (typeof handler === "function") {
        bindSingleOp("customStore", "store.custom", name, handler, (out) => ({ result: out }));
        return;
      }
      if (!handler || typeof handler !== "object" || Array.isArray(handler)) {
        throw new TypeError("customStore requires a handler function or method map");
      }
      for (const [k, v] of Object.entries(handler)) {
        if (typeof v !== "function") throw new TypeError(`customStore.${k} must be a function`);
      }
      bindSingleOp("customStore", "store.custom", name, async (ctx, input) => {
        const method = String(input.method ?? "");
        const fn = Object.hasOwn(handler, method) ? handler[method] : undefined;
        // Reject unknown store methods explicitly rather than returning undefined silently.
        if (typeof fn !== "function") throw new Error(`customStore "${name}" has no method "${method}"`);
        return fn(ctx, input.args ?? {});
      }, (out) => ({ result: out }));
    },

    /** Register the runtime credential resolver for ctx.credentials.get/resolve. */
    credentials(run) {
      bindSingleOp("credentialProvider", "credential.resolve", "default", run, (out) => {
        // Unwrap Credential wrappers automatically so callers can return either strings or Credentials.
        const secret = out instanceof Credential ? out.reveal() : out;
        if (typeof secret !== "string") throw new TypeError("credentials handler must return a string or Credential");
        return { credential: secret };
      });
    },

    /** Register a named dynamic progressive-disclosure skill source. */
    skillSource: (name, hooks) => bindMultiOp("skillSource", name, hooks),

    /** Register a custom tracing span exporter (accepts an export function or { export, shutdown }). */
    telemetry(hooksOrFn) {
      // Allow a bare export function as shorthand when no shutdown drain hook is needed.
      bindMultiOp("spanExporter", "default", typeof hooksOrFn === "function" ? { export: hooksOrFn } : hooksOrFn);
    },

    /** Register a named custom isolated code execution sandbox provider. */
    sandboxProvider: (name, run) => bindSingleOp("sandboxProvider", "sandbox.run", name, run),

    /** Register a custom HTTP route mounted on the runtime server mux. */
    httpRoute(pattern, run) {
      bindSingleOp("httpRoute", "http.request", pattern, run, (out) =>
        // Base64-encode binary response bodies automatically to match the Go bridge wire contract.
        out && typeof out === "object" && out.body instanceof Uint8Array ? { ...out, body: encodeBase64Wire(out.body) } : out,
      );
    },

    /** Register a named managed resource (start, close, get) owned by the runtime. */
    resource: (name, hooks) => bindMultiOp("resource", name, hooks),
    /** Register a custom token counter callback for agentId. */
    tokenCounter: (agentId, run) => bindSingleOp("tokenCounter", "token.count", agentId, run),
    /** Register a content-free token budget observer for agentId. */
    tokenObserver: (agentId, run) => bindSingleOp("tokenObserver", "token.observe", agentId, run, () => null),
    /** Register a per-turn tool selector callback for agentId. */
    toolSelector: (agentId, run) => bindSingleOp("toolSelector", "token.select", agentId, run),
    /** Register an outbound message/tool request transform callback for agentId. */
    requestTransform: (agentId, run) =>
      // Returning null or undefined leaves the original messages and tools untouched.
      bindSingleOp("requestTransform", "token.transform", agentId, run, (out, input) => (out == null ? input : out)),
    /** Register a per-run dynamic token policy scope resolver for agentId. */
    tokenScope: (agentId, run) => bindSingleOp("tokenScope", "token.scope", agentId, run),
    /** Register inline responders for live approvals and client-hosted tool calls. */
    interaction: (hooks) => bindMultiOp("interaction", "default", hooks),
    /** Register a background evaluator scoring leased evaluation events. */
    onlineEvaluator: (run) => bindSingleOp("onlineEvaluator", "eval.score", "default", run),
    /** Register an evaluation exporter receiving redacted capture events. */
    evalExporter: (run) => bindSingleOp("evalExporter", "eval.export", "default", run, () => null),
    /** Configure the runtime output visibility policy (thinking, tool activity, metadata). */
    outputPolicy: (policy) => configureApp({ runtime: { outputPolicy: policy } }),
  };
}
